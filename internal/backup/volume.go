package backup

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/rs/zerolog/log"
	"github.com/scootec/rdb/internal/docker"
	"github.com/scootec/rdb/internal/quiesce"
	"github.com/scootec/rdb/internal/snapshot"
)

// backupVolumes backs up the volumes mounted to the given container.
// It accesses volumes via /var/lib/docker/volumes (mounted read-only into the rdb container).
func (o *Orchestrator) backupVolumes(ctx context.Context, ctr docker.ContainerInfo) error {
	plan := o.planVolumes(ctr)
	for _, warning := range plan.warnings {
		log.Warn().Str("container", ctr.Name).Msg(warning)
	}
	errs := plan.problems
	if len(plan.volumes) == 0 {
		return errors.Join(errs...)
	}

	backup := func(ctx context.Context) error {
		return o.backupPaths(ctx, ctr, plan.volumes)
	}
	var err error
	if plan.stop {
		err = quiesce.WithStopped(ctx, o.dc, []quiesce.Container{{ID: ctr.ID, Name: ctr.Name}}, backup)
	} else {
		err = backup(ctx)
	}
	return errors.Join(append(errs, err)...)
}

// backupPaths backs up each volume, whether or not the others succeed, until
// ctx is cancelled.
func (o *Orchestrator) backupPaths(ctx context.Context, ctr docker.ContainerInfo, volumes []volume) error {
	tags := snapshot.New(snapshot.Volume, ctr.Project, ctr.Service, ctr.Name).Tags()
	var errs []error
	for _, vol := range volumes {
		if err := ctx.Err(); err != nil {
			errs = append(errs, fmt.Errorf("skipped volume %s of container %s: %w", vol.destination, ctr.Name, err))
			break
		}

		log.Info().
			Str("container", ctr.Name).
			Str("path", vol.hostPath).
			Msg("backing up volume")

		if err := o.rc.BackupDir(ctx, vol.hostPath, tags); err != nil {
			errs = append(errs, fmt.Errorf("backup volume %s on %s: %w", vol.destination, ctr.Name, err))
		}
	}
	return errors.Join(errs...)
}

// volume is a mount to back up.
type volume struct {
	destination string // in the container
	hostPath    string
}

// volumePlan is what a container's volume backup will do.
type volumePlan struct {
	volumes []volume
	stop    bool // stop the container during the backup
	// problems are the ways in which the plan falls short of what the labels
	// ask for. They fail the backup, or a mount would silently be missing
	// from it. The volumes above are still backed up.
	problems []error
	warnings []string
}

// planVolumes works out which of the container's mounts to back up, applying
// the include and exclude filters.
func (o *Orchestrator) planVolumes(ctr docker.ContainerInfo) volumePlan {
	plan := volumePlan{stop: ctr.VolumeStopDuringBackup}
	problem := func(format string, args ...any) {
		plan.problems = append(plan.problems, fmt.Errorf("container %s: "+format, append([]any{ctr.Name}, args...)...))
	}

	if plan.stop && ctr.Self {
		plan.stop = false
		problem("rdb cannot stop its own container (remove its rdb.volumes.stop-during-backup label)")
	}
	if plan.stop && ctr.MaybeSelf {
		plan.stop = false
		problem("it was not stopped for its volume backup, because it may be the container rdb runs in: " +
			"it shares a network with rdb, which makes the two hard to tell apart " +
			"(give rdb its own network, or remove the rdb.volumes.stop-during-backup label)")
	}

	for _, entry := range ctr.VolumesInclude {
		if !mountedAt(ctr.Mounts, entry) {
			problem("rdb.volumes.include lists %s, but nothing is mounted there (paths are case-sensitive)", entry)
		}
	}
	for _, entry := range ctr.VolumesExclude {
		if !mountedAt(ctr.Mounts, entry) {
			plan.warnings = append(plan.warnings, fmt.Sprintf("rdb.volumes.exclude lists %s, but nothing is mounted there", entry))
		}
	}

	eligible := 0
	var leftOut []string
	leaveOut := func(m container.MountPoint, reason string) {
		leftOut = append(leftOut, fmt.Sprintf("%s (%s)", m.Destination, reason))
	}
	for _, m := range ctr.Mounts {
		switch {
		case m.Type == "tmpfs":
			leaveOut(m, "tmpfs, kept in memory")
			continue
		case o.cfg.ExcludeBindMounts && m.Type == "bind":
			leaveOut(m, "bind mount, RDB_EXCLUDE_BIND_MOUNTS is set")
			continue
		case len(ctr.VolumesInclude) > 0 && !contains(ctr.VolumesInclude, m.Destination):
			leaveOut(m, "not in rdb.volumes.include")
			continue
		case contains(ctr.VolumesExclude, m.Destination):
			leaveOut(m, "in rdb.volumes.exclude")
			continue
		}
		eligible++

		hostPath := resolveHostPath(m)
		if hostPath == "" {
			problem("cannot determine the host path of the %s mount at %s (list it in rdb.volumes.exclude if it needs no backup)", m.Type, m.Destination)
			continue
		}
		plan.volumes = append(plan.volumes, volume{destination: m.Destination, hostPath: hostPath})
	}

	switch {
	case eligible > 0:
	case len(leftOut) == 0:
		problem("rdb.volumes is enabled but the container has no volumes (mount one, or remove the label)")
	default:
		problem("rdb.volumes is enabled but no mount is left to back up: %s", strings.Join(leftOut, ", "))
	}
	return plan
}

// resolveHostPath returns the path on the rdb container's filesystem for the given mount.
// Named volumes are accessed via /var/lib/docker/volumes/<name>/_data.
// Bind mounts are accessed directly via their Source path.
func resolveHostPath(mount container.MountPoint) string {
	switch mount.Type {
	case "volume":
		if mount.Name != "" {
			return docker.VolumesDir + "/" + mount.Name + "/_data"
		}
		return ""
	case "bind":
		return mount.Source
	default:
		return mount.Source
	}
}

func mountedAt(mounts []container.MountPoint, destination string) bool {
	for _, m := range mounts {
		if samePath(m.Destination, destination) {
			return true
		}
	}
	return false
}

func contains(paths []string, p string) bool {
	for _, v := range paths {
		if samePath(v, p) {
			return true
		}
	}
	return false
}

// samePath compares two paths exactly, but for a trailing slash.
func samePath(a, b string) bool {
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}
