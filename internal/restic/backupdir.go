package restic

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/scootec/rdb/internal/snapshot"
)

// tagIncompleteTimeout bounds the detached tagging of an incomplete snapshot.
// It leaves room for a full lockWait, because tagging needs an exclusive lock.
const tagIncompleteTimeout = 5 * time.Minute

// BackupDir runs "restic backup <path>" and tags the snapshot with the given tags.
//
// Restic exits with code 3 when it could not read some of the files, but still
// commits a snapshot of the others. That snapshot gets snapshot.IncompleteTag
// in addition: it must not pass for a complete one when it is restored, and
// since retention groups snapshots by tags, a file that stays unreadable
// cannot fill the retention slots and age out the complete snapshots. The same
// goes for a snapshot left by any other failure.
func (r *Runner) BackupDir(ctx context.Context, path string, tags []string) error {
	args := waitForLock(append(backupDirArgs(path, r.hostname, tags), "--json", "--quiet")...)
	log.Debug().Strs("args", args).Msg("running restic")

	cmd := newCmd(ctx, args...)
	var stdout bytes.Buffer
	stderr := &backupStderr{}
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	stderr.flush()

	summary, found := parseDirSummary(stdout.Bytes())
	if found {
		log.Info().
			Str("path", path).
			Str("snapshot", summary.SnapshotID).
			Uint("files_new", summary.FilesNew).
			Uint("files_changed", summary.FilesChanged).
			Uint("files_unmodified", summary.FilesUnmodified).
			Uint64("bytes_processed", summary.BytesProcessed).
			Uint64("bytes_added", summary.BytesAdded).
			Msg("created snapshot")
	}
	if err == nil {
		return nil
	}

	err = fmt.Errorf("restic %v: %w%s", args, err, stderr.describe())
	switch {
	case found:
		// The snapshot exists, so it has to be tagged even when the run was
		// cancelled in the meantime.
		tagCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tagIncompleteTimeout)
		defer cancel()
		if tagErr := r.TagSnapshot(tagCtx, summary.SnapshotID, []string{snapshot.IncompleteTag}); tagErr != nil {
			return fmt.Errorf("%w; snapshot %.8s is incomplete but could not be tagged %q, so it looks like a complete backup (delete it, or tag it with restic): %w",
				err, summary.SnapshotID, snapshot.IncompleteTag, tagErr)
		}
		log.Warn().Str("path", path).Msgf("the snapshot is missing files and has been tagged %q", snapshot.IncompleteTag)
		return fmt.Errorf("%w; the snapshot is tagged %q", err, snapshot.IncompleteTag)
	case cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == exitIncomplete:
		return fmt.Errorf("%w; an incomplete snapshot was created but could not be identified, so it looks like a complete backup", err)
	}
	return err
}

// exitIncomplete is restic's exit code for a backup that created a snapshot
// without some of the files.
const exitIncomplete = 3

func backupDirArgs(path, host string, tags []string) []string {
	args := []string{"backup", path}
	if host != "" {
		args = append(args, "--host", host)
	}
	for _, t := range tags {
		args = append(args, "--tag", t)
	}
	return args
}

// dirSummary is the summary message of restic's --json backup output.
type dirSummary struct {
	MessageType     string `json:"message_type"`
	SnapshotID      string `json:"snapshot_id"`
	FilesNew        uint   `json:"files_new"`
	FilesChanged    uint   `json:"files_changed"`
	FilesUnmodified uint   `json:"files_unmodified"`
	BytesProcessed  uint64 `json:"total_bytes_processed"`
	BytesAdded      uint64 `json:"data_added_packed"`
}

func parseDirSummary(out []byte) (summary dirSummary, found bool) {
	for _, line := range bytes.Split(out, []byte("\n")) {
		var s dirSummary
		if json.Unmarshal(line, &s) == nil && s.MessageType == "summary" && s.SnapshotID != "" {
			return s, true
		}
	}
	return dirSummary{}, false
}

// maxNamedFiles is how many unreadable files an error names. All are logged.
const maxNamedFiles = 3

// backupStderr turns the messages that "restic backup --json" writes to
// stderr into log entries as they arrive, and remembers what an error should
// say. Anything that is not such a message is passed on unchanged.
type backupStderr struct {
	line     []byte // incomplete last line
	files    []string
	unread   int
	exitText string
}

func (b *backupStderr) Write(p []byte) (int, error) {
	b.line = append(b.line, p...)
	for {
		line, rest, ok := bytes.Cut(b.line, []byte("\n"))
		if !ok {
			return len(p), nil
		}
		b.handle(line)
		b.line = rest
	}
}

func (b *backupStderr) flush() {
	if len(b.line) > 0 {
		b.handle(b.line)
		b.line = nil
	}
}

func (b *backupStderr) handle(line []byte) {
	var msg struct {
		MessageType string `json:"message_type"`
		During      string `json:"during"`
		Item        string `json:"item"`
		Message     string `json:"message"`
		Error       struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(line, &msg)
	switch msg.MessageType {
	case "error":
		// The scan only estimates the size of the backup. What it cannot read
		// is reported again when it is backed up.
		if msg.During == "scan" {
			return
		}
		log.Error().Str("file", msg.Item).Str("error", msg.Error.Message).Msg("restic could not back up a file")
		b.unread++
		if len(b.files) < maxNamedFiles {
			b.files = append(b.files, fmt.Sprintf("%s (%s)", msg.Item, msg.Error.Message))
		}
	case "exit_error":
		// Unexpected errors come with a stack trace after the first line.
		b.exitText, _, _ = strings.Cut(msg.Message, "\n")
		log.Error().Msg("restic: " + msg.Message)
	default:
		_, _ = os.Stderr.Write(append(line, '\n'))
	}
}

// describe returns what to append to the error of the command.
func (b *backupStderr) describe() string {
	if b.unread > 0 {
		more := ""
		if b.unread > len(b.files) {
			more = fmt.Sprintf(" and %d more, see the log", b.unread-len(b.files))
		}
		return fmt.Sprintf(": %d file(s) or directories could not be read: %s%s", b.unread, strings.Join(b.files, ", "), more)
	}
	if b.exitText != "" {
		return ": " + b.exitText
	}
	return ""
}
