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
	DiscoverContainers(ctx context.Context) ([]docker.ContainerInfo, error)
	DiscoverIdleContainers(ctx context.Context) ([]docker.IdleContainer, error)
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

// Run discovers containers and backs them up.
func (o *Orchestrator) Run(ctx context.Context) error {
	containers, err := o.dc.DiscoverContainers(ctx)
	if err != nil {
		return fmt.Errorf("discovering containers: %w", err)
	}

	idle, err := o.dc.DiscoverIdleContainers(ctx)
	if err != nil {
		return fmt.Errorf("discovering containers: %w", err)
	}

	errs := discoveryErrors(len(containers), idle)
	for _, err := range errs {
		log.Error().Err(err).Msg("backup target not available")
	}
	if len(containers) == 0 {
		return errors.Join(errs...)
	}

	log.Info().Int("count", len(containers)).Msg("discovered containers for backup")

	for _, ctr := range containers {
		if err := ctx.Err(); err != nil {
			log.Warn().Err(err).Msg("backup run cancelled, skipping remaining containers")
			return fmt.Errorf("backup run cancelled: %w", err)
		}
		if err := o.backupContainer(ctx, ctr); err != nil {
			log.Error().Err(err).Str("container", ctr.Name).Msg("backup failed")
			errs = append(errs, err)
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("%d container backup(s) failed", len(errs))
	}
	return nil
}

// discoveryErrors reports backup targets that silently would not be backed
// up: no labelled containers at all (wrong Docker socket, labels lost on
// recreation, stack down), or labelled containers that are not running. Each
// counts as a failed backup so the run — and health checks — show it.
func discoveryErrors(running int, idle []docker.IdleContainer) []error {
	var errs []error
	if running == 0 && len(idle) == 0 {
		errs = append(errs, fmt.Errorf("no containers with rdb labels found — nothing was backed up"))
	}
	for _, ctr := range idle {
		errs = append(errs, fmt.Errorf("container %s has rdb labels but is %s — it was not backed up (start it, or remove the container if it is retired)", ctr.Name, ctr.State))
	}
	return errs
}

// Status prints discovered containers and their backup configuration.
func (o *Orchestrator) Status(ctx context.Context) error {
	containers, err := o.dc.DiscoverContainers(ctx)
	if err != nil {
		return fmt.Errorf("discovering containers: %w", err)
	}

	idle, err := o.dc.DiscoverIdleContainers(ctx)
	if err != nil {
		return fmt.Errorf("discovering containers: %w", err)
	}

	if len(containers) == 0 && len(idle) == 0 {
		log.Info().Msg("no containers with rdb labels found")
		return nil
	}

	for _, ctr := range idle {
		log.Warn().Str("container", ctr.Name).Str("state", ctr.State).
			Msg("container has rdb labels but is not running — it will not be backed up")
	}

	for _, ctr := range containers {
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
	}
	return nil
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
func (o *Orchestrator) backupContainer(ctx context.Context, ctr docker.ContainerInfo) error {
	log.Info().Str("container", ctr.Name).Msg("backing up container")

	var errs []error
	if ctr.PreBackupCmd != "" {
		if err := o.runScript(ctx, ctr, "pre-backup", ctr.PreBackupCmd, ctr.PreBackupTimeout); err != nil {
			errs = append(errs, err)
		}
	}

	if len(errs) == 0 {
		if err := o.backupData(ctx, ctr); err != nil {
			errs = append(errs, err)
		}
	}

	if ctr.PostBackupCmd != "" {
		if err := o.runScript(context.WithoutCancel(ctx), ctr, "post-backup", ctr.PostBackupCmd, ctr.PostBackupTimeout); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// backupData runs a container's enabled database dumps, then its volume
// backup, stopping at the first failure. Dumps go first because they need
// the database up and accepting connections, while the volume backup may
// stop and restart the container (rdb.volumes.stop-during-backup) — a dump
// started right after that restart would race the database's startup.
func (o *Orchestrator) backupData(ctx context.Context, ctr docker.ContainerInfo) error {
	dbs := []struct {
		enabled bool
		kind    snapshot.Kind
	}{
		{ctr.PostgresEnabled, snapshot.Postgres},
		{ctr.MySQLEnabled, snapshot.MySQL},
		{ctr.MariaDBEnabled, snapshot.MariaDB},
	}
	for _, db := range dbs {
		if !db.enabled {
			continue
		}
		if err := o.dumpDatabase(ctx, ctr, db.kind); err != nil {
			return err
		}
	}

	if ctr.VolumesEnabled {
		return o.backupVolumes(ctx, ctr)
	}
	return nil
}
