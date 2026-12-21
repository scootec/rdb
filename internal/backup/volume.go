package backup

import (
	"context"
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
	mounts := filterMounts(ctr, o.cfg.ExcludeBindMounts)
	if len(mounts) == 0 {
		log.Info().Str("container", ctr.Name).Msg("no eligible mounts to back up")
		return nil
	}

	backup := func(ctx context.Context) error {
		return o.backupMounts(ctx, ctr, mounts)
	}
	if ctr.VolumeStopDuringBackup {
		return quiesce.WithStopped(ctx, o.dc, []quiesce.Container{{ID: ctr.ID, Name: ctr.Name}}, backup)
	}
	return backup(ctx)
}

func (o *Orchestrator) backupMounts(ctx context.Context, ctr docker.ContainerInfo, mounts []container.MountPoint) error {
	tags := snapshot.New(snapshot.Volume, ctr.Project, ctr.Service, ctr.Name).Tags()
	for _, mount := range mounts {
		hostPath := resolveHostPath(mount)
		if hostPath == "" {
			log.Warn().Str("container", ctr.Name).Str("destination", mount.Destination).Msg("cannot determine host path for mount, skipping")
			continue
		}

		log.Info().
			Str("container", ctr.Name).
			Str("path", hostPath).
			Msg("backing up volume")

		if err := o.rc.BackupDir(ctx, hostPath, tags); err != nil {
			return fmt.Errorf("backup volume %s on %s: %w", mount.Destination, ctr.Name, err)
		}
	}
	return nil
}

// filterMounts returns the mounts that should be backed up, applying include/exclude filters.
func filterMounts(ctr docker.ContainerInfo, excludeBindMounts bool) []container.MountPoint {
	var result []container.MountPoint
	for _, m := range ctr.Mounts {
		// Optionally skip host bind mounts
		if excludeBindMounts && m.Type == "bind" {
			continue
		}

		dest := m.Destination

		// Apply include filter
		if len(ctr.VolumesInclude) > 0 && !contains(ctr.VolumesInclude, dest) {
			continue
		}

		// Apply exclude filter
		if contains(ctr.VolumesExclude, dest) {
			continue
		}

		result = append(result, m)
	}
	return result
}

// resolveHostPath returns the path on the rdb container's filesystem for the given mount.
// Named volumes are accessed via /var/lib/docker/volumes/<name>/_data.
// Bind mounts are accessed directly via their Source path.
func resolveHostPath(mount container.MountPoint) string {
	switch mount.Type {
	case "volume":
		if mount.Name != "" {
			return "/var/lib/docker/volumes/" + mount.Name + "/_data"
		}
		return ""
	case "bind":
		return mount.Source
	default:
		return mount.Source
	}
}

func contains(slice []string, s string) bool {
	for _, v := range slice {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
}
