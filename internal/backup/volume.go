package backup

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/rs/zerolog/log"
	"github.com/scootec/rdb/internal/docker"
	"github.com/scootec/rdb/internal/restic"
	"github.com/scootec/rdb/internal/snapshot"
)

// backupVolumes backs up the volumes mounted to the given container.
// It accesses volumes via /var/lib/docker/volumes (mounted read-only into the rdb container).
func backupVolumes(ctx context.Context, dc *docker.Client, rc *restic.Runner, ctr docker.ContainerInfo, excludeBindMounts bool) error {
	mounts := filterMounts(ctr, excludeBindMounts)
	if len(mounts) == 0 {
		log.Info().Str("container", ctr.Name).Msg("no eligible mounts to back up")
		return nil
	}

	if ctr.VolumeStopDuringBackup {
		log.Info().Str("container", ctr.Name).Msg("stopping container before volume backup")
		if err := dc.StopContainer(ctx, ctr.ID); err != nil {
			return fmt.Errorf("stopping container %s: %w", ctr.Name, err)
		}
		defer func() {
			// The container must be restarted even when the backup was
			// cancelled or timed out, so the restart runs on a context
			// detached from the run's cancellation.
			restartCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			log.Info().Str("container", ctr.Name).Msg("restarting container after volume backup")
			if startErr := dc.StartContainer(restartCtx, ctr.ID); startErr != nil {
				log.Error().Err(startErr).Str("container", ctr.Name).Msg("failed to restart container")
			}
		}()
	}

	for _, mount := range mounts {
		hostPath := resolveHostPath(mount)
		if hostPath == "" {
			log.Warn().Str("container", ctr.Name).Str("destination", mount.Destination).Msg("cannot determine host path for mount, skipping")
			continue
		}

		tags := snapshot.New(snapshot.Volume, ctr.Project, ctr.Service, ctr.Name).Tags()
		log.Info().
			Str("container", ctr.Name).
			Str("path", hostPath).
			Msg("backing up volume")

		if err := rc.BackupDir(ctx, hostPath, tags); err != nil {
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
