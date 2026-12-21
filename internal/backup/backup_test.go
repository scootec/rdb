package backup

import (
	"context"
	"errors"
	"testing"

	"github.com/scootec/rdb/internal/config"
	"github.com/scootec/rdb/internal/docker"
)

func TestRunReportsMissingTargets(t *testing.T) {
	good := docker.ContainerInfo{ID: "app", Name: "app", PostgresEnabled: true}
	tests := []struct {
		name       string
		containers []docker.ContainerInfo
		idle       []docker.IdleContainer
		want       []string
	}{
		{"all targets running", []docker.ContainerInfo{good}, nil, nil},
		{"nothing discovered", nil, nil, []string{"no containers with rdb labels found"}},
		{"stopped target alongside running ones", []docker.ContainerInfo{good},
			[]docker.IdleContainer{{Name: "myapp-db-1", State: "exited"}},
			[]string{"1 container backup(s) failed"}},
		{"only stopped targets", nil,
			[]docker.IdleContainer{{Name: "a", State: "exited"}, {Name: "b", State: "restarting"}},
			[]string{"a has rdb labels but is exited", "b has rdb labels but is restarting"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dc, rc := newHost(tt.containers...)
			dc.idle = tt.idle
			checkError(t, run(context.Background(), dc, rc), tt.want...)
			if len(rc.tags) != len(tt.containers) {
				t.Errorf("%d backups made, want one for each of the %d running containers", len(rc.tags), len(tt.containers))
			}
		})
	}
}

func TestRunAndStatusReportDiscoveryFailure(t *testing.T) {
	dc, rc := newHost()
	dc.discoverErr = errors.New("cannot connect to the Docker daemon")

	checkError(t, run(context.Background(), dc, rc), "discovering containers", "cannot connect")
	checkError(t, New(&config.Config{}, dc, rc).Status(context.Background()), "discovering containers", "cannot connect")
}

func TestRunContinuesWithNextContainerAfterFailure(t *testing.T) {
	dc, rc := newHost(
		docker.ContainerInfo{ID: "a", Name: "a", PostgresEnabled: true},
		docker.ContainerInfo{ID: "b", Name: "b", MySQLEnabled: true},
	)
	rc.fail = map[string]error{"postgres": errors.New("exit status 1")}

	checkError(t, run(context.Background(), dc, rc), "1 container backup(s) failed")
	checkEvents(t, dc, "backup postgres", "backup mysql")
}

func TestRunStopsWhenCancelled(t *testing.T) {
	dc, rc := newHost(
		docker.ContainerInfo{ID: "a", Name: "a", PostgresEnabled: true},
		docker.ContainerInfo{ID: "b", Name: "b", MySQLEnabled: true},
	)
	ctx, cancel := context.WithCancel(context.Background())
	rc.during = map[string]func(){"postgres": cancel}

	err := run(ctx, dc, rc)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Run() error = %v, want context.Canceled", err)
	}
	checkEvents(t, dc, "backup postgres")
}

func TestRunDumpsBeforeVolumes(t *testing.T) {
	// A container may be stopped for its volume backup; its databases must
	// be dumped while it is still up, not right after it restarts.
	dc, rc := newHost(docker.ContainerInfo{
		ID: "app", Name: "app",
		VolumesEnabled: true, VolumeStopDuringBackup: true, Mounts: mounts(dataVol),
		PostgresEnabled: true, MySQLEnabled: true, MariaDBEnabled: true,
		PreBackupCmd: "make-export", PostBackupCmd: "rm-export",
	})
	checkError(t, run(context.Background(), dc, rc))
	checkEvents(t, dc,
		"script make-export",
		"backup postgres", "backup mysql", "backup mariadb",
		"stopped app", "backup "+dataPath, "started app",
		"script rm-export")
}

func TestRunSkipsDisabledBackups(t *testing.T) {
	dc, rc := newHost(docker.ContainerInfo{ID: "app", Name: "app", MySQLEnabled: true, Mounts: mounts(dataVol)})
	checkError(t, run(context.Background(), dc, rc))
	checkEvents(t, dc, "backup mysql")
}

func TestRunSkipsVolumesAfterFailedDump(t *testing.T) {
	dc, rc := newHost(docker.ContainerInfo{ID: "app", Name: "app", PostgresEnabled: true, VolumesEnabled: true, Mounts: mounts(dataVol)})
	rc.fail = map[string]error{"postgres": errors.New("exit status 1")}
	checkError(t, run(context.Background(), dc, rc), "failed")
	checkEvents(t, dc, "backup postgres")
}
