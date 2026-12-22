package restore

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/scootec/rdb/internal/docker"
	"github.com/scootec/rdb/internal/docker/dockertest"
	"github.com/scootec/rdb/internal/restic"
	"github.com/scootec/rdb/internal/snapshot"
)

// fakeDocker is a Docker host. It shares its event log with fakeRestic, so
// tests can check the order of everything that happens in a restore.
type fakeDocker struct {
	*dockertest.Engine
	active    []docker.ActiveContainer
	activeErr error
	devices   map[string]string // of volumes, by name
	deviceErr error
	target    *docker.ContainerInfo // what FindContainer finds

	importErr error
	imported  string
}

func (f *fakeDocker) ActiveContainers(context.Context) ([]docker.ActiveContainer, error) {
	return f.active, f.activeErr
}

func (f *fakeDocker) VolumeDevice(_ context.Context, name string) (string, error) {
	return f.devices[name], f.deviceErr
}

func (f *fakeDocker) FindContainer(context.Context, snapshot.Identity) (*docker.ContainerInfo, error) {
	if f.target == nil {
		return nil, docker.ErrContainerNotFound
	}
	return f.target, nil
}

func (f *fakeDocker) ExecImport(_ context.Context, id string, _, _ []string, stdin io.Reader) error {
	f.Record("import into %s", id)
	data, err := io.ReadAll(stdin)
	f.imported = string(data)
	return errors.Join(err, f.importErr)
}

// fakeRestic is a repository holding a single snapshot.
type fakeRestic struct {
	record   func(format string, args ...any)
	snapshot *restic.Snapshot
	err      error // of every operation but listing
	listErr  error
	dump     string
}

func (f *fakeRestic) SnapshotsByID(context.Context, string) ([]restic.Snapshot, error) {
	if f.snapshot == nil {
		return nil, f.listErr
	}
	return []restic.Snapshot{*f.snapshot}, f.listErr
}

func (f *fakeRestic) Restore(_ context.Context, id, target string, includes []string, exact bool) error {
	verb := "restore"
	if !exact {
		verb = "merge"
	}
	f.record("%s %s to %s: %s", verb, id, target, strings.Join(includes, " "))
	return f.err
}

func (f *fakeRestic) Dump(_ context.Context, id, path string) (io.ReadCloser, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.record("dump %s from %s", path, id)
	return io.NopCloser(strings.NewReader(f.dump)), nil
}

func snap(paths []string, tags ...string) *restic.Snapshot {
	return &restic.Snapshot{ShortID: "abcd1234", ID: "abcd1234full", Tags: tags, Paths: paths}
}

func newHost(state map[string]*dockertest.Container, s *restic.Snapshot) (*fakeDocker, *fakeRestic) {
	dc := &fakeDocker{Engine: dockertest.New(state)}
	return dc, &fakeRestic{record: dc.Record, snapshot: s}
}

func restoreWith(dc *fakeDocker, rc *fakeRestic, opts Options) error {
	opts.SnapshotID = "abcd1234"
	return New(dc, rc).Restore(context.Background(), opts)
}

func checkEvents(t *testing.T, dc *fakeDocker, want ...string) {
	t.Helper()
	if got := dc.Events(); !reflect.DeepEqual(got, want) {
		t.Errorf("events = %q, want %q", got, want)
	}
}

// checkError checks that err is nil if there are no wants, and otherwise
// contains all of them.
func checkError(t *testing.T, err error, wants ...string) {
	t.Helper()
	if (err != nil) != (len(wants) > 0) {
		t.Fatalf("error = %v, want %q", err, wants)
	}
	for _, want := range wants {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

func TestRestoreRefusesSnapshot(t *testing.T) {
	dump, volume := []string{"/databases/app/db/postgres/all_databases.sql"}, []string{"/srv/data"}
	tests := []struct {
		name string
		snap *restic.Snapshot
		opts Options
		want string
	}{
		{"unknown snapshot", nil, Options{}, "not found"},
		{"partial dump", snap(dump, "rdb", "postgres", "service:db", "partial"), Options{}, "truncated dump"},
		{"--output with a volume", snap(volume, "rdb", "volume", "service:db"), Options{OutputPath: "/tmp/out"}, "--output is only supported"},
		{"foreign snapshot", snap(volume, "something"), Options{}, "no recognized rdb type"},
		{"volume without paths", snap(nil, "rdb", "volume", "service:db"), Options{}, "no recorded paths"},
		{"database without paths", snap(nil, "rdb", "postgres", "service:db"), Options{}, "no recorded paths"},
		{"database without service", snap(dump, "rdb", "postgres"), Options{}, "no service tag"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dc, rc := newHost(nil, tt.snap)
			checkError(t, restoreWith(dc, rc, tt.opts), tt.want)
			for _, event := range dc.Events() {
				if !strings.HasPrefix(event, "dump ") {
					t.Errorf("refused restore did: %s", event)
				}
			}
		})
	}
}

func TestRestoreReportsFailedLookup(t *testing.T) {
	dc, rc := newHost(nil, nil)
	rc.listErr = errors.New("repository is locked")
	checkError(t, restoreWith(dc, rc, Options{}), "looking up snapshot abcd1234", "repository is locked")
}
