package restore

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/scootec/rdb/internal/docker"
	"github.com/scootec/rdb/internal/docker/dockertest"
	"github.com/scootec/rdb/internal/restic"
)

const (
	volumesDir = "/var/lib/docker/volumes"
	dataPath   = volumesDir + "/app_data/_data"
	restored   = "restore abcd1234full to /: " + dataPath
)

func volumeSnap(paths ...string) *restic.Snapshot {
	return snap(paths, "rdb", "volume", "project:app", "service:web")
}

func bind(source string) container.MountPoint {
	return container.MountPoint{Type: mount.TypeBind, Source: source, Destination: "/x", RW: true}
}

func namedVolume(name string) container.MountPoint {
	return container.MountPoint{Type: mount.TypeVolume, Name: name, Source: volumesDir + "/" + name + "/_data", Destination: "/x", RW: true}
}

func readOnly(m container.MountPoint) container.MountPoint {
	m.RW = false
	return m
}

func active(name string, m ...container.MountPoint) docker.ActiveContainer {
	return docker.ActiveContainer{ID: name, Name: "app-" + name + "-1", Mounts: m}
}

// sharedVolume is a host on which web and worker use the same volume, along
// with an unrelated container and rdb itself.
func sharedVolume(web, worker *dockertest.Container) (*fakeDocker, *fakeRestic) {
	dc, rc := newHost(map[string]*dockertest.Container{
		"web": web, "worker": worker, "db": {Running: true}, "rdb": {Running: true},
	}, volumeSnap(dataPath))
	self := active("rdb", bind(volumesDir), namedVolume("app_data"))
	self.Self = true
	dc.active = []docker.ActiveContainer{
		self,
		active("web", namedVolume("app_data")),
		active("worker", namedVolume("other"), namedVolume("app_data")),
		active("db", namedVolume("db_data")),
	}
	return dc, rc
}

func running() *dockertest.Container { return &dockertest.Container{Running: true} }

func TestRestoreVolumeInUse(t *testing.T) {
	stopped := []string{"stopped web", "stopped worker", restored, "started worker", "started web"}
	tests := []struct {
		name string
		opts Options
		want []string // events
		err  []string
	}{
		{"refused without flags", Options{}, nil, []string{"app-web-1, app-worker-1", "--stop", "--force"}},
		{"--force", Options{Force: true}, []string{restored}, nil},
		{"--stop", Options{Stop: true}, stopped, nil},
		{"--stop wins over --force", Options{Stop: true, Force: true}, stopped, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dc, rc := sharedVolume(running(), running())
			checkError(t, restoreWith(dc, rc, tt.opts), tt.err...)
			checkEvents(t, dc, tt.want...)
		})
	}
}

func TestRestoreVolumeNotInUse(t *testing.T) {
	dc, rc := newHost(nil, volumeSnap(dataPath))
	dc.active = []docker.ActiveContainer{active("db", namedVolume("db_data"))}
	checkError(t, restoreWith(dc, rc, Options{}))
	checkEvents(t, dc, restored)
}

func TestRestoreVolumeWithUnknownContainerState(t *testing.T) {
	dc, rc := newHost(nil, volumeSnap(dataPath))
	dc.activeErr = errors.New("cannot connect to the Docker daemon")
	checkError(t, restoreWith(dc, rc, Options{}), "cannot connect", "--force")
	checkError(t, restoreWith(dc, rc, Options{Stop: true}), "cannot connect", "--force")
	checkEvents(t, dc)

	checkError(t, restoreWith(dc, rc, Options{Force: true}))
	checkEvents(t, dc, restored)
}

func TestRestoreVolumeReportsFailures(t *testing.T) {
	restoreErr, startErr := errors.New("exit status 1"), errors.New("port is already allocated")
	dc, rc := sharedVolume(&dockertest.Container{Running: true, StartErr: startErr}, running())
	rc.err = restoreErr

	err := restoreWith(dc, rc, Options{Stop: true})
	checkError(t, err, "restic restore", "app-web-1 was stopped and could not be started again")
	if !errors.Is(err, restoreErr) || !errors.Is(err, startErr) {
		t.Errorf("Restore() error = %v, want both the restore and the restart failure", err)
	}
	checkEvents(t, dc, "stopped web", "stopped worker", restored, "started worker")
}

// If one container cannot be stopped nothing is restored, and those stopped
// before it come back.
func TestRestoreVolumeWhenStopFails(t *testing.T) {
	t.Run("refused by Docker", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dc, rc := sharedVolume(running(), &dockertest.Container{Running: true, StopErr: errors.New("permission denied")})
			checkError(t, restoreWith(dc, rc, Options{Stop: true, Force: true}), "stopping container app-worker-1", "permission denied")
			checkEvents(t, dc, "stopped web", "started web")
		})
	})
	t.Run("interrupted", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dc, rc := sharedVolume(running(), &dockertest.Container{Running: true, StopTakes: 30 * time.Second})
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := New(dc, rc).Restore(ctx, Options{SnapshotID: "abcd1234", Stop: true})
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Restore() error = %v, want context.DeadlineExceeded", err)
			}
			checkEvents(t, dc, "stopped web", "stopped worker", "started worker", "started web")
		})
	})
}

func TestRestoreFindsUsersOfPaths(t *testing.T) {
	movedVolume := namedVolume("app_data")
	movedVolume.Source = "/data/docker/volumes/app_data/_data"
	tmpfs := container.MountPoint{Type: mount.TypeTmpfs, Destination: "/tmp", RW: true}

	tests := []struct {
		name  string
		path  string
		mount container.MountPoint
		want  bool
	}{
		{"same volume", dataPath, namedVolume("app_data"), true},
		{"same volume, other Docker data directory", dataPath, movedVolume, true},
		{"same volume, read-only", dataPath, readOnly(namedVolume("app_data")), false},
		{"other volume", dataPath, namedVolume("app_database"), false},
		{"volume directory bind mounted", dataPath, bind(dataPath), true},
		{"directory in the volume bind mounted", dataPath, bind(dataPath + "/uploads"), true},
		{"parent within the volumes directory", dataPath, bind(volumesDir + "/app_data"), true},
		{"all volumes", dataPath, bind(volumesDir), false},
		{"all volumes, trailing slash", dataPath, bind(volumesDir + "/"), false},
		{"Docker data directory", dataPath, bind("/var/lib/docker"), false},
		{"host root", dataPath, bind("/"), false},
		{"tmpfs", dataPath, tmpfs, false},

		{"same bind mount", "/srv/data", bind("/srv/data"), true},
		{"same bind mount, trailing slash", "/srv/data", bind("/srv/data/"), true},
		{"same bind mount, read-only", "/srv/data", readOnly(bind("/srv/data")), false},
		{"parent directory", "/srv/data", bind("/srv"), true},
		{"subdirectory", "/srv/data", bind("/srv/data/uploads"), true},
		{"name with the same prefix", "/srv/data", bind("/srv/database"), false},
		{"prefix of the name", "/srv/database", bind("/srv/data"), false},
		{"host root for a bind mount", "/srv/data", bind("/"), false},
		{"restoring all volumes over a volume", volumesDir, namedVolume("app_data"), true},
		{"restoring all volumes over the same mount", volumesDir, bind(volumesDir), true},
		{"restoring the host root", "/", bind("/srv/data"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dc, rc := newHost(nil, volumeSnap("/elsewhere", tt.path))
			dc.active = []docker.ActiveContainer{active("web", tt.mount)}
			err := restoreWith(dc, rc, Options{})
			if refused := err != nil; refused != tt.want {
				t.Errorf("Restore() error = %v, want refused: %t", err, tt.want)
			}
			if restored := !reflect.DeepEqual(dc.Events(), []string(nil)); restored == tt.want {
				t.Errorf("events = %q, want restored: %t", dc.Events(), !tt.want)
			}
		})
	}
}
