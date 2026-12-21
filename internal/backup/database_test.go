package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/scootec/rdb/internal/docker"
	"github.com/scootec/rdb/internal/restic"
)

// dumpOf is a dump that emits data and then ends with err, or cleanly if err
// is nil.
func dumpOf(data string, err error) io.Reader {
	if err == nil {
		return strings.NewReader(data)
	}
	return io.MultiReader(strings.NewReader(data), iotest.ErrReader(err))
}

// fakeRestic records the restic interactions performed by streamDumpToRestic.
type fakeRestic struct {
	snapshotID string
	backupErr  error
	forgetErr  error
	tagErr     error

	backupFilename string
	backupTags     []string
	bytesStreamed  int64
	forgotten      []string
	tagged         []string
	addedTags      []string
}

func (f *fakeRestic) BackupFromStdin(_ context.Context, filename string, reader io.Reader, tags []string) (string, error) {
	f.backupFilename = filename
	f.backupTags = tags
	n, copyErr := io.Copy(io.Discard, reader)
	f.bytesStreamed = n
	// Like os/exec: restic's own failure hides the error from its stdin.
	if f.backupErr != nil {
		return f.snapshotID, f.backupErr
	}
	if copyErr != nil {
		return f.snapshotID, fmt.Errorf("restic [backup]: %w", copyErr)
	}
	return f.snapshotID, nil
}

func (f *fakeRestic) ForgetSnapshot(_ context.Context, snapshotID string) error {
	f.forgotten = append(f.forgotten, snapshotID)
	return f.forgetErr
}

func (f *fakeRestic) TagSnapshot(_ context.Context, snapshotID string, tags []string) error {
	f.tagged = append(f.tagged, snapshotID)
	f.addedTags = append(f.addedTags, tags...)
	return f.tagErr
}

var testCtr = docker.ContainerInfo{Name: "myapp-db-1", Project: "myapp", Service: "db"}

func TestStreamDumpToResticSuccess(t *testing.T) {
	rc := &fakeRestic{snapshotID: "abc123"}

	err := streamDumpToRestic(context.Background(), dumpOf("CREATE TABLE t;", nil), rc, testCtr, "postgres")
	if err != nil {
		t.Fatalf("streamDumpToRestic() error = %v, want nil", err)
	}
	if rc.bytesStreamed == 0 {
		t.Error("no bytes were streamed to restic")
	}
	if rc.backupFilename != "databases/myapp/db/postgres/all_databases.sql" {
		t.Errorf("backup filename = %q", rc.backupFilename)
	}
	if want := []string{"rdb", "postgres", "project:myapp", "service:db"}; !reflect.DeepEqual(rc.backupTags, want) {
		t.Errorf("backup tags = %v, want %v", rc.backupTags, want)
	}
	if len(rc.forgotten) != 0 || len(rc.tagged) != 0 {
		t.Errorf("successful dump must not forget/tag snapshots, got forget=%v tag=%v", rc.forgotten, rc.tagged)
	}
}

var errDump = errors.New("exec command exited with code 2: mysqldump: Got error: 1146")

// TestStreamDumpToResticFailures covers issue #1: a dump that emits bytes and
// then fails has already committed a restic snapshot; that snapshot must be
// deleted, or tagged partial, and the failure reported.
func TestStreamDumpToResticFailures(t *testing.T) {
	locked := errors.New("repo locked")
	tests := []struct {
		name       string
		rc         *fakeRestic
		dumpErr    error
		want       []string
		wantForgot bool
		wantTagged bool
	}{
		{
			name:       "dump fails",
			rc:         &fakeRestic{snapshotID: "abc123"},
			dumpErr:    errDump,
			want:       []string{"myapp-db-1/mysql", "exited with code 2", "1146"},
			wantForgot: true,
		},
		{
			name:       "snapshot cannot be deleted",
			rc:         &fakeRestic{snapshotID: "abc123", forgetErr: locked},
			dumpErr:    errDump,
			want:       []string{"exited with code 2"},
			wantForgot: true,
			wantTagged: true,
		},
		{
			name:       "snapshot cannot be deleted or tagged",
			rc:         &fakeRestic{snapshotID: "abc123", forgetErr: locked, tagErr: locked},
			dumpErr:    errDump,
			want:       []string{"exited with code 2"},
			wantForgot: true,
			wantTagged: true,
		},
		{
			// Restic's summary could not be parsed: there is nothing to
			// delete, but the dump failure must still be reported.
			name:    "dump fails and snapshot ID is unknown",
			rc:      &fakeRestic{},
			dumpErr: errDump,
			want:    []string{"exited with code 2"},
		},
		{
			name:       "restic fails after committing",
			rc:         &fakeRestic{snapshotID: "abc123", backupErr: errors.New("exit status 3")},
			want:       []string{"restic backup stdin", "exit status 3"},
			wantForgot: true,
		},
		{
			name:    "dump and restic both fail",
			rc:      &fakeRestic{backupErr: errors.New("exit status 3")},
			dumpErr: errDump,
			want:    []string{"exited with code 2", "1146", "exit status 3"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := streamDumpToRestic(context.Background(), dumpOf("-- truncated", tt.dumpErr), tt.rc, testCtr, "mysql")
			if err == nil {
				t.Fatal("streamDumpToRestic() = nil, want error")
			}
			if tt.dumpErr != nil && !errors.Is(err, tt.dumpErr) {
				t.Errorf("error %q does not wrap the dump's error", err)
			}
			for _, part := range tt.want {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("error %q does not contain %q", err, part)
				}
			}
			var wantForgotten, wantTagged, wantTags []string
			if tt.wantForgot {
				wantForgotten = []string{"abc123"}
			}
			if tt.wantTagged {
				wantTagged, wantTags = []string{"abc123"}, []string{"partial"}
			}
			if !reflect.DeepEqual(tt.rc.forgotten, wantForgotten) {
				t.Errorf("forgotten = %v, want %v", tt.rc.forgotten, wantForgotten)
			}
			if !reflect.DeepEqual(tt.rc.tagged, wantTagged) || !reflect.DeepEqual(tt.rc.addedTags, wantTags) {
				t.Errorf("tagged = %v with %v, want %v with %v", tt.rc.tagged, tt.rc.addedTags, wantTagged, wantTags)
			}
		})
	}
}

func TestStreamDumpToResticKeepsDumpAfterLateCancellation(t *testing.T) {
	// The run's context may expire right after restic finishes; a dump that
	// was read to its clean end is verified and must be kept.
	rc := &fakeRestic{snapshotID: "abc123"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := streamDumpToRestic(ctx, dumpOf("data", nil), rc, testCtr, "postgres"); err != nil {
		t.Fatalf("streamDumpToRestic() error = %v, want nil for a complete dump", err)
	}
	if len(rc.forgotten) != 0 || len(rc.tagged) != 0 {
		t.Errorf("forget=%v tag=%v, want good snapshot kept", rc.forgotten, rc.tagged)
	}
}

// TestStreamDumpToResticRealRunner runs restic.Runner with a script in place
// of restic, to check what really happens when restic's stdin fails.
func TestStreamDumpToResticRealRunner(t *testing.T) {
	const summary = `echo '{"message_type":"summary","snapshot_id":"abc123"}'`
	tests := []struct {
		name       string
		backup     string // shell run for "restic backup"
		dump       io.Reader
		want       []string // empty for success
		wantForgot bool
	}{
		{"success", "cat >/dev/null; " + summary, dumpOf("data", nil), nil, false},
		{"dump fails, restic commits", "cat >/dev/null; " + summary, dumpOf("data", errDump), []string{"exited with code 2", "1146"}, true},
		{"dump fails, restic commits and exits 3", "cat >/dev/null; " + summary + "; exit 3", dumpOf("data", errDump), []string{"exited with code 2", "1146", "exit status 3"}, true},
		{"restic exits 0 without reading the dump", summary, endlessDump{}, []string{"before the end of the dump"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			script := "#!/bin/sh\necho \"$1 $2\" >>'" + calls + "'\n[ \"$1\" = backup ] || exit 0\n" + tt.backup + "\n"
			if err := os.WriteFile(filepath.Join(dir, "restic"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

			err := streamDumpToRestic(context.Background(), tt.dump, restic.New(""), testCtr, "mysql")
			if (err != nil) != (len(tt.want) > 0) {
				t.Fatalf("streamDumpToRestic() error = %v, want %q", err, tt.want)
			}
			for _, part := range tt.want {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("error %q does not contain %q", err, part)
				}
			}
			log, readErr := os.ReadFile(calls)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if got := strings.Contains(string(log), "forget abc123"); got != tt.wantForgot {
				t.Errorf("restic calls = %q, want snapshot forgotten: %t", log, tt.wantForgot)
			}
		})
	}
}

// endlessDump never ends, so only the reader stopping can finish the copy.
type endlessDump struct{}

func (endlessDump) Read(p []byte) (int, error) { return len(p), nil }
