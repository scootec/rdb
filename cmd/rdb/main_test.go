package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/scootec/rdb/internal/restic"
	"github.com/scootec/rdb/internal/restore"
)

// TestMain lets the test binary stand in for rdb: with RDB_TEST_MAIN set it
// runs main instead of the tests, so exit codes and output can be checked.
func TestMain(m *testing.M) {
	if os.Getenv("RDB_TEST_MAIN") != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

func TestCommandsWithoutConfiguration(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantExit   int
		wantStdout string // substring; empty means no output
		wantStderr string
	}{
		{"help", []string{"help"}, 0, "Usage: rdb <command>", ""},
		{"--help", []string{"--help"}, 0, "Usage: rdb <command>", ""},
		{"-h", []string{"-h"}, 0, "Usage: rdb <command>", ""},
		{"no command", nil, 1, "", "Usage: rdb <command>"},
		{"unknown command", []string{"bakcup"}, 1, "", "unknown command: bakcup"},
		{"known command needs configuration", []string{"health"}, 1, "", "RESTIC_REPOSITORY is required"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], tt.args...)
			cmd.Env = []string{"RDB_TEST_MAIN=1"}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr

			exit := 0
			var exitErr *exec.ExitError
			if err := cmd.Run(); errors.As(err, &exitErr) {
				exit = exitErr.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}

			if exit != tt.wantExit {
				t.Errorf("exit code = %d, want %d", exit, tt.wantExit)
			}
			checkOutput(t, "stdout", stdout.String(), tt.wantStdout)
			checkOutput(t, "stderr", stderr.String(), tt.wantStderr)
			if tt.name == "unknown command" && strings.Contains(stderr.String(), "configuration error") {
				t.Errorf("stderr = %q, want no configuration error", stderr.String())
			}
		})
	}
}

func checkOutput(t *testing.T, stream, got, want string) {
	t.Helper()
	if want == "" && got != "" {
		t.Errorf("%s = %q, want nothing", stream, got)
	}
	if !strings.Contains(got, want) {
		t.Errorf("%s = %q, want it to contain %q", stream, got, want)
	}
}

func TestParseRestoreArgs(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    restore.Options
		wantErr bool
	}{
		{"snapshot only", []string{"abc123"}, restore.Options{SnapshotID: "abc123"}, false},
		{"output with separate value", []string{"abc123", "--output", "/tmp/dump.sql"},
			restore.Options{SnapshotID: "abc123", OutputPath: "/tmp/dump.sql"}, false},
		{"output with equals", []string{"abc123", "--output=/tmp/dump.sql"},
			restore.Options{SnapshotID: "abc123", OutputPath: "/tmp/dump.sql"}, false},
		{"flags before snapshot", []string{"--stop", "abc123", "--force"},
			restore.Options{SnapshotID: "abc123", Stop: true, Force: true}, false},
		{"missing snapshot", nil, restore.Options{}, true},
		{"flags but no snapshot", []string{"--stop"}, restore.Options{}, true},
		{"output without value", []string{"abc123", "--output"}, restore.Options{}, true},
		{"output with empty equals", []string{"abc123", "--output="}, restore.Options{}, true},
		{"output followed by a flag", []string{"abc123", "--output", "--force"}, restore.Options{}, true},
		{"misspelled flag", []string{"abc123", "--ouput", "/tmp/dump.sql"}, restore.Options{}, true},
		{"single-dash flag", []string{"abc123", "-o", "/tmp/dump.sql"}, restore.Options{}, true},
		{"second positional", []string{"abc123", "def456"}, restore.Options{}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseRestoreArgs(tt.args)
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseRestoreArgs(%v) error = %v, wantErr %v", tt.args, err, tt.wantErr)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseRestoreArgs(%v) = %+v, want %+v", tt.args, got, tt.want)
			}
		})
	}
}

func TestPrintSnapshots(t *testing.T) {
	snaps := []restic.Snapshot{
		{ShortID: "abc123", Time: "2026-03-28T02:00:00Z", Paths: []string{"/srv/a"}, Tags: []string{"rdb", "volume", "project:myapp", "service:app"}},
		{ShortID: "def456", Time: "2026-03-28T02:00:00Z", Paths: []string{"/srv/b"}, Tags: []string{"incomplete", "project:myapp", "rdb", "service:app", "volume"}},
	}
	var out bytes.Buffer
	printSnapshots(&out, snaps, time.UTC)

	var got [][]string
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		got = append(got, strings.Fields(line))
	}
	want := [][]string{
		{"ID", "Time", "Type", "Project", "Service", "Path", "State"},
		{"--", "----", "----", "-------", "-------", "----", "-----"},
		{"abc123", "2026-03-28", "02:00", "volume", "myapp", "app", "/srv/a"},
		{"def456", "2026-03-28", "02:00", "volume", "myapp", "app", "/srv/b", "incomplete"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("table = %q, want %q", got, want)
	}
}
