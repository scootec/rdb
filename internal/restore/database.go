package restore

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/rs/zerolog/log"
	"github.com/scootec/rdb/internal/dbcmd"
	"github.com/scootec/rdb/internal/restic"
	"github.com/scootec/rdb/internal/snapshot"
)

// restoreDatabase restores a database snapshot by piping the SQL dump into the
// target container, or writing it to a file if OutputPath is set.
func (r *Restorer) restoreDatabase(ctx context.Context, snap restic.Snapshot, id snapshot.Identity, opts Options) error {
	if len(snap.Paths) == 0 {
		return fmt.Errorf("snapshot %s has no recorded paths — cannot locate the dump", snap.ShortID)
	}

	reader, err := r.rc.Dump(ctx, snap.ID, snap.Paths[0])
	if err != nil {
		return fmt.Errorf("restic dump: %w", err)
	}
	defer reader.Close()

	// Dump to file mode
	if opts.OutputPath != "" {
		return dumpToFile(reader, opts.OutputPath)
	}

	// Import into running container
	if id.Service == "" {
		return fmt.Errorf("snapshot %s has no service tag — cannot locate target container", snap.ShortID)
	}

	ctr, err := r.dc.FindContainer(ctx, id)
	if err != nil {
		return fmt.Errorf("finding target container: %w (use --output to extract the dump to a file instead)", err)
	}

	dbType := string(id.Kind)
	cmd, extraEnv, err := dbcmd.ImportCmd(ctr.Env, dbType)
	if err != nil {
		return fmt.Errorf("building import command for %s: %w", ctr.Name, err)
	}

	log.Warn().
		Str("container", ctr.Name).
		Str("db", dbType).
		Msg("restoring database — objects in the backup are dropped and recreated from the backup; objects created after the backup are left in place")

	// The filter strips statements the dump expects to fail (see
	// dbcmd.ImportFilter); closing it releases the filter goroutine if the
	// import stops before draining the stream.
	filtered := dbcmd.ImportFilter(reader, ctr.Env, dbType)
	if closer, ok := filtered.(io.Closer); ok {
		defer closer.Close()
	}

	if err := r.dc.ExecImport(ctx, ctr.ID, cmd, extraEnv, filtered); err != nil {
		return fmt.Errorf("importing %s dump into %s (the database may be partially restored): %w", dbType, ctr.Name, err)
	}

	log.Info().
		Str("container", ctr.Name).
		Str("db", dbType).
		Msg("database restore complete")
	return nil
}

// dumpToFile writes the reader contents to the given file path. On failure
// the partial file is removed so a truncated dump is never left behind
// looking complete.
func dumpToFile(reader io.Reader, path string) error {
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("creating output file: %w", err)
	}

	n, err := io.Copy(f, reader)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(path)
		return fmt.Errorf("writing dump to file: %w", err)
	}

	log.Info().Str("path", path).Int64("bytes", n).Msg("database dump written to file")
	return nil
}
