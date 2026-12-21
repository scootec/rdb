package backup

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/scootec/rdb/internal/config"
	"github.com/scootec/rdb/internal/docker"
	"github.com/scootec/rdb/internal/docker/dockertest"
)

func mountPoint(mType, name, source, dest string) container.MountPoint {
	return container.MountPoint{
		Type:        mount.Type(mType),
		Name:        name,
		Source:      source,
		Destination: dest,
	}
}

func mounts(m ...container.MountPoint) []container.MountPoint { return m }

var (
	dataVol   = mountPoint("volume", "app_data", "/var/lib/docker/volumes/app_data/_data", "/data")
	configVol = mountPoint("volume", "app_config", "/var/lib/docker/volumes/app_config/_data", "/config")
	logsBind  = mountPoint("bind", "", "/host/logs", "/logs")
)

const (
	dataPath   = "/var/lib/docker/volumes/app_data/_data"
	configPath = "/var/lib/docker/volumes/app_config/_data"
	logsPath   = "/host/logs"
)

func TestRunBacksUpSelectedMounts(t *testing.T) {
	tests := []struct {
		name              string
		mounts            []container.MountPoint
		include, exclude  []string
		excludeBindMounts bool
		want              []string
	}{
		{name: "all mounts without filters", mounts: mounts(dataVol, configVol, logsBind), want: []string{dataPath, configPath, logsPath}},
		{name: "bind mounts excluded", mounts: mounts(dataVol, logsBind), excludeBindMounts: true, want: []string{dataPath}},
		{name: "include keeps only listed destinations", mounts: mounts(dataVol, configVol, logsBind), include: []string{"/data"}, want: []string{dataPath}},
		{name: "exclude drops listed destinations", mounts: mounts(dataVol, configVol), exclude: []string{"/config"}, want: []string{dataPath}},
		{name: "exclude wins over include", mounts: mounts(dataVol, configVol), include: []string{"/data", "/config"}, exclude: []string{"/config"}, want: []string{dataPath}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dc, rc := newHost(docker.ContainerInfo{
				ID: "app", Name: "myapp-app-1", Project: "myapp", Service: "app",
				VolumesEnabled: true, VolumesInclude: tt.include, VolumesExclude: tt.exclude, Mounts: tt.mounts,
			})
			checkError(t, New(&config.Config{ExcludeBindMounts: tt.excludeBindMounts}, dc, rc).Run(context.Background()))

			want := map[string][]string{}
			for _, path := range tt.want {
				want[path] = []string{"rdb", "volume", "project:myapp", "service:app"}
			}
			if !reflect.DeepEqual(rc.tags, want) {
				t.Errorf("backups = %v, want %v", rc.tags, want)
			}
		})
	}
}

// stoppedForBackup is a container that is stopped while its volume is backed up.
var stoppedForBackup = docker.ContainerInfo{
	ID: "app", Name: "app", VolumesEnabled: true, VolumeStopDuringBackup: true, Mounts: mounts(dataVol),
}

func TestRunRestartsContainerAfterFailedVolumeBackup(t *testing.T) {
	dc, rc := newHost(stoppedForBackup)
	rc.fail = map[string]error{dataPath: errors.New("exit status 1")}
	checkError(t, run(context.Background(), dc, rc), "failed")
	checkEvents(t, dc, "stopped app", "backup "+dataPath, "started app")
}

func TestRunFailsWhenContainerCannotBeRestarted(t *testing.T) {
	dc, rc := newHostWithState(map[string]*dockertest.Container{
		"app": {Running: true, StartErr: errors.New("port is already allocated")},
	}, stoppedForBackup)
	checkError(t, run(context.Background(), dc, rc), "1 container backup(s) failed")
	checkEvents(t, dc, "stopped app", "backup "+dataPath)
}

func TestRunTimeoutDuringStopLeavesContainerRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dc, rc := newHostWithState(map[string]*dockertest.Container{
			"app": {Running: true, StopTakes: 30 * time.Second},
		}, stoppedForBackup)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		checkError(t, run(ctx, dc, rc), "failed")
		time.Sleep(time.Hour)
		checkEvents(t, dc, "stopped app", "started app")
	})
}

func TestResolveHostPath(t *testing.T) {
	tests := []struct {
		name  string
		mount container.MountPoint
		want  string
	}{
		{
			name:  "named volume maps to /var/lib/docker/volumes",
			mount: mountPoint("volume", "app_data", "/var/lib/docker/volumes/app_data/_data", "/data"),
			want:  "/var/lib/docker/volumes/app_data/_data",
		},
		{
			name:  "volume without a name yields empty string",
			mount: mountPoint("volume", "", "/somewhere", "/data"),
			want:  "",
		},
		{
			name:  "bind mount uses its source path",
			mount: mountPoint("bind", "", "/host/logs", "/logs"),
			want:  "/host/logs",
		},
		{
			name:  "unknown mount type falls back to source",
			mount: mountPoint("tmpfs", "", "/tmpfs-src", "/tmp"),
			want:  "/tmpfs-src",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolveHostPath(tt.mount); got != tt.want {
				t.Errorf("resolveHostPath() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestContains(t *testing.T) {
	tests := []struct {
		name  string
		slice []string
		s     string
		want  bool
	}{
		{"exact match", []string{"/data", "/config"}, "/data", true},
		{"case-insensitive match", []string{"/Data"}, "/data", true},
		{"no match", []string{"/data"}, "/logs", false},
		{"empty slice", nil, "/data", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := contains(tt.slice, tt.s); got != tt.want {
				t.Errorf("contains(%v, %q) = %v, want %v", tt.slice, tt.s, got, tt.want)
			}
		})
	}
}
