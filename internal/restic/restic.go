package restic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/scootec/rdb/internal/snapshot"
)

// Snapshot represents a restic snapshot returned by "restic snapshots --json".
type Snapshot struct {
	ShortID  string   `json:"short_id"`
	ID       string   `json:"id"`
	Time     string   `json:"time"`
	Paths    []string `json:"paths"`
	Tags     []string `json:"tags"`
	Hostname string   `json:"hostname"`
}

// RetentionPolicy specifies how many snapshots to keep.
type RetentionPolicy struct {
	Daily   int
	Weekly  int
	Monthly int
	Yearly  int
	Last    int
	Hourly  int
	Within  string
}

// Runner executes restic commands.
type Runner struct {
	// hostname is recorded on every snapshot via "--host". The rdb container's
	// own hostname is its container ID, which changes on every recreation and
	// would break restic's parent-snapshot selection for incremental backups.
	hostname string
}

// New creates a new Runner. Repository and password are read from environment variables
// (RESTIC_REPOSITORY, RESTIC_PASSWORD) and passed to restic automatically.
// hostname is set as the snapshot hostname on backups; empty means restic's default.
func New(hostname string) *Runner {
	return &Runner{hostname: hostname}
}

// resticBinary is the restic executable name; a variable so tests can
// substitute a harmless command.
var resticBinary = "restic"

// interruptWaitDelay is how long a cancelled restic process gets to exit
// after SIGINT before it is killed; a variable so tests can shrink it.
var interruptWaitDelay = 10 * time.Second

// newCmd builds a restic command bound to ctx. On cancellation the process
// receives SIGINT — restic then removes its repository locks and exits — and
// is killed if it is still running after interruptWaitDelay.
func newCmd(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, resticBinary, args...)
	cmd.Env = os.Environ()
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = interruptWaitDelay
	return cmd
}

// lockWait is how long restic waits for a conflicting repository lock before
// it fails with exit code 11. It covers a short overlap, such as a manual
// command during a scheduled run; a longer one still fails. The cleanup of a
// failed dump may run forget and then tag within backup's
// discardCleanupTimeout (5m), so two full waits must fit in that.
const lockWait = 2 * time.Minute

// waitForLock makes a restic command that locks the repository wait up to
// lockWait for the lock.
func waitForLock(args ...string) []string {
	return append(args, "--retry-lock", lockWait.String())
}

// Exit codes restic uses to differentiate failures, introduced in restic 0.17
// (the Dockerfile pins restic/restic:0.20.0). Older restic versions exit 1 for
// everything; those land in the "unknown" branch below and are reported with
// the probe's stderr instead of being guessed at.
const (
	exitRepoDoesNotExist = 10
	exitWrongPassword    = 12
)

// probeAction is the decision derived from a repository probe's exit code.
type probeAction int

const (
	probeRepoOK      probeAction = iota // repository exists and is readable
	probeRepoMissing                    // repository does not exist → safe to init
	probeFatal                          // unrecoverable (e.g. wrong password) → fail now
	probeRetry                          // transient or unknown → retry, then fail with stderr
)

// classifyProbeExit maps a "restic cat config" exit code to the action
// InitRepo should take.
func classifyProbeExit(code int) probeAction {
	switch code {
	case 0:
		return probeRepoOK
	case exitRepoDoesNotExist:
		return probeRepoMissing
	case exitWrongPassword:
		return probeFatal
	default:
		return probeRetry
	}
}

// initProbeAttempts and initProbeBackoff bound the retry loop in InitRepo so a
// brief backend outage at startup does not crash-loop the container. The
// backoff doubles after each failed attempt. Variables so tests can shrink them.
var (
	initProbeAttempts = 3
	initProbeBackoff  = 5 * time.Second
)

// InitRepo initialises the restic repository if it does not exist yet.
// It probes with "restic cat config" and branches on restic's exit code:
// only "repository does not exist" (exit 10) leads to "restic init"; a wrong
// password (exit 12) fails immediately, and any other failure, such as a
// transient backend outage, is retried with backoff and then reported with
// the probe's own stderr, never masked by a doomed init attempt.
//
// The probe passes --no-lock: "cat config" otherwise takes a shared lock, so
// the exclusive lock of a running or killed prune would fail it, and rdb would
// not start until that lock was gone.
func (r *Runner) InitRepo(ctx context.Context) error {
	backoff := initProbeBackoff
	for attempt := 1; ; attempt++ {
		exitCode, stderr, err := r.probe(ctx, "cat", "config", "--no-lock")
		if err != nil {
			return err
		}
		switch classifyProbeExit(exitCode) {
		case probeRepoOK:
			log.Debug().Msg("restic repository already initialised")
			return nil
		case probeRepoMissing:
			log.Info().Msg("no existing restic repository found, creating a new one")
			return r.run(ctx, nil, "init")
		case probeFatal:
			return fmt.Errorf("restic repository password is incorrect (check RESTIC_PASSWORD): %s", stderr)
		}
		if attempt >= initProbeAttempts {
			return fmt.Errorf("restic repository check failed after %d attempts (exit code %d): %s", attempt, exitCode, stderr)
		}
		log.Warn().
			Int("exit_code", exitCode).
			Int("attempt", attempt).
			Str("stderr", stderr).
			Dur("retry_in", backoff).
			Msg("restic repository check failed, retrying")
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 2
	}
}

// probe executes restic suppressing stdout but capturing stderr, and returns
// the process exit code alongside the trimmed stderr. A non-zero exit is not
// an error here; err is non-nil only when the command could not be run at all
// (e.g. missing binary) — callers branch on the exit code.
func (r *Runner) probe(ctx context.Context, args ...string) (int, string, error) {
	log.Debug().Strs("args", args).Msg("running restic")

	cmd := newCmd(ctx, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err == nil {
		return 0, "", nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), strings.TrimSpace(stderr.String()), nil
	}
	return 0, "", fmt.Errorf("restic %v: %w", args, err)
}

// BackupFromStdin streams data from reader into restic using --stdin and
// returns the ID of the created snapshot, parsed from restic's --json
// summary message. The ID is returned even when restic itself fails, if a
// snapshot was committed before the failure, so callers can clean it up. An
// empty ID with a nil error means the backup succeeded but the summary could
// not be parsed.
//
// If reader fails, restic is stopped before it can take the end of its input
// for the end of the data and commit a truncated snapshot, and the reader's
// error is returned. If restic fails first, a Read may still be pending when
// this returns; closing the source releases it.
func (r *Runner) BackupFromStdin(ctx context.Context, filename string, reader io.Reader, tags []string) (string, error) {
	out, err := r.runStdin(ctx, reader, waitForLock(backupStdinArgs(filename, r.hostname, tags)...)...)
	snapshotID := parseBackupSummary(out)
	if err != nil {
		return snapshotID, err
	}
	if snapshotID == "" {
		log.Warn().Msg("restic backup succeeded but no snapshot ID found in its output")
	} else {
		log.Debug().Str("snapshot", snapshotID).Msg("created snapshot")
	}
	return snapshotID, nil
}

// interruptNotice is what restic prints to stderr when it handles SIGINT. It
// then cancels everything it is doing, including a snapshot not yet written.
const interruptNotice = "received, cleaning up"

// interruptSettle covers the moment between restic's notice and the
// cancellation that directly follows it.
const interruptSettle = 100 * time.Millisecond

// readerSettleWait is how long runStdin waits, once a cancelled restic is
// gone, for the reader to report why it ended.
const readerSettleWait = time.Second

// runStdin executes restic with reader as its stdin and returns its stdout,
// also when it fails.
//
// Restic commits a snapshot when its stdin ends, whatever the reason, so stdin
// is closed only at the clean end of reader. Any other end interrupts restic
// with stdin still open. Restic does not exit while it is blocked reading
// stdin, though, and killing it would leave its lock behind. Its stdin is
// therefore closed as soon as it says that it handled the interrupt: from then
// on it cannot commit. If it never does, it is killed after
// interruptWaitDelay, and only then is stdin closed. Cancelling ctx takes the
// same path.
//
// This does not use cmd.Stdin, which os/exec closes on a read error, and which
// makes Wait block on a Read that is still pending when restic has exited.
func (r *Runner) runStdin(ctx context.Context, reader io.Reader, args ...string) ([]byte, error) {
	log.Debug().Strs("args", args).Msg("running restic")

	cmdCtx, interrupt := context.WithCancel(ctx)
	defer interrupt()
	cmd := newCmd(cmdCtx, args...)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("restic stdin pipe: %w", err)
	}
	cmd.Stderr = &noticeWriter{w: os.Stderr, notice: interruptNotice, seen: func() {
		time.AfterFunc(interruptSettle, func() { stdin.Close() })
	}}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("restic %v: %w", args, err)
	}

	readErr := make(chan error, 1)
	go func() {
		src := &errRecorder{r: reader}
		_, copyErr := io.Copy(stdin, src)
		readErr <- src.err
		switch {
		case copyErr == nil:
			stdin.Close()
		case src.err == nil && errors.Is(copyErr, syscall.EPIPE):
			// Restic has gone or stopped reading; its exit status says why.
		default:
			interrupt()
		}
	}()

	waitErr := cmd.Wait() // closes stdin once restic has exited
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() && ws.Signal() == syscall.SIGKILL {
			log.Warn().Msg("restic was killed; it may have left a lock in the repository")
		}
	}

	// A read error is recorded before restic is interrupted for it, so it is
	// there by now. Only when ctx was cancelled can the reader still be about
	// to fail for the same reason.
	var inputErr error
	select {
	case inputErr = <-readErr:
	default:
		if ctx.Err() != nil {
			select {
			case inputErr = <-readErr:
			case <-time.After(readerSettleWait):
			}
		}
	}

	switch {
	case inputErr != nil:
		log.Debug().AnErr("restic", waitErr).Msg("restic stopped because its input failed")
		return stdout.Bytes(), fmt.Errorf("restic %v: reading its input: %w", args, inputErr)
	case waitErr != nil && ctx.Err() != nil && !errors.Is(waitErr, ctx.Err()):
		return stdout.Bytes(), fmt.Errorf("restic %v: %w (%w)", args, ctx.Err(), waitErr)
	case waitErr != nil:
		return stdout.Bytes(), fmt.Errorf("restic %v: %w", args, waitErr)
	}
	return stdout.Bytes(), nil
}

// errRecorder remembers the error, other than io.EOF, that ended r.
type errRecorder struct {
	r   io.Reader
	err error
}

func (e *errRecorder) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && err != io.EOF {
		e.err = err
	}
	return n, err
}

// noticeWriter passes output through to w and calls seen once, when notice
// first appears in it.
type noticeWriter struct {
	w      io.Writer
	notice string
	seen   func()

	tail []byte // end of the output so far, in case notice is split
	done bool
}

func (n *noticeWriter) Write(p []byte) (int, error) {
	if !n.done {
		n.tail = append(n.tail, p...)
		if bytes.Contains(n.tail, []byte(n.notice)) {
			n.done, n.tail = true, nil
			n.seen()
		} else if extra := len(n.tail) - len(n.notice); extra > 0 {
			n.tail = append([]byte(nil), n.tail[extra:]...)
		}
	}
	return n.w.Write(p)
}

func backupStdinArgs(filename, host string, tags []string) []string {
	args := []string{"backup", "--json", "--stdin", "--stdin-filename", filename}
	if host != "" {
		args = append(args, "--host", host)
	}
	for _, t := range tags {
		args = append(args, "--tag", t)
	}
	return args
}

// backupMessage is one line of restic's --json backup output.
type backupMessage struct {
	MessageType string `json:"message_type"`
	SnapshotID  string `json:"snapshot_id"`
}

// parseBackupSummary extracts the created snapshot ID from restic's --json
// backup output, or returns "" if no summary message is present.
func parseBackupSummary(out []byte) string {
	for _, line := range bytes.Split(out, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var msg backupMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		if msg.MessageType == "summary" && msg.SnapshotID != "" {
			return msg.SnapshotID
		}
	}
	return ""
}

// Forget removes old snapshots according to the retention policy.
// Only rdb-managed snapshots (tag "rdb") are considered, so foreign snapshots
// in a shared repository are never touched.
func (r *Runner) Forget(ctx context.Context, policy RetentionPolicy) error {
	return r.run(ctx, nil, waitForLock(forgetArgs(policy)...)...)
}

func forgetArgs(policy RetentionPolicy) []string {
	// restic's default grouping is (hostname, paths); the container hostname
	// changes on every recreation, which fragments retention groups and keeps
	// old groups' snapshots forever. Group by (paths, tags) instead: paths keep
	// each volume of a multi-volume service in its own group, tags separate
	// projects/services/components independent of hostname.
	args := []string{
		"forget",
		"--tag", snapshot.ManagedTag,
		"--group-by", "paths,tags",
		"--keep-daily", strconv.Itoa(policy.Daily),
		"--keep-weekly", strconv.Itoa(policy.Weekly),
		"--keep-monthly", strconv.Itoa(policy.Monthly),
		"--keep-yearly", strconv.Itoa(policy.Yearly),
	}
	if policy.Last > 0 {
		args = append(args, "--keep-last", strconv.Itoa(policy.Last))
	}
	if policy.Hourly > 0 {
		args = append(args, "--keep-hourly", strconv.Itoa(policy.Hourly))
	}
	if policy.Within != "" {
		args = append(args, "--keep-within", policy.Within)
	}
	return args
}

// ForgetSnapshot removes a single snapshot by ID.
func (r *Runner) ForgetSnapshot(ctx context.Context, snapshotID string) error {
	return r.run(ctx, nil, waitForLock("forget", snapshotID)...)
}

// TagSnapshot adds tags to an existing snapshot.
func (r *Runner) TagSnapshot(ctx context.Context, snapshotID string, tags []string) error {
	return r.run(ctx, nil, waitForLock(tagAddArgs(snapshotID, tags)...)...)
}

func tagAddArgs(snapshotID string, tags []string) []string {
	args := []string{"tag"}
	for _, t := range tags {
		args = append(args, "--add", t)
	}
	return append(args, snapshotID)
}

// Unlock removes stale repository locks, such as one left by a restic process
// that was killed; until it is gone forget and prune fail. Restic decides what
// is stale: a lock older than 30 minutes, or one from this hostname whose
// process no longer exists. Never pass --remove-all, which would also remove
// the locks of running processes.
//
// To see whether the process exists, restic sends SIGHUP to the PID recorded
// in the lock. After a container restart that PID may belong to another
// process, or to a thread of rdb, so rdb must ignore SIGHUP.
func (r *Runner) Unlock(ctx context.Context) error {
	return r.run(ctx, nil, "unlock")
}

// Prune removes unreferenced data from the repository.
func (r *Runner) Prune(ctx context.Context) error {
	return r.run(ctx, nil, waitForLock("prune")...)
}

// Check verifies repository integrity.
func (r *Runner) Check(ctx context.Context) error {
	return r.run(ctx, nil, waitForLock("check")...)
}

// SnapshotsByID returns snapshot metadata for a specific snapshot ID.
func (r *Runner) SnapshotsByID(ctx context.Context, id string) ([]Snapshot, error) {
	out, err := r.runCapture(ctx, nil, waitForLock("snapshots", id, "--json")...)
	if err != nil {
		return nil, err
	}
	var snaps []Snapshot
	if err := json.Unmarshal(out, &snaps); err != nil {
		return nil, fmt.Errorf("parsing snapshot JSON: %w", err)
	}
	return snaps, nil
}

// SnapshotsAll returns all rdb-managed snapshots, excluding partial-tagged
// snapshots left behind by failed database dumps.
func (r *Runner) SnapshotsAll(ctx context.Context) ([]Snapshot, error) {
	out, err := r.runCapture(ctx, nil, waitForLock("snapshots", "--tag", snapshot.ManagedTag, "--json")...)
	if err != nil {
		return nil, err
	}
	var snaps []Snapshot
	if err := json.Unmarshal(out, &snaps); err != nil {
		return nil, fmt.Errorf("parsing snapshot JSON: %w", err)
	}
	return excludePartial(snaps), nil
}

// excludePartial filters out snapshots tagged as partial.
func excludePartial(snaps []Snapshot) []Snapshot {
	kept := make([]Snapshot, 0, len(snaps))
	for _, s := range snaps {
		if !snapshot.Parse(s.Tags).Partial {
			kept = append(kept, s)
		}
	}
	return kept
}

// Restore runs "restic restore <snapshotID> --target <target> --verify",
// optionally scoped to the given include paths so only those subtrees are
// written. With exact set, a scoped restore also passes --delete, so files
// under the included paths that are not in the snapshot are removed and each
// path ends up exactly as backed up rather than merged with newer files.
func (r *Runner) Restore(ctx context.Context, snapshotID, target string, includes []string, exact bool) error {
	return r.run(ctx, nil, waitForLock(restoreArgs(snapshotID, target, includes, exact)...)...)
}

func restoreArgs(snapshotID, target string, includes []string, exact bool) []string {
	args := []string{"restore", snapshotID, "--target", target, "--verify"}
	// --delete is limited to the paths matched by --include. Never pass it
	// unscoped: with --target / it would delete everything not in the
	// snapshot.
	if exact && len(includes) > 0 {
		args = append(args, "--delete")
	}
	for _, inc := range includes {
		args = append(args, "--include", inc)
	}
	return args
}

// Dump runs "restic dump <snapshotID> <path>" and returns stdout as a reader.
// If restic exits non-zero, the reader returns an error in place of io.EOF.
// The caller must close the returned reader.
func (r *Runner) Dump(ctx context.Context, snapshotID, path string) (io.ReadCloser, error) {
	// While restic waits for a lock it says so on stdout, which would become
	// the first line of the dump; --quiet suppresses that message.
	args := waitForLock("dump", snapshotID, path, "--quiet")
	log.Debug().Strs("args", args).Msg("running restic")

	cmd := newCmd(ctx, args...)
	cmd.Stderr = os.Stderr

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("restic dump stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("restic dump start: %w", err)
	}

	return &cmdReader{cmd: cmd, ReadCloser: stdout}, nil
}

// cmdReader wraps a command's stdout pipe. At EOF it waits for the command
// and reports a failed exit as a read error instead of io.EOF, so a dump that
// dies partway through can never pass for a complete stream.
type cmdReader struct {
	cmd *exec.Cmd
	io.ReadCloser

	waitOnce sync.Once
	waitErr  error
}

func (r *cmdReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err == io.EOF {
		if waitErr := r.wait(); waitErr != nil {
			return n, fmt.Errorf("restic dump: %w", waitErr)
		}
	}
	return n, err
}

// wait waits for the command once and remembers its result. It is safe for
// concurrent use: when an import ends early, Close can overlap a Read that
// reaches EOF on the goroutine still copying the dump.
func (r *cmdReader) wait() error {
	r.waitOnce.Do(func() { r.waitErr = r.cmd.Wait() })
	return r.waitErr
}

func (r *cmdReader) Close() error {
	r.ReadCloser.Close()
	return r.wait()
}

// run executes the restic binary with the given arguments.
// If stdin is non-nil it is connected to the command's stdin.
func (r *Runner) run(ctx context.Context, stdin io.Reader, args ...string) error {
	log.Debug().Strs("args", args).Msg("running restic")

	cmd := newCmd(ctx, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if stdin != nil {
		cmd.Stdin = stdin
	}

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("restic %v: %w", args, err)
	}
	return nil
}

// runCapture executes restic and returns captured stdout bytes. If stdin is
// non-nil it is connected to the command's stdin. Captured output is
// returned even when the command fails, so callers can inspect partial
// output (e.g. a backup summary emitted before restic exited non-zero).
func (r *Runner) runCapture(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	log.Debug().Strs("args", args).Msg("running restic")

	cmd := newCmd(ctx, args...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = os.Stderr

	if stdin != nil {
		cmd.Stdin = stdin
	}

	if err := cmd.Run(); err != nil {
		return buf.Bytes(), fmt.Errorf("restic %v: %w", args, err)
	}
	return buf.Bytes(), nil
}
