package backup

import (
	"context"
	"errors"
	"reflect"
	"strings"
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
	tmpfs := mountPoint("tmpfs", "", "", "/cache")
	tests := []struct {
		name              string
		mounts            []container.MountPoint
		include, exclude  []string
		excludeBindMounts bool
		want              []string // paths backed up
		err               []string
	}{
		{name: "all mounts without filters", mounts: mounts(dataVol, configVol, logsBind), want: []string{dataPath, configPath, logsPath}},
		{name: "bind mounts excluded", mounts: mounts(dataVol, logsBind), excludeBindMounts: true, want: []string{dataPath}},
		{name: "include keeps only listed destinations", mounts: mounts(dataVol, configVol, logsBind), include: []string{"/data"}, want: []string{dataPath}},
		{name: "exclude drops listed destinations", mounts: mounts(dataVol, configVol), exclude: []string{"/config"}, want: []string{dataPath}},
		{name: "exclude wins over include", mounts: mounts(dataVol, configVol), include: []string{"/data", "/config"}, exclude: []string{"/config"}, want: []string{dataPath}},
		{name: "trailing slash is ignored", mounts: mounts(dataVol, configVol, logsBind), include: []string{"/data/", "/config"}, exclude: []string{"/config/"}, want: []string{dataPath}},
		{name: "tmpfs is skipped", mounts: mounts(dataVol, tmpfs), want: []string{dataPath}},
		{name: "exclude entry without a mount is only a warning", mounts: mounts(dataVol), exclude: []string{"/gone"}, want: []string{dataPath}},
		{name: "include entry for an excluded bind mount", mounts: mounts(dataVol, logsBind), include: []string{"/data", "/logs"}, excludeBindMounts: true, want: []string{dataPath}},

		{name: "include entry without a mount", mounts: mounts(dataVol), include: []string{"/data", "/typo"}, want: []string{dataPath}, err: []string{"rdb.volumes.include lists /typo"}},
		{name: "case matters", mounts: mounts(dataVol), include: []string{"/DATA"}, err: []string{"lists /DATA", "no mount is left"}},
		{name: "case matters for exclude", mounts: mounts(dataVol), exclude: []string{"/DATA"}, want: []string{dataPath}},
		{name: "no mounts at all", err: []string{"has no volumes"}},
		{name: "only excluded mounts", mounts: mounts(dataVol, tmpfs, logsBind), exclude: []string{"/data"}, excludeBindMounts: true,
			err: []string{"no mount is left to back up", "/data (in rdb.volumes.exclude)", "/cache (tmpfs", "RDB_EXCLUDE_BIND_MOUNTS"}},
		{name: "unknown host path", mounts: mounts(mountPoint("volume", "", "", "/odd"), dataVol), want: []string{dataPath}, err: []string{"host path", "/odd"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dc, rc := newHost(docker.ContainerInfo{
				ID: "app", Name: "myapp-app-1", Project: "myapp", Service: "app", Mounts: tt.mounts,
				BackupConfig: docker.BackupConfig{VolumesEnabled: true, VolumesInclude: tt.include, VolumesExclude: tt.exclude},
			})
			err := New(&config.Config{ExcludeBindMounts: tt.excludeBindMounts}, dc, rc).Run(context.Background())
			checkError(t, err, tt.err...)
			if err != nil && !strings.Contains(err.Error(), "myapp-app-1") {
				t.Errorf("error %q does not name the container", err)
			}

			var want map[string][]string
			for _, path := range tt.want {
				if want == nil {
					want = map[string][]string{}
				}
				want[path] = []string{"rdb", "volume", "project:myapp", "service:app"}
			}
			if !reflect.DeepEqual(rc.tags, want) {
				t.Errorf("backups = %v, want %v", rc.tags, want)
			}
		})
	}
}

// Stopping its own container would end the run.
func TestRunNeverStopsItself(t *testing.T) {
	self, maybe := stoppedForBackup, stoppedForBackup
	self.Self = true
	maybe.MaybeSelf = true
	for want, ctr := range map[string]docker.ContainerInfo{
		"cannot stop its own container":    self,
		"may be the container rdb runs in": maybe,
	} {
		dc, rc := newHost(ctr)
		checkError(t, run(context.Background(), dc, rc), want)
		checkEvents(t, dc, "backup "+dataPath)
	}
}

// A container is not taken down when there is nothing to back up.
func TestRunDoesNotStopContainerWithoutEligibleMounts(t *testing.T) {
	ctr := stoppedForBackup
	ctr.Mounts = nil
	dc, rc := newHost(ctr)
	checkError(t, run(context.Background(), dc, rc), "no volumes")
	checkEvents(t, dc)
}

// stoppedForBackup is a container that is stopped while its volume is backed up.
var stoppedForBackup = docker.ContainerInfo{
	ID: "app", Name: "app", Mounts: mounts(dataVol),
	BackupConfig: docker.BackupConfig{VolumesEnabled: true, VolumeStopDuringBackup: true},
}

func TestRunRestartsContainerAfterFailedVolumeBackup(t *testing.T) {
	dc, rc := newHost(stoppedForBackup)
	rc.fail = map[string]error{dataPath: errors.New("exit status 1")}
	checkError(t, run(context.Background(), dc, rc), "exit status 1")
	checkEvents(t, dc, "stopped app", "backup "+dataPath, "started app")
}

func TestRunFailsWhenContainerCannotBeRestarted(t *testing.T) {
	dc, rc := newHostWithState(map[string]*dockertest.Container{
		"app": {Running: true, StartErr: errors.New("port is already allocated")},
	}, stoppedForBackup)
	checkError(t, run(context.Background(), dc, rc), "1 container backup(s) failed", "container app was stopped and could not be started again", "port is already allocated")
	checkEvents(t, dc, "stopped app", "backup "+dataPath)
}

func TestRunTimeoutDuringStopLeavesContainerRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dc, rc := newHostWithState(map[string]*dockertest.Container{
			"app": {Running: true, StopTakes: 30 * time.Second},
		}, stoppedForBackup)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		checkError(t, run(ctx, dc, rc), "stopping container app", "deadline exceeded")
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
