package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/scootec/rdb/internal/docker"
	"github.com/scootec/rdb/internal/restic"
	"github.com/scootec/rdb/internal/restic/restictest"
)

func testContainer(kind string) docker.ContainerInfo {
	return docker.ContainerInfo{
		ID: "db", Name: "myapp-db-1", Project: "myapp", Service: "db",
		BackupConfig: docker.BackupConfig{PostgresEnabled: kind == "postgres", MySQLEnabled: kind == "mysql"},
	}
}

func TestDumpSuccess(t *testing.T) {
	dc, rc := newHost(testContainer("postgres"))
	checkError(t, run(context.Background(), dc, rc))

	if rc.bytesStreamed == 0 {
		t.Error("no bytes were streamed to restic")
	}
	want := map[string][]string{
		"databases/myapp/db/postgres/all_databases.sql": {"rdb", "postgres", "project:myapp", "service:db"},
	}
	if !reflect.DeepEqual(rc.tags, want) {
		t.Errorf("backups = %v, want %v", rc.tags, want)
	}
	if len(rc.forgotten) != 0 || len(rc.tagged) != 0 {
		t.Errorf("successful dump must not forget/tag snapshots, got forget=%v tag=%v", rc.forgotten, rc.tagged)
	}
}

func TestDumpThatCannotStart(t *testing.T) {
	dc, rc := newHost(testContainer("postgres"))
	dc.execErr = errors.New("exec create: container is paused")
	checkError(t, run(context.Background(), dc, rc), "myapp-db-1", "container is paused")
	checkEvents(t, dc)
}

var errDump = errors.New("exec command exited with code 2: mysqldump: Got error: 1146")

// TestDumpFailures covers issue #1: if a failed dump did leave a restic
// snapshot, that snapshot must be deleted, or tagged partial, and the failure
// reported.
func TestDumpFailures(t *testing.T) {
	locked := errors.New("repo locked")
	tests := []struct {
		name       string
		rc         fakeRestic
		dumpErr    error
		want       []string
		wantForgot bool
		wantTagged bool
	}{
		{
			name:       "dump fails",
			rc:         fakeRestic{snapshotID: "abc123"},
			dumpErr:    errDump,
			want:       []string{"myapp-db-1/mysql", "exited with code 2", "1146"},
			wantForgot: true,
		},
		{
			name:       "snapshot cannot be deleted",
			rc:         fakeRestic{snapshotID: "abc123", forgetErr: locked},
			dumpErr:    errDump,
			want:       []string{"exited with code 2"},
			wantForgot: true,
			wantTagged: true,
		},
		{
			name:       "snapshot cannot be deleted or tagged",
			rc:         fakeRestic{snapshotID: "abc123", forgetErr: locked, tagErr: locked},
			dumpErr:    errDump,
			want:       []string{"exited with code 2"},
			wantForgot: true,
			wantTagged: true,
		},
		{
			// The usual case: restic was stopped before it committed.
			name:    "dump fails and there is no snapshot",
			rc:      fakeRestic{},
			dumpErr: errDump,
			want:    []string{"exited with code 2"},
		},
		{
			name:       "restic fails after committing",
			rc:         fakeRestic{snapshotID: "abc123", fail: map[string]error{"mysql": errors.New("exit status 3")}},
			want:       []string{"restic backup stdin", "exit status 3"},
			wantForgot: true,
		},
		{
			name:    "dump and restic both fail",
			rc:      fakeRestic{fail: map[string]error{"mysql": errors.New("exit status 3")}},
			dumpErr: errDump,
			want:    []string{"exited with code 2", "1146", "exit status 3"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dc, _ := newHost(testContainer("mysql"))
			dc.dump = dumpOf("-- truncated", tt.dumpErr)
			rc := &tt.rc
			rc.record = dc.Record

			err := run(context.Background(), dc, rc)
			checkError(t, err, tt.want...)
			if tt.dumpErr != nil && !errors.Is(err, tt.dumpErr) {
				t.Errorf("error %q does not wrap the dump's error", err)
			}
			var wantForgotten, wantTagged, wantTags []string
			if tt.wantForgot {
				wantForgotten = []string{"abc123"}
			}
			if tt.wantTagged {
				wantTagged, wantTags = []string{"abc123"}, []string{"partial"}
			}
			if !reflect.DeepEqual(rc.forgotten, wantForgotten) {
				t.Errorf("forgotten = %v, want %v", rc.forgotten, wantForgotten)
			}
			if !reflect.DeepEqual(rc.tagged, wantTagged) || !reflect.DeepEqual(rc.addedTags, wantTags) {
				t.Errorf("tagged = %v with %v, want %v with %v", rc.tagged, rc.addedTags, wantTagged, wantTags)
			}
		})
	}
}

func TestDumpKeptAfterLateCancellation(t *testing.T) {
	// The run's context may expire right after restic finishes; a dump that
	// was read to its clean end is verified and must be kept.
	dc, rc := newHost(testContainer("postgres"))
	ctx, cancel := context.WithCancel(context.Background())
	rc.during = map[string]func(){"postgres": cancel}

	checkError(t, run(ctx, dc, rc))
	if len(rc.forgotten) != 0 || len(rc.tagged) != 0 {
		t.Errorf("forget=%v tag=%v, want good snapshot kept", rc.forgotten, rc.tagged)
	}
}

func TestMain(m *testing.M) { restictest.Main(m) }

// dyingDump fails with errDump once restic is reading it.
type dyingDump struct{ bin restictest.Binary }

func (d dyingDump) Read([]byte) (int, error) {
	d.bin.WaitReading()
	return 0, errDump
}

// TestDumpWithRealRunner runs restic.Runner with a stand-in for the restic
// binary, to check that the two agree on what happens to a dump's snapshot.
func TestDumpWithRealRunner(t *testing.T) {
	tests := []struct {
		name       string
		mode       restictest.Mode
		dumpErr    bool
		want       []string // empty for success
		wantForgot bool
	}{
		{"success", restictest.Stops, false, nil, false},
		{"dump fails and restic is stopped", restictest.Stops, true, []string{"exited with code 2", "1146"}, false},
		{"dump fails and restic commits all the same", restictest.Commits, true, []string{"exited with code 2", "1146"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bin := restictest.Install(t, tt.mode)
			dc, _ := newHost(testContainer("mysql"))
			if tt.dumpErr {
				dc.dump = dyingDump{bin}
			}
			checkError(t, run(context.Background(), dc, restic.New("")), tt.want...)
			calls := bin.Calls(t)
			if got := strings.Contains(calls, "forget "+restictest.SnapshotID); got != tt.wantForgot {
				t.Errorf("restic calls = %q, want snapshot forgotten: %t", calls, tt.wantForgot)
			}
		})
	}
}

// Restic exiting 0 without having read the dump must not count as a backup.
func TestDumpNotReadToTheEnd(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho \"$1 $2\" >>'" + calls + `'
[ "$1" = backup ] && echo '{"message_type":"summary","snapshot_id":"abc123"}'
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "restic"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	dc, _ := newHost(testContainer("mysql"))
	dc.dump = endlessDump{}
	checkError(t, run(context.Background(), dc, restic.New("")), "before the end of the dump")
	log, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "forget abc123") {
		t.Errorf("restic calls = %q, want the snapshot forgotten", log)
	}
}

// endlessDump never ends, so only the reader stopping can finish the copy.
type endlessDump struct{}

func (endlessDump) Read(p []byte) (int, error) { return len(p), nil }
