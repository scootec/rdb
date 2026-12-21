package restore

import (
	"errors"
	"testing"
	"testing/synctest"

	"github.com/scootec/rdb/internal/docker"
	"github.com/scootec/rdb/internal/docker/dockertest"
	"github.com/scootec/rdb/internal/restic"
)

const dataPath = "/var/lib/docker/volumes/app_data/_data"

const restored = "restore abcd1234full to /: " + dataPath

func volumeSnap() *restic.Snapshot {
	return snap([]string{dataPath}, "rdb", "volume", "project:app", "service:web")
}

func TestRestoreVolumeOfRunningContainer(t *testing.T) {
	tests := []struct {
		name string
		opts Options
		want []string // events
		err  []string
	}{
		{"refused without flags", Options{}, nil, []string{"app-web-1", "--stop", "--force"}},
		{"--force", Options{Force: true}, []string{restored}, nil},
		{"--stop", Options{Stop: true}, []string{"stopped web", restored, "started web"}, nil},
		{"--stop wins over --force", Options{Stop: true, Force: true}, []string{"stopped web", restored, "started web"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dc, rc := newHost(map[string]*dockertest.Container{"web": {Running: true}}, volumeSnap())
			dc.target = &docker.ContainerInfo{ID: "web", Name: "app-web-1"}
			checkError(t, restoreWith(dc, rc, tt.opts), tt.err...)
			checkEvents(t, dc, tt.want...)
		})
	}
}

func TestRestoreVolumeWithoutRunningContainer(t *testing.T) {
	dc, rc := newHost(nil, volumeSnap())
	checkError(t, restoreWith(dc, rc, Options{}))
	checkEvents(t, dc, restored)
}

func TestRestoreVolumeWithUnknownContainerState(t *testing.T) {
	dc, rc := newHost(nil, volumeSnap())
	dc.findErr = errors.New("multiple containers match")
	checkError(t, restoreWith(dc, rc, Options{}), "multiple containers match", "--force")
	checkEvents(t, dc)

	checkError(t, restoreWith(dc, rc, Options{Force: true}))
	checkEvents(t, dc, restored)
}

func TestRestoreVolumeReportsFailures(t *testing.T) {
	restoreErr, startErr := errors.New("exit status 1"), errors.New("port is already allocated")
	dc, rc := newHost(map[string]*dockertest.Container{"web": {Running: true, StartErr: startErr}}, volumeSnap())
	dc.target = &docker.ContainerInfo{ID: "web", Name: "app-web-1"}
	rc.err = restoreErr

	err := restoreWith(dc, rc, Options{Stop: true})
	if !errors.Is(err, restoreErr) || !errors.Is(err, startErr) {
		t.Errorf("Restore() error = %v, want both the restore and the restart failure", err)
	}
	checkEvents(t, dc, "stopped web", restored)
}

func TestRestoreVolumeRefusedWhenStopFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dc, rc := newHost(map[string]*dockertest.Container{"web": {Running: true, StopErr: errors.New("permission denied")}}, volumeSnap())
		dc.target = &docker.ContainerInfo{ID: "web", Name: "app-web-1"}
		checkError(t, restoreWith(dc, rc, Options{Stop: true}), "stopping container app-web-1", "permission denied")
		checkEvents(t, dc)
	})
}
