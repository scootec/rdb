package backup

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/rs/zerolog/log"
	"github.com/scootec/rdb/internal/config"
	"github.com/scootec/rdb/internal/docker"
	"github.com/scootec/rdb/internal/quiesce"
	"github.com/scootec/rdb/internal/snapshot"
)

// Docker is what backups need from the Docker Engine. Production uses
// *docker.Client.
type Docker interface {
	quiesce.Engine
	Inventory(ctx context.Context) (docker.Inventory, error)
	ExecCommand(ctx context.Context, containerID string, cmd []string) error
	// ExecDump's reader must return an error in place of io.EOF when the
	// command failed or its exit code is unknown.
	ExecDump(ctx context.Context, containerID string, cmd []string, extraEnv []string) (io.ReadCloser, error)
}

// Restic is what backups need from the repository. Production uses
// *restic.Runner.
type Restic interface {
	BackupDir(ctx context.Context, path string, tags []string) error
	BackupFromStdin(ctx context.Context, filename string, reader io.Reader, tags []string) (snapshotID string, err error)
	ForgetSnapshot(ctx context.Context, snapshotID string) error
	TagSnapshot(ctx context.Context, snapshotID string, tags []string) error
}

// Orchestrator discovers containers and runs backups.
type Orchestrator struct {
	cfg *config.Config
	dc  Docker
	rc  Restic
}

// New creates a new Orchestrator.
func New(cfg *config.Config, dc Docker, rc Restic) *Orchestrator {
	return &Orchestrator{cfg: cfg, dc: dc, rc: rc}
}

// Run discovers containers and backs them up. Its error has one part for each
// container that was not backed up, or not completely.
func (o *Orchestrator) Run(ctx context.Context) error {
	inv, err := o.dc.Inventory(ctx)
	if err != nil {
		return fmt.Errorf("discovering containers: %w", err)
	}
	if len(inv.Running) == 0 && len(inv.Idle) == 0 {
		// Wrong Docker socket, labels lost on recreation, or stack down.
		return errNoContainers
	}

	// A target that is not running silently would not be backed up. It
	// counts as a failed backup so the run — and health checks — show it.
	var errs runError
	for _, ctr := range inv.Idle {
		if ctr.OptedOut {
			continue
		}
		err := fmt.Errorf("container %s has rdb labels but is %s — it was not backed up (start it, or remove the container if it is retired)", ctr.Name, ctr.State)
		log.Error().Err(err).Msg("backup target not available")
		errs = append(errs, err)
	}

	var targets []docker.ContainerInfo
	for _, ctr := range inv.Running {
		if ctr.OptedOut {
			log.Debug().Str("container", ctr.Name).Msg("backups are switched off by the container's labels, skipping")
			continue
		}
		targets = append(targets, ctr)
	}
	log.Info().Int("count", len(targets)).Msg("discovered containers for backup")

	for i, ctr := range targets {
		if err := ctx.Err(); err != nil {
			log.Warn().Err(err).Msg("backup run cancelled, skipping remaining containers")
			for _, skipped := range targets[i:] {
				errs = append(errs, fmt.Errorf("container %s was not backed up, the run was cancelled: %w", skipped.Name, err))
			}
			break
		}
		if err := o.backupContainer(ctx, ctr); err != nil {
			log.Error().Err(err).Str("container", ctr.Name).Msg("backup failed")
			errs = append(errs, err)
		}
	}

	if len(errs) > 0 {
		return errs
	}
	return nil
}

var errNoContainers = errors.New("no containers with rdb labels found — nothing was backed up")

// Status prints discovered containers, their backup configuration, and the
// problems that will make their backup fail.
func (o *Orchestrator) Status(ctx context.Context) error {
	inv, err := o.dc.Inventory(ctx)
	if err != nil {
		return fmt.Errorf("discovering containers: %w", err)
	}

	if len(inv.Running) == 0 && len(inv.Idle) == 0 {
		log.Info().Msg("no containers with rdb labels found")
		return nil
	}

	for _, ctr := range inv.Idle {
		if ctr.OptedOut {
			continue
		}
		log.Warn().Str("container", ctr.Name).Str("state", ctr.State).
			Msg("container has rdb labels but is not running — it will not be backed up")
	}

	for _, ctr := range inv.Running {
		log.Info().
			Str("container", ctr.Name).
			Str("project", ctr.Project).
			Str("service", ctr.Service).
			Bool("volumes", ctr.VolumesEnabled).
			Bool("postgres", ctr.PostgresEnabled).
			Bool("mysql", ctr.MySQLEnabled).
			Bool("mariadb", ctr.MariaDBEnabled).
			Bool("pre-backup", ctr.PreBackupCmd != "").
			Bool("post-backup", ctr.PostBackupCmd != "").
			Msg("container")

		problems := labelErrors(ctr)
		if ctr.VolumesEnabled {
			problems = append(problems, o.planVolumes(ctr).problems...)
		}
		for _, err := range problems {
			log.Warn().Err(err).Str("container", ctr.Name).Msg("backup of this container will fail")
		}
	}
	return nil
}

// labelErrors returns the mistakes in the container's labels as errors.
func labelErrors(ctr docker.ContainerInfo) []error {
	var errs []error
	for _, problem := range ctr.LabelProblems {
		errs = append(errs, fmt.Errorf("container %s: %s", ctr.Name, problem))
	}
	return errs
}

// backupContainer backs up a single container, wrapped in its pre/post-backup
// scripts:
//
//   - The pre-backup script runs first; if it fails the backups are skipped,
//     because backing up a stale application export would masquerade as a
//     good backup.
//   - The post-backup script always runs when defined — even when the
//     pre-backup script or the backups failed — so cleanup of export
//     artifacts is never skipped. It runs on a context detached from the
//     run's cancellation (bounded by its own timeout), matching how stopped
//     containers are restarted after a cancelled volume backup.
//   - A failing script marks the container's backup as failed.
//
// A mistake in the labels fails the container's backup as well, but what they
// validly ask for is still backed up.
func (o *Orchestrator) backupContainer(ctx context.Context, ctr docker.ContainerInfo) error {
	log.Info().Str("container", ctr.Name).Msg("backing up container")

	errs := labelErrors(ctr)

	var preErr error
	if ctr.PreBackupCmd != "" {
		preErr = o.runScript(ctx, ctr, "pre-backup", ctr.PreBackupCmd, ctr.PreBackupTimeout)
	}
	if preErr != nil {
		errs = append(errs, preErr)
	} else {
		errs = append(errs, o.backupData(ctx, ctr)...)
	}

	if ctr.PostBackupCmd != "" {
		if err := o.runScript(context.WithoutCancel(ctx), ctr, "post-backup", ctr.PostBackupCmd, ctr.PostBackupTimeout); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// backupData runs a container's enabled database dumps, then its volume
// backup. Dumps go first because they need the database up and accepting
// connections, while the volume backup may stop and restart the container
// (rdb.volumes.stop-during-backup) — a dump started right after that restart
// would race the database's startup.
//
// They are independent, so a failure does not keep the others from running;
// only cancellation does.
func (o *Orchestrator) backupData(ctx context.Context, ctr docker.ContainerInfo) []error {
	dbs := []struct {
		enabled bool
		kind    snapshot.Kind
	}{
		{ctr.PostgresEnabled, snapshot.Postgres},
		{ctr.MySQLEnabled, snapshot.MySQL},
		{ctr.MariaDBEnabled, snapshot.MariaDB},
	}
	var errs []error
	for _, db := range dbs {
		if !db.enabled {
			continue
		}
		if err := ctx.Err(); err != nil {
			return append(errs, fmt.Errorf("skipped the %s dump of container %s: %w", db.kind, ctr.Name, err))
		}
		if err := o.dumpDatabase(ctx, ctr, db.kind); err != nil {
			errs = append(errs, err)
		}
	}

	if ctr.VolumesEnabled {
		if err := ctx.Err(); err != nil {
			return append(errs, fmt.Errorf("skipped the volumes of container %s: %w", ctr.Name, err))
		}
		if err := o.backupVolumes(ctx, ctr); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}
