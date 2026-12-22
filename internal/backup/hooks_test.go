package backup

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/scootec/rdb/internal/docker"
)

func containerWithScripts(pre, post string) docker.ContainerInfo {
	return docker.ContainerInfo{
		ID:   "app",
		Name: "app",
		BackupConfig: docker.BackupConfig{
			MySQLEnabled:      true,
			PreBackupCmd:      pre,
			PreBackupTimeout:  time.Minute,
			PostBackupCmd:     post,
			PostBackupTimeout: time.Minute,
		},
	}
}

func TestRunScripts(t *testing.T) {
	tests := []struct {
		name       string
		pre, post  string
		failScript string
		failBackup bool
		want       []string
		wantErr    bool
	}{
		{name: "no scripts", want: []string{"backup mysql"}},
		{
			name: "pre and post wrap the backups", pre: "make-export", post: "rm-export",
			want: []string{"script make-export", "backup mysql", "script rm-export"},
		},
		{
			name: "pre failure skips backups but still runs post", pre: "make-export", post: "rm-export",
			failScript: "make-export",
			want:       []string{"script make-export", "script rm-export"},
			wantErr:    true,
		},
		{
			name: "backup failure still runs post", pre: "make-export", post: "rm-export",
			failBackup: true,
			want:       []string{"script make-export", "backup mysql", "script rm-export"},
			wantErr:    true,
		},
		{
			name: "post failure fails the run even when backups succeed", post: "rm-export",
			failScript: "rm-export",
			want:       []string{"backup mysql", "script rm-export"},
			wantErr:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dc, rc := newHost(containerWithScripts(tt.pre, tt.post))
			dc.failScript = tt.failScript
			if tt.failBackup {
				rc.fail = map[string]error{"mysql": errors.New("exit status 1")}
			}
			if err := run(context.Background(), dc, rc); (err != nil) != tt.wantErr {
				t.Errorf("Run() error = %v, wantErr %v", err, tt.wantErr)
			}
			checkEvents(t, dc, tt.want...)
		})
	}
}

// A container with nothing but scripts is a way to run them on the backup
// schedule.
func TestRunScriptsWithoutBackups(t *testing.T) {
	ctr := containerWithScripts("make-export", "rm-export")
	ctr.MySQLEnabled = false
	dc, rc := newHost(ctr)
	checkError(t, run(context.Background(), dc, rc))
	checkEvents(t, dc, "script make-export", "script rm-export")
}

func TestRunScriptsViaShellWithTimeout(t *testing.T) {
	ctr := containerWithScripts("make-export", "rm-export")
	ctr.PostBackupTimeout = 0
	dc, rc := newHost(ctr)
	checkError(t, run(context.Background(), dc, rc))

	if want := []string{"sh", "-c", "make-export"}; !reflect.DeepEqual(dc.scripts[0].cmd, want) {
		t.Errorf("command = %q, want %q", dc.scripts[0].cmd, want)
	}
	for i, want := range []time.Duration{time.Minute, docker.DefaultHookTimeout} {
		if got := dc.scripts[i].timeout; got > want || got < want-10*time.Second {
			t.Errorf("script %d has %v to run, want about %v", i, got, want)
		}
	}
}

func TestRunPostScriptAfterCancellation(t *testing.T) {
	dc, rc := newHost(containerWithScripts("", "rm-export"))
	ctx, cancel := context.WithCancel(context.Background())
	rc.during = map[string]func(){"mysql": cancel}
	rc.fail = map[string]error{"mysql": context.Canceled}

	if err := run(ctx, dc, rc); err == nil {
		t.Error("Run() = nil, want the cancelled backup's error")
	}
	if len(dc.scripts) != 1 || dc.scripts[0].ctxErr != nil {
		t.Errorf("scripts = %+v, want the post-backup script run on a live context", dc.scripts)
	}
}
