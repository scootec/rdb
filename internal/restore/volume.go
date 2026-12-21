package restore

import (
	"context"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"
	"github.com/scootec/rdb/internal/quiesce"
	"github.com/scootec/rdb/internal/restic"
)

// restoreVolume restores a volume snapshot to its original paths.
// The restore is scoped to the snapshot's backed-up paths, which no running
// container may be using unless --force or --stop is given.
func (r *Restorer) restoreVolume(ctx context.Context, snap restic.Snapshot, opts Options) error {
	if len(snap.Paths) == 0 {
		return fmt.Errorf("snapshot %s has no recorded paths — cannot scope restore", snap.ShortID)
	}

	toStop, err := r.guardUsers(ctx, snap.Paths, opts)
	if err != nil {
		return err
	}

	return quiesce.WithStopped(ctx, r.dc, toStop, func(ctx context.Context) error {
		log.Warn().
			Strs("paths", snap.Paths).
			Msg("restoring volume snapshot — files will be overwritten at their original paths")

		if err := r.rc.Restore(ctx, snap.ID, "/", snap.Paths); err != nil {
			return fmt.Errorf("restic restore: %w", err)
		}

		log.Info().Str("snapshot", snap.ShortID).Msg("volume restore complete")
		return nil
	})
}

// guardUsers refuses to restore over paths that running containers use unless
// --force or --stop is given. With --stop it returns those containers, which
// must be stopped during the restore. --stop wins over --force.
//
// Users are found by their mounts and not by the snapshot's tags: the
// container may have been recreated without its rdb labels, or share the
// volume with others.
func (r *Restorer) guardUsers(ctx context.Context, paths []string, opts Options) (toStop []quiesce.Container, err error) {
	active, err := r.dc.ActiveContainers(ctx)
	if err != nil {
		if opts.Force {
			log.Warn().Err(err).Msg("could not determine which containers are running — proceeding due to --force")
			return nil, nil
		}
		return nil, fmt.Errorf("checking for running containers that use %s: %w (pass --force to restore anyway)", strings.Join(paths, ", "), err)
	}

	var names []string
	for _, ctr := range usersOf(paths, active) {
		names = append(names, ctr.Name)
		// Newest first, because a container is normally created after those
		// it depends on. They are started again in reverse.
		toStop = append(toStop, quiesce.Container{ID: ctr.ID, Name: ctr.Name})
	}

	switch {
	case len(names) == 0:
		log.Debug().Strs("paths", paths).Msg("no running container uses the volume — safe to restore")
		return nil, nil
	case opts.Stop:
		return toStop, nil
	case opts.Force:
		log.Warn().Strs("containers", names).Msg("volume is in use by running containers — restoring anyway due to --force")
		return nil, nil
	default:
		return nil, fmt.Errorf(
			"%s in use by running container(s) %s — stop them first, pass --stop to stop and restart them around the restore, or --force to restore anyway",
			strings.Join(paths, ", "), strings.Join(names, ", "))
	}
}
