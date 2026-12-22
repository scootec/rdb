package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/scootec/rdb/internal/dbcmd"
	"github.com/scootec/rdb/internal/docker"
	"github.com/scootec/rdb/internal/snapshot"
)

// dumpOutcome passes a dump through to restic and remembers how it ended.
// Restic's own error is not enough: when restic fails by itself, its exit
// status hides a read error. Locked because a failed restic command can return
// while its stdin copy is still blocked in Read.
type dumpOutcome struct {
	dump io.Reader

	mu  sync.Mutex
	end error
}

func (d *dumpOutcome) Read(p []byte) (int, error) {
	n, err := d.dump.Read(p)
	if err != nil {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.end = err
	}
	return n, err
}

// result reports whether the dump was read to a clean end and, if it failed,
// its error. Neither holds for a dump that was abandoned partway.
func (d *dumpOutcome) result() (complete bool, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.end == io.EOF {
		return true, nil
	}
	return false, d.end
}

// dumpDatabase runs a database dump inside the container and pipes it to restic.
func (o *Orchestrator) dumpDatabase(ctx context.Context, ctr docker.ContainerInfo, kind snapshot.Kind) error {
	cmd, extraEnv, err := dbcmd.DumpCmd(ctr.Env, string(kind))
	if err != nil {
		return fmt.Errorf("database dump (%s/%s): %w", ctr.Name, kind, err)
	}

	log.Info().
		Str("container", ctr.Name).
		Str("db", string(kind)).
		Msg("starting database dump")

	reader, err := o.dc.ExecDump(ctx, ctr.ID, cmd, extraEnv)
	if err != nil {
		return fmt.Errorf("exec dump %s on %s: %w", kind, ctr.Name, err)
	}
	defer reader.Close()

	return o.streamDump(ctx, reader, ctr, kind)
}

// streamDump streams a dump into restic. dump must return an error in
// place of io.EOF when the dump command failed or its exit code is unknown,
// as docker.Client.ExecDump does. BackupFromStdin then stops restic before it
// commits the truncated dump. Should restic report a snapshot all the same, it
// is deleted — or, if deletion fails, tagged partial — so it can never
// masquerade as a good backup.
//
// Restic only finishes after the dump has ended, exit code included, so once
// it has succeeded there is nothing left to check and a run that is cancelled
// from then on keeps its dump.
func (o *Orchestrator) streamDump(ctx context.Context, dump io.Reader, ctr docker.ContainerInfo, kind snapshot.Kind) error {
	id := snapshot.New(kind, ctr.Project, ctr.Service, ctr.Name)

	outcome := &dumpOutcome{dump: dump}
	snapshotID, err := o.rc.BackupFromStdin(ctx, id.DumpPath(), outcome, id.Tags())
	complete, dumpErr := outcome.result()
	if err == nil && complete {
		log.Info().
			Str("container", ctr.Name).
			Str("db", string(kind)).
			Msg("database dump complete")
		return nil
	}

	if snapshotID != "" {
		o.discardPartialSnapshot(ctx, snapshotID, ctr.Name, kind)
	} else if err == nil {
		// Restic claims success, so there is a snapshot. After an error
		// without an ID there is none: restic was stopped before committing.
		log.Warn().Str("container", ctr.Name).Str("db", string(kind)).
			Msg("dump failed but its snapshot could not be identified; a truncated snapshot may remain in the repository")
	}

	switch {
	case dumpErr != nil && err != nil && !errors.Is(err, dumpErr):
		return fmt.Errorf("database dump (%s/%s): %w (restic also failed: %w)", ctr.Name, kind, dumpErr, err)
	case dumpErr != nil:
		return fmt.Errorf("database dump (%s/%s): %w", ctr.Name, kind, dumpErr)
	case err != nil:
		return fmt.Errorf("restic backup stdin (%s/%s): %w", ctr.Name, kind, err)
	default:
		// os/exec does not report a process that exits 0 without reading all
		// of its stdin, and the dump's exit code was then never seen.
		return fmt.Errorf("restic finished before the end of the dump (%s/%s)", ctr.Name, kind)
	}
}

// discardCleanupTimeout bounds the detached cleanup of a failed dump's snapshot.
const discardCleanupTimeout = 5 * time.Minute

// discardPartialSnapshot removes the snapshot created from a failed dump. If
// deletion fails it falls back to tagging the snapshot partial, which
// excludes it from `rdb snapshots` and restore. Cleanup must still happen
// when the dump failed because the run was cancelled or timed out, so it
// runs on a context detached from the run's cancellation.
func (o *Orchestrator) discardPartialSnapshot(ctx context.Context, snapshotID, ctrName string, kind snapshot.Kind) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardCleanupTimeout)
	defer cancel()

	forgetErr := o.rc.ForgetSnapshot(ctx, snapshotID)
	if forgetErr == nil {
		log.Info().Str("container", ctrName).Str("db", string(kind)).Str("snapshot", snapshotID).
			Msg("deleted snapshot of failed dump")
		return
	}
	log.Warn().Err(forgetErr).Str("container", ctrName).Str("db", string(kind)).Str("snapshot", snapshotID).
		Msg("could not delete snapshot of failed dump, tagging it partial")
	if err := o.rc.TagSnapshot(ctx, snapshotID, []string{snapshot.PartialTag}); err != nil {
		log.Error().Err(err).Str("container", ctrName).Str("db", string(kind)).Str("snapshot", snapshotID).
			Msg("could not tag snapshot of failed dump; it may appear as a valid backup")
	}
}
