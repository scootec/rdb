package restore

import (
	"context"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"
	"github.com/scootec/rdb/internal/quiesce"
	"github.com/scootec/rdb/internal/restic"
	"github.com/scootec/rdb/internal/snapshot"
)

// restoreVolume restores a volume snapshot to its original paths.
// The restore is scoped to the snapshot's backed-up paths, which no running
// container may be using unless --force or --stop is given.
//
// Files that are not in the snapshot are deleted, unless the snapshot is
// incomplete: it lacks files that did exist, and deleting the live ones would
// lose them for good.
func (r *Restorer) restoreVolume(ctx context.Context, snap restic.Snapshot, id snapshot.Identity, opts Options) error {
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

		if id.Incomplete {
			log.Warn().
				Str("snapshot", snap.ShortID).
				Msg("this snapshot is incomplete: some files could not be read when it was made, and are not restored — files that are not in the snapshot are left in place instead of being deleted")
		}

		if err := r.rc.Restore(ctx, snap.ID, "/", snap.Paths, !id.Incomplete); err != nil {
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
	users, err := r.findUsers(ctx, paths)
	if err != nil {
		if opts.Force {
			log.Warn().Err(err).Msg("could not determine which running containers use the volume — proceeding due to --force")
			return nil, nil
		}
		return nil, fmt.Errorf("checking for running containers that use %s: %w (pass --force to restore anyway)", strings.Join(paths, ", "), err)
	}

	var names, maybeSelf []string
	for _, ctr := range users {
		names = append(names, ctr.Name)
		if ctr.MaybeSelf {
			maybeSelf = append(maybeSelf, ctr.Name)
		}
		// Newest first, because a container is normally created after those
		// it depends on. They are started again in reverse.
		toStop = append(toStop, quiesce.Container{ID: ctr.ID, Name: ctr.Name})
	}

	switch {
	case len(names) == 0:
		log.Debug().Strs("paths", paths).Msg("no running container uses the volume — safe to restore")
		return nil, nil
	case opts.Stop && len(maybeSelf) > 0:
		// Stopping it could end this process, leaving the others stopped.
		return nil, fmt.Errorf(
			"--stop would stop %s, which may be the container rdb itself runs in: they share a network, which makes the two hard to tell apart — nothing was stopped or restored; stop the containers that use the volume yourself (%s, except rdb's own) and restore with --force",
			strings.Join(maybeSelf, ", "), strings.Join(names, ", "))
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
