package restore

import (
	"context"
	"fmt"
	"io"

	"github.com/rs/zerolog/log"
	"github.com/scootec/rdb/internal/docker"
	"github.com/scootec/rdb/internal/quiesce"
	"github.com/scootec/rdb/internal/restic"
	"github.com/scootec/rdb/internal/snapshot"
)

// Options configures a restore operation.
type Options struct {
	SnapshotID string
	OutputPath string // non-empty = dump SQL to file instead of importing
	Force      bool   // volume restore: proceed even if running containers use the volume
	Stop       bool   // volume restore: stop the containers that use the volume, restore, then restart them
}

// Docker is what restores need from the Docker Engine. Production uses
// *docker.Client.
type Docker interface {
	quiesce.Engine
	// ActiveContainers lists every container that is running, paused or
	// restarting, most recently created first.
	ActiveContainers(ctx context.Context) ([]docker.ActiveContainer, error)
	// VolumeDevice returns the host directory that backs a volume, or "" if
	// the volume has none or does not exist.
	VolumeDevice(ctx context.Context, name string) (string, error)
	// FindContainer returns docker.ErrContainerNotFound if no running
	// container matches.
	FindContainer(ctx context.Context, id snapshot.Identity) (*docker.ContainerInfo, error)
	ExecImport(ctx context.Context, containerID string, cmd []string, extraEnv []string, stdin io.Reader) error
}

// Restic is what restores need from the repository. Production uses
// *restic.Runner.
type Restic interface {
	SnapshotsByID(ctx context.Context, id string) ([]restic.Snapshot, error)
	Restore(ctx context.Context, snapshotID, target string, includes []string, exact bool) error
	Dump(ctx context.Context, snapshotID, path string) (io.ReadCloser, error)
}

// Restorer handles restoring data from restic snapshots.
type Restorer struct {
	dc Docker
	rc Restic
}

// New creates a new Restorer.
func New(dc Docker, rc Restic) *Restorer {
	return &Restorer{dc: dc, rc: rc}
}

// Restore restores data from the given snapshot.
func (r *Restorer) Restore(ctx context.Context, opts Options) error {
	snaps, err := r.rc.SnapshotsByID(ctx, opts.SnapshotID)
	if err != nil {
		return fmt.Errorf("looking up snapshot %s: %w", opts.SnapshotID, err)
	}
	if len(snaps) == 0 {
		return fmt.Errorf("snapshot %s not found", opts.SnapshotID)
	}

	snap := snaps[0]
	if err := validateOptions(snap, opts); err != nil {
		return err
	}

	id := snapshot.Parse(snap.Tags)
	if id.Kind.IsDatabase() {
		log.Info().
			Str("snapshot", snap.ShortID).
			Str("db", string(id.Kind)).
			Msg("restoring database snapshot")
		return r.restoreDatabase(ctx, snap, id, opts)
	}

	if id.Kind == snapshot.Volume {
		log.Info().
			Str("snapshot", snap.ShortID).
			Msg("restoring volume snapshot")
		return r.restoreVolume(ctx, snap, id, opts)
	}

	return fmt.Errorf("snapshot %s has no recognized rdb type tags", snap.ShortID)
}

// validateOptions rejects snapshots that must not be restored and options
// that do not apply to the snapshot's type.
func validateOptions(snap restic.Snapshot, opts Options) error {
	id := snapshot.Parse(snap.Tags)
	if id.Partial {
		return fmt.Errorf("snapshot %s is tagged %q: it holds a truncated dump from a failed backup and cannot be restored", snap.ShortID, snapshot.PartialTag)
	}
	// --output extracts a database dump; silently ignoring it for a volume
	// would turn an intended extraction into an in-place overwrite.
	if opts.OutputPath != "" && !id.Kind.IsDatabase() {
		return fmt.Errorf("snapshot %s is not a database snapshot: --output is only supported for database snapshots", snap.ShortID)
	}
	return nil
}
