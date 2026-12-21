package restore

import (
	"context"
	"errors"
	"fmt"

	"github.com/rs/zerolog/log"
	"github.com/scootec/rdb/internal/docker"
	"github.com/scootec/rdb/internal/quiesce"
	"github.com/scootec/rdb/internal/restic"
	"github.com/scootec/rdb/internal/snapshot"
)

// restoreVolume restores a volume snapshot to its original paths.
// The restore is scoped to the snapshot's backed-up paths, and the owning
// container (located via the snapshot's project/service tags) must not be
// running unless --force or --stop is given.
func (r *Restorer) restoreVolume(ctx context.Context, snap restic.Snapshot, id snapshot.Identity, opts Options) error {
	if len(snap.Paths) == 0 {
		return fmt.Errorf("snapshot %s has no recorded paths — cannot scope restore", snap.ShortID)
	}

	toStop, err := r.guardOwningContainer(ctx, snap, id, opts)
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

// guardOwningContainer refuses to restore over a running container unless
// --force or --stop is given. With --stop it returns the container, which
// must be stopped during the restore. --stop wins over --force.
func (r *Restorer) guardOwningContainer(ctx context.Context, snap restic.Snapshot, id snapshot.Identity, opts Options) (toStop []quiesce.Container, err error) {
	if id.Service == "" {
		log.Warn().
			Str("snapshot", snap.ShortID).
			Msg("snapshot has no service tag — cannot check whether the owning container is running")
		return nil, nil
	}

	ctr, err := r.dc.FindContainer(ctx, id)
	if errors.Is(err, docker.ErrContainerNotFound) {
		log.Debug().Str("service", id.Service).Msg("owning container is not running — safe to restore")
		return nil, nil
	}
	if err != nil {
		if opts.Force {
			log.Warn().Err(err).Msg("could not determine owning container state — proceeding due to --force")
			return nil, nil
		}
		return nil, fmt.Errorf("checking owning container: %w (pass --force to restore anyway)", err)
	}

	switch {
	case opts.Stop:
		return []quiesce.Container{{ID: ctr.ID, Name: ctr.Name}}, nil
	case opts.Force:
		log.Warn().Str("container", ctr.Name).Msg("owning container is running — restoring anyway due to --force")
		return nil, nil
	default:
		return nil, fmt.Errorf(
			"container %s (project=%q service=%q) is running — stop it first, pass --stop to stop and restart it around the restore, or --force to restore anyway",
			ctr.Name, id.Project, id.Service)
	}
}
