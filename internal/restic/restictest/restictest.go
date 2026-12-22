// Package restictest provides a stand-in for the restic binary that reads
// stdin and handles SIGINT as restic does. It is a Go program because a shell
// script cannot be one: sh occasionally misses a SIGINT that arrives just
// before it starts to wait.
package restictest

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Mode is how the stand-in reacts to SIGINT during a backup.
type Mode string

const (
	// Stops is what restic does: it announces the interrupt, stays until its
	// stdin ends and then exits without a snapshot.
	Stops Mode = "stops"
	// Commits announces the interrupt but commits a snapshot all the same.
	Commits Mode = "commits"
	// Ignores does not react and commits a snapshot when its stdin ends.
	Ignores Mode = "ignores"
)

// SnapshotID is the snapshot that the stand-in commits.
const SnapshotID = "abc123"

const (
	envMode = "RDB_TEST_RESTIC_MODE"
	envDir  = "RDB_TEST_RESTIC_DIR"
)

// Binary is an installed stand-in.
type Binary struct{ dir string }

// Install makes the test binary the "restic" on PATH for the rest of the
// test. The test's package must call Main from TestMain.
func Install(t *testing.T, mode Mode) Binary {
	t.Helper()
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(dir, "restic")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(envMode, string(mode))
	t.Setenv(envDir, dir)
	return Binary{dir}
}

// WaitReading blocks until a backup handles SIGINT and reads its stdin.
func (b Binary) WaitReading() {
	for !b.has("reading") {
		time.Sleep(time.Millisecond)
	}
}

// SawEOF reports whether a backup has seen the end of its stdin.
func (b Binary) SawEOF() bool { return b.has("eof") }

// Calls returns the arguments of each invocation, one per line.
func (b Binary) Calls(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(b.dir, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (b Binary) has(name string) bool {
	_, err := os.Stat(filepath.Join(b.dir, name))
	return err == nil
}

// Main runs the tests, or the stand-in if this process was started as one.
func Main(m *testing.M) {
	if mode := os.Getenv(envMode); mode != "" && filepath.Base(os.Args[0]) == "restic" {
		os.Exit(run(Mode(mode), os.Getenv(envDir), os.Args[1:]))
	}
	os.Exit(m.Run())
}

func run(mode Mode, dir string, args []string) int {
	sigint := make(chan os.Signal, 1)
	signal.Notify(sigint, os.Interrupt)

	calls, err := os.OpenFile(filepath.Join(dir, "calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintln(calls, strings.Join(args, " "))
	calls.Close()
	if len(args) == 0 || args[0] != "backup" {
		return 0
	}

	if err := os.WriteFile(filepath.Join(dir, "reading"), nil, 0o600); err != nil {
		return fail(err)
	}
	eof := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		_ = os.WriteFile(filepath.Join(dir, "eof"), nil, 0o600)
		close(eof)
	}()

	select {
	case <-eof:
	case <-sigint:
		if mode != Ignores {
			fmt.Fprintln(os.Stderr, "signal interrupt received, cleaning up")
		}
		<-eof
		if mode == Stops {
			return 130
		}
	}
	fmt.Printf("{\"message_type\":\"summary\",\"snapshot_id\":%q}\n", SnapshotID)
	return 0
}

func fail(err error) int {
	fmt.Fprintln(os.Stderr, err)
	return 1
}
