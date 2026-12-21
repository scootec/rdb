package restic

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/scootec/rdb/internal/snapshot"
)

// scriptedBackup installs a restic whose backup command runs the given shell
// code and whose tag command exits with tagExit. It returns the invocations.
func scriptedBackup(t *testing.T, backup string, tagExit string) (invocations func() []string) {
	t.Helper()
	dir := t.TempDir()
	argLog, script := filepath.Join(dir, "args"), filepath.Join(dir, "restic")
	body := "#!/bin/sh\necho \"$*\" >> '" + argLog + "'\n[ \"$1\" = tag ] && exit " + tagExit + "\n" + backup + "\n"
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

// Output of restic 0.20.0, shortened.
const (
	summaryOutput = `echo '{"message_type":"summary","files_new":1,"total_bytes_processed":2,"snapshot_id":"bacb7b1665d9b56c"}'
`
	unreadableOutput = `cat >&2 <<'EOF'
{"message_type":"error","error":{"message":"open /d/dir: permission denied"},"during":"scan","item":"/d/dir"}
{"message_type":"error","error":{"message":"open /d/dir: permission denied"},"during":"archival","item":"/d/dir"}
{"message_type":"error","error":{"message":"open /d/a: permission denied"},"during":"archival","item":"/d/a"}
{"message_type":"error","error":{"message":"open /d/b: permission denied"},"during":"archival","item":"/d/b"}
{"message_type":"error","error":{"message":"open /d/c: permission denied"},"during":"archival","item":"/d/c"}
{"message_type":"exit_error","code":3,"message":"Warning: at least one source file could not be read"}
EOF
`
)

func TestBackupDir(t *testing.T) {
	const (
		backupCall = "backup /d --host rdb --tag rdb --tag volume --json --quiet --retry-lock 2m0s"
		tagCall    = "tag --add " + snapshot.IncompleteTag + " bacb7b1665d9b56c --retry-lock 2m0s"
	)
	tests := []struct {
		name    string
		backup  string
		tagExit string
		tagged  bool
		want    []string // in the error; none for success
	}{
		{name: "complete", backup: summaryOutput, tagExit: "0"},
		{
			name: "unreadable files", backup: summaryOutput + unreadableOutput + "exit 3", tagExit: "0", tagged: true,
			want: []string{"exit status 3", "4 file(s)", "/d/dir (open /d/dir: permission denied)", "/d/a", "and 1 more", `tagged "incomplete"`},
		},
		{
			name: "tagging fails", backup: summaryOutput + "exit 3", tagExit: "11", tagged: true,
			want: []string{"exit status 3", "bacb7b16 is incomplete but could not be tagged", "looks like a complete backup", "exit status 11"},
		},
		{
			name: "snapshot not identified", backup: unreadableOutput + "exit 3", tagExit: "0",
			want: []string{"could not be identified", "looks like a complete backup"},
		},
		{
			name: "no snapshot", tagExit: "0",
			backup: `printf '%s' '{"message_type":"exit_error","code":1,"message":"Fatal: no such repository\nstack trace"}' >&2; exit 1`,
			want:   []string{"exit status 1", "Fatal: no such repository"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			invocations := scriptedBackup(t, tt.backup, tt.tagExit)
			err := New("rdb").BackupDir(context.Background(), "/d", []string{"rdb", "volume"})
			if (err != nil) != (len(tt.want) > 0) {
				t.Fatalf("BackupDir() error = %v, want %q", err, tt.want)
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
			if err != nil && strings.Contains(err.Error(), "stack trace") {
				t.Errorf("error %q contains a stack trace", err)
			}
			want := []string{backupCall}
			if tt.tagged {
				want = append(want, tagCall)
			}
			if got := invocations(); !reflect.DeepEqual(got, want) {
				t.Errorf("restic invocations = %q, want %q", got, want)
			}
		})
	}
}

// The run may time out just as an incomplete snapshot is committed.
func TestBackupDirTagsAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := filepath.Join(t.TempDir(), "ready")
	invocations := scriptedBackup(t, "trap 'exit 3' INT\n"+summaryOutput+"touch '"+ready+"'\nwhile :; do sleep 0.05; done", "0")
	go func() {
		for {
			if _, err := os.Stat(ready); err == nil {
				cancel()
				return
			}
			if ctx.Err() != nil {
				return
			}
		}
	}()

	if err := New("").BackupDir(ctx, "/d", nil); err == nil {
		t.Fatal("BackupDir() = nil, want an error")
	}
	if got := invocations(); len(got) != 2 || !strings.HasPrefix(got[1], "tag --add incomplete") {
		t.Errorf("restic invocations = %q, want the snapshot tagged", got)
	}
}
