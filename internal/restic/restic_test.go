package restic

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/scootec/rdb/internal/restic/restictest"
)

func TestParseBackupSummary(t *testing.T) {
	tests := []struct {
		name string
		out  string
		want string
	}{
		{
			"status lines then summary",
			`{"message_type":"status","percent_done":0.5}
{"message_type":"status","percent_done":1}
{"message_type":"summary","files_new":1,"total_bytes_processed":1024,"snapshot_id":"605b3eee12345678"}
`,
			"605b3eee12345678",
		},
		{
			"summary only",
			`{"message_type":"summary","snapshot_id":"abc123"}`,
			"abc123",
		},
		{
			"no summary message",
			`{"message_type":"status","percent_done":1}`,
			"",
		},
		{
			"empty output",
			"",
			"",
		},
		{
			"non-JSON noise is skipped",
			"warning: something\n{\"message_type\":\"summary\",\"snapshot_id\":\"abc123\"}\n",
			"abc123",
		},
		{
			"summary without snapshot ID",
			`{"message_type":"summary","files_new":1}`,
			"",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseBackupSummary([]byte(tt.out)); got != tt.want {
				t.Errorf("parseBackupSummary() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestTagAddArgs(t *testing.T) {
	got := tagAddArgs("abc123", []string{"partial"})
	want := []string{"tag", "--add", "partial", "abc123"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("tagAddArgs() = %v, want %v", got, want)
	}
}

func TestExcludePartial(t *testing.T) {
	snaps := []Snapshot{
		{ShortID: "good1", Tags: []string{"rdb", "postgres"}},
		{ShortID: "bad", Tags: []string{"rdb", "mysql", "partial"}},
		{ShortID: "good2", Tags: []string{"rdb", "volume"}},
	}
	got := excludePartial(snaps)
	if len(got) != 2 || got[0].ShortID != "good1" || got[1].ShortID != "good2" {
		t.Errorf("excludePartial() = %v, want partial-tagged snapshot removed", got)
	}
}

func TestBackupDirArgs(t *testing.T) {
	tests := []struct {
		name string
		path string
		host string
		tags []string
		want []string
	}{
		{
			"host and tags",
			"/var/lib/docker/volumes/myapp_data/_data", "rdb",
			[]string{"rdb", "volume", "project:myapp", "service:app"},
			[]string{
				"backup", "/var/lib/docker/volumes/myapp_data/_data",
				"--host", "rdb",
				"--tag", "rdb", "--tag", "volume", "--tag", "project:myapp", "--tag", "service:app",
			},
		},
		{
			"empty host omits --host",
			"/data", "", []string{"rdb"},
			[]string{"backup", "/data", "--tag", "rdb"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := backupDirArgs(tt.path, tt.host, tt.tags); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("backupDirArgs(%q, %q, %v) = %v, want %v", tt.path, tt.host, tt.tags, got, tt.want)
			}
		})
	}
}

func TestBackupStdinArgs(t *testing.T) {
	tests := []struct {
		name     string
		filename string
		host     string
		tags     []string
		want     []string
	}{
		{
			"host and tags",
			"databases/myapp/db/postgres/all_databases.sql", "rdb",
			[]string{"rdb", "postgres", "project:myapp", "service:db"},
			[]string{
				"backup", "--json", "--stdin", "--stdin-filename", "databases/myapp/db/postgres/all_databases.sql",
				"--host", "rdb",
				"--tag", "rdb", "--tag", "postgres", "--tag", "project:myapp", "--tag", "service:db",
			},
		},
		{
			"empty host omits --host",
			"dump.sql", "", nil,
			[]string{"backup", "--json", "--stdin", "--stdin-filename", "dump.sql"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := backupStdinArgs(tt.filename, tt.host, tt.tags); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("backupStdinArgs(%q, %q, %v) = %v, want %v", tt.filename, tt.host, tt.tags, got, tt.want)
			}
		})
	}
}

func TestForgetArgs(t *testing.T) {
	tests := []struct {
		name   string
		policy RetentionPolicy
		want   []string
	}{
		{
			"base policy scopes to rdb tag and groups by paths,tags",
			RetentionPolicy{Daily: 7, Weekly: 4, Monthly: 12, Yearly: 3},
			[]string{
				"forget",
				"--tag", "rdb",
				"--group-by", "paths,tags",
				"--keep-daily", "7",
				"--keep-weekly", "4",
				"--keep-monthly", "12",
				"--keep-yearly", "3",
			},
		},
		{
			"optional keeps appended when set",
			RetentionPolicy{Daily: 7, Weekly: 4, Monthly: 12, Yearly: 3, Last: 5, Hourly: 24, Within: "30d"},
			[]string{
				"forget",
				"--tag", "rdb",
				"--group-by", "paths,tags",
				"--keep-daily", "7",
				"--keep-weekly", "4",
				"--keep-monthly", "12",
				"--keep-yearly", "3",
				"--keep-last", "5",
				"--keep-hourly", "24",
				"--keep-within", "30d",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := forgetArgs(tt.policy); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("forgetArgs(%+v) = %v, want %v", tt.policy, got, tt.want)
			}
		})
	}
}

func TestRestoreArgs(t *testing.T) {
	tests := []struct {
		name       string
		snapshotID string
		target     string
		includes   []string
		want       []string
	}{
		{
			"no includes never deletes",
			"abc123", "/", nil,
			[]string{"restore", "abc123", "--target", "/", "--verify"},
		},
		{
			"single include scopes the restore and its deletions",
			"abc123", "/", []string{"/var/lib/docker/volumes/myapp_data/_data"},
			[]string{"restore", "abc123", "--target", "/", "--verify", "--delete", "--include", "/var/lib/docker/volumes/myapp_data/_data"},
		},
		{
			"multiple includes",
			"abc123", "/", []string{"/data/a", "/data/b"},
			[]string{"restore", "abc123", "--target", "/", "--verify", "--delete", "--include", "/data/a", "--include", "/data/b"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := restoreArgs(tt.snapshotID, tt.target, tt.includes, true); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("restoreArgs(%q, %q, %v) = %v, want %v", tt.snapshotID, tt.target, tt.includes, got, tt.want)
			}
		})
	}
}

func TestRestoreArgsKeepingOtherFiles(t *testing.T) {
	got := restoreArgs("abc123", "/", []string{"/data"}, false)
	want := []string{"restore", "abc123", "--target", "/", "--verify", "--include", "/data"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("restoreArgs() = %v, want %v", got, want)
	}
}

func TestClassifyProbeExit(t *testing.T) {
	tests := []struct {
		name string
		code int
		want probeAction
	}{
		{"success means repo exists", 0, probeRepoOK},
		{"exit 10 means repo missing", exitRepoDoesNotExist, probeRepoMissing},
		{"exit 12 means wrong password", exitWrongPassword, probeFatal},
		{"generic failure retries", 1, probeRetry},
		{"lock failure retries", 11, probeRetry},
		{"signal death retries", -1, probeRetry},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyProbeExit(tt.code); got != tt.want {
				t.Errorf("classifyProbeExit(%d) = %v, want %v", tt.code, got, tt.want)
			}
		})
	}
}

// fakeRestic installs a shell script as the restic binary that exits with the
// given code on "cat config", writes stderrMsg to stderr, and appends each
// invocation's first argument to a log file. It returns the log file path.
func fakeRestic(t *testing.T, probeExit int, stderrMsg string) string {
	t.Helper()
	dir := t.TempDir()
	callLog := filepath.Join(dir, "calls")
	script := filepath.Join(dir, "restic")
	body := fmt.Sprintf(`#!/bin/sh
echo "$1" >> %q
if [ "$1" = "cat" ]; then
  echo %q >&2
  exit %d
fi
exit 0
`, callLog, stderrMsg, probeExit)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	orig := resticBinary
	resticBinary = script
	t.Cleanup(func() { resticBinary = orig })

	origBackoff := initProbeBackoff
	initProbeBackoff = time.Millisecond
	t.Cleanup(func() { initProbeBackoff = origBackoff })

	return callLog
}

// calls returns the commands the fake restic recorded, e.g. ["cat", "init"].
func calls(t *testing.T, callLog string) []string {
	t.Helper()
	data, err := os.ReadFile(callLog)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	return strings.Fields(string(data))
}

func TestInitRepoExistingRepoSkipsInit(t *testing.T) {
	callLog := fakeRestic(t, 0, "")

	if err := New("").InitRepo(context.Background()); err != nil {
		t.Fatalf("InitRepo() = %v, want nil for existing repository", err)
	}
	if got := calls(t, callLog); !reflect.DeepEqual(got, []string{"cat"}) {
		t.Errorf("restic invocations = %v, want probe only", got)
	}
}

func TestInitRepoMissingRepoRunsInit(t *testing.T) {
	callLog := fakeRestic(t, exitRepoDoesNotExist, "repository does not exist")

	if err := New("").InitRepo(context.Background()); err != nil {
		t.Fatalf("InitRepo() = %v, want nil when init succeeds", err)
	}
	if got := calls(t, callLog); !reflect.DeepEqual(got, []string{"cat", "init"}) {
		t.Errorf("restic invocations = %v, want probe then init", got)
	}
}

func TestInitRepoWrongPasswordFailsWithoutInitOrRetry(t *testing.T) {
	callLog := fakeRestic(t, exitWrongPassword, "wrong password or no key found")

	err := New("").InitRepo(context.Background())
	if err == nil {
		t.Fatal("InitRepo() = nil, want error for wrong password")
	}
	if !strings.Contains(err.Error(), "RESTIC_PASSWORD") || !strings.Contains(err.Error(), "wrong password or no key found") {
		t.Errorf("InitRepo() error = %q, want mention of RESTIC_PASSWORD and restic's stderr", err)
	}
	if got := calls(t, callLog); !reflect.DeepEqual(got, []string{"cat"}) {
		t.Errorf("restic invocations = %v, want a single probe with no init and no retry", got)
	}
}

func TestInitRepoTransientErrorRetriesThenFailsWithStderr(t *testing.T) {
	callLog := fakeRestic(t, 1, "Fatal: unable to open config file: connection refused")

	err := New("").InitRepo(context.Background())
	if err == nil {
		t.Fatal("InitRepo() = nil, want error for transient backend failure")
	}
	if !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("InitRepo() error = %q, want probe stderr included", err)
	}
	if !strings.Contains(err.Error(), "exit code 1") {
		t.Errorf("InitRepo() error = %q, want exit code included", err)
	}
	got := calls(t, callLog)
	want := []string{"cat", "cat", "cat"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("restic invocations = %v, want %d probe attempts and no init", got, initProbeAttempts)
	}
}

func TestInitRepoCancelledContextStopsRetrying(t *testing.T) {
	callLog := fakeRestic(t, 1, "backend outage")

	origBackoff := initProbeBackoff
	initProbeBackoff = time.Hour
	t.Cleanup(func() { initProbeBackoff = origBackoff })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	err := New("").InitRepo(ctx)
	if err == nil {
		t.Fatal("InitRepo() = nil, want error with cancelled context")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("InitRepo() took %v with a cancelled context, want fast failure", elapsed)
	}
	if got := calls(t, callLog); len(got) > 1 {
		t.Errorf("restic invocations = %v, want no retries after context cancellation", got)
	}
}

func TestRunCancellationAbortsCommand(t *testing.T) {
	orig := resticBinary
	resticBinary = "sleep"
	defer func() { resticBinary = orig }()

	r := New("")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- r.run(ctx, nil, "60") }()

	// Give the command a moment to start before cancelling.
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("run() = nil, want error after cancellation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run() still blocked 5s after cancellation — context does not abort the command")
	}
}

func TestRunCapturePreexpiredContextFails(t *testing.T) {
	orig := resticBinary
	resticBinary = "sleep"
	defer func() { resticBinary = orig }()

	r := New("")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	if _, err := r.runCapture(ctx, nil, "60"); err == nil {
		t.Fatal("runCapture() = nil, want error for already-cancelled context")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("runCapture() took %v with a cancelled context, want fast failure", elapsed)
	}
}

// fakeDumpBinary installs a shell script as the restic binary that prints
// output to stdout and exits with the given code.
func fakeDumpBinary(t *testing.T, output string, exitCode int) {
	t.Helper()
	script := filepath.Join(t.TempDir(), "restic")
	body := fmt.Sprintf("#!/bin/sh\nprintf %%s %q\nexit %d\n", output, exitCode)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	orig := resticBinary
	resticBinary = script
	t.Cleanup(func() { resticBinary = orig })
}

func TestDumpSuccessReadsToEOF(t *testing.T) {
	fakeDumpBinary(t, "SELECT 1;", 0)

	reader, err := New("").Dump(context.Background(), "abc123", "/databases/db.sql")
	if err != nil {
		t.Fatalf("Dump() error = %v", err)
	}
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("ReadAll() error = %v, want nil", err)
	}
	if string(got) != "SELECT 1;" {
		t.Errorf("ReadAll() = %q, want %q", got, "SELECT 1;")
	}
	if err := reader.Close(); err != nil {
		t.Errorf("Close() error = %v, want nil", err)
	}
}

func TestDumpFailureSurfacesAsReadError(t *testing.T) {
	fakeDumpBinary(t, "SELECT 1; -- truncated", 1)

	reader, err := New("").Dump(context.Background(), "abc123", "/databases/db.sql")
	if err != nil {
		t.Fatalf("Dump() error = %v", err)
	}
	got, err := io.ReadAll(reader)
	if err == nil {
		t.Fatal("ReadAll() error = nil, want restic's non-zero exit reported instead of EOF")
	}
	if string(got) != "SELECT 1; -- truncated" {
		t.Errorf("ReadAll() = %q, want the partial output still delivered", got)
	}
	if err := reader.Close(); err == nil {
		t.Error("Close() error = nil, want the same exit failure")
	}
}

// Run with -race: Close and a Read that reaches EOF both wait for the command.
func TestCmdReaderCloseDuringEOF(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 0.1; exit 3")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	r := &cmdReader{cmd: cmd, ReadCloser: io.NopCloser(strings.NewReader(""))}

	readErr := make(chan error, 1)
	go func() {
		_, err := r.Read(make([]byte, 1))
		readErr <- err
	}()
	closeErr := r.Close()

	// Both must see the command's own failure, not a second Wait's error.
	for name, err := range map[string]error{"Read": <-readErr, "Close": closeErr} {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
			t.Errorf("%s() error = %v, want exit status 3", name, err)
		}
	}
}

// recordArgs installs a restic binary that succeeds, prints an empty JSON list
// and records each invocation's arguments, one invocation per line.
func recordArgs(t *testing.T) (invocations func() []string) {
	t.Helper()
	dir := t.TempDir()
	argLog := filepath.Join(dir, "args")
	script := filepath.Join(dir, "restic")
	body := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\necho '[]'\n", argLog)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	orig := resticBinary
	resticBinary = script
	t.Cleanup(func() { resticBinary = orig })

	return func() []string {
		data, err := os.ReadFile(argLog)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
}

func TestLockingCommandsWaitForLock(t *testing.T) {
	ctx := context.Background()
	r := New("")
	commands := map[string]func() error{
		"backup": func() error { return r.BackupDir(ctx, "/data", nil) },
		"backup --json": func() error {
			_, err := r.BackupFromStdin(ctx, "dump.sql", strings.NewReader(""), nil)
			return err
		},
		"forget --tag":    func() error { return r.Forget(ctx, RetentionPolicy{}) },
		"forget abc":      func() error { return r.ForgetSnapshot(ctx, "abc") },
		"tag":             func() error { return r.TagSnapshot(ctx, "abc", []string{"partial"}) },
		"prune":           func() error { return r.Prune(ctx) },
		"check":           func() error { return r.Check(ctx) },
		"snapshots abc":   func() error { _, err := r.SnapshotsByID(ctx, "abc"); return err },
		"snapshots --tag": func() error { _, err := r.SnapshotsAll(ctx); return err },
		"restore":         func() error { return r.Restore(ctx, "abc", "/", []string{"/data"}, true) },
		"dump": func() error {
			reader, err := r.Dump(ctx, "abc", "/dump.sql")
			if err != nil {
				return err
			}
			if _, err := io.Copy(io.Discard, reader); err != nil {
				return err
			}
			return reader.Close()
		},
	}

	for prefix, command := range commands {
		t.Run(prefix, func(t *testing.T) {
			invocations := recordArgs(t)
			if err := command(); err != nil {
				t.Fatal(err)
			}
			got := invocations()
			if len(got) != 1 || !strings.HasPrefix(got[0], prefix) || strings.Count(got[0], "--retry-lock 2m0s") != 1 {
				t.Errorf("restic invocations = %q, want one %q with --retry-lock 2m0s", got, prefix)
			}
			// Restic announces a lock wait on stdout, i.e. inside the dump.
			if prefix == "dump" && !strings.Contains(got[0], "--quiet") {
				t.Errorf("restic invocation = %q, want --quiet", got[0])
			}
		})
	}
}

func TestUnlockRemovesOnlyStaleLocks(t *testing.T) {
	invocations := recordArgs(t)
	if err := New("").Unlock(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := invocations(); !reflect.DeepEqual(got, []string{"unlock"}) {
		t.Errorf("restic invocations = %q, want plain unlock", got)
	}
}

func TestInitRepoProbeDoesNotLock(t *testing.T) {
	invocations := recordArgs(t)
	if err := New("").InitRepo(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := invocations(); !reflect.DeepEqual(got, []string{"cat config --no-lock"}) {
		t.Errorf("restic invocations = %q, want a probe without a lock", got)
	}
}

func TestMain(m *testing.M) { restictest.Main(m) }

// readerFunc is an io.Reader made of a function.
type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// failing returns a reader that emits some data and fails with err once the
// backup is reading.
func failing(bin restictest.Binary, err error) io.Reader {
	return io.MultiReader(strings.NewReader("CREATE TABLE t;"), readerFunc(func([]byte) (int, error) {
		bin.WaitReading()
		return 0, err
	}))
}

func backupStdin(t *testing.T, ctx context.Context, reader io.Reader) (string, error) {
	t.Helper()
	type result struct {
		id  string
		err error
	}
	done := make(chan result, 1)
	go func() {
		id, err := New("").BackupFromStdin(ctx, "dump.sql", reader, nil)
		done <- result{id, err}
	}()
	select {
	case res := <-done:
		return res.id, res.err
	case <-time.After(8 * time.Second):
		t.Fatal("BackupFromStdin() still blocked after 8s")
		return "", nil
	}
}

func TestBackupFromStdinCommitsCompleteInput(t *testing.T) {
	restictest.Install(t, restictest.Stops)
	id, err := backupStdin(t, context.Background(), strings.NewReader(strings.Repeat("x", 1<<20)))
	if id != restictest.SnapshotID || err != nil {
		t.Fatalf("BackupFromStdin() = %q, %v, want the snapshot", id, err)
	}
}

func TestBackupFromStdinReadErrorPreventsCommit(t *testing.T) {
	bin := restictest.Install(t, restictest.Stops)
	broken := errors.New("dump died")
	id, err := backupStdin(t, context.Background(), failing(bin, broken))
	if !errors.Is(err, broken) {
		t.Errorf("error = %v, want the reader's error", err)
	}
	if id != "" {
		t.Errorf("snapshot = %q, want none committed", id)
	}
}

// A restic that ignores the interrupt must be killed while its stdin is still
// open, since it would commit at the end of it.
func TestBackupFromStdinKillsUnresponsiveRestic(t *testing.T) {
	orig := interruptWaitDelay
	interruptWaitDelay = 300 * time.Millisecond
	t.Cleanup(func() { interruptWaitDelay = orig })

	bin := restictest.Install(t, restictest.Ignores)
	broken := errors.New("dump died")
	source := failing(bin, broken)
	early := make(chan bool, 1)
	id, err := backupStdin(t, context.Background(), readerFunc(func(p []byte) (int, error) {
		n, err := source.Read(p)
		if err != nil {
			time.AfterFunc(interruptWaitDelay/2, func() { early <- bin.SawEOF() })
		}
		return n, err
	}))
	if !errors.Is(err, broken) || id != "" {
		t.Errorf("BackupFromStdin() = %q, %v, want no snapshot and the reader's error", id, err)
	}
	if <-early {
		t.Error("stdin was closed before the interrupted restic had stopped")
	}
}

func TestBackupFromStdinCancelled(t *testing.T) {
	bin := restictest.Install(t, restictest.Stops)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The reader never returns, not even on cancellation.
	block := make(chan struct{})
	defer close(block)
	id, err := backupStdin(t, ctx, readerFunc(func([]byte) (int, error) {
		bin.WaitReading()
		cancel()
		<-block
		return 0, io.EOF
	}))
	if !errors.Is(err, context.Canceled) || id != "" {
		t.Errorf("BackupFromStdin() = %q, %v, want no snapshot and context.Canceled", id, err)
	}
}

// A restic that fails by itself is reported at once, although the dump is
// silent and its Read still pending.
func TestBackupFromStdinResticFailsWhileReaderBlocked(t *testing.T) {
	fakeDumpBinary(t, `{"message_type":"summary","snapshot_id":"abc123"}`, 3)
	block := make(chan struct{})
	defer close(block)
	id, err := backupStdin(t, context.Background(), readerFunc(func([]byte) (int, error) {
		<-block
		return 0, io.EOF
	}))
	if err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Errorf("error = %v, want restic's exit status", err)
	}
	if id != "abc123" {
		t.Errorf("snapshot = %q, want the committed one for cleanup", id)
	}
}

func TestNoticeWriter(t *testing.T) {
	for _, writes := range [][]string{
		{"signal interrupt received, cleaning up\n"},
		{"warning\nsignal interrupt rec", "eived, clea", "ning up", " again received, cleaning up"},
	} {
		var out strings.Builder
		seen := 0
		w := &noticeWriter{w: &out, notice: interruptNotice, seen: func() { seen++ }}
		for _, s := range writes {
			if _, err := io.WriteString(w, s); err != nil {
				t.Fatal(err)
			}
		}
		if seen != 1 {
			t.Errorf("%q: notice seen %d times, want once", writes, seen)
		}
		if out.String() != strings.Join(writes, "") {
			t.Errorf("output = %q, want it passed through", out.String())
		}
	}
}
