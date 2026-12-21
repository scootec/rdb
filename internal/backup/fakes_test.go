package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/scootec/rdb/internal/config"
	"github.com/scootec/rdb/internal/docker"
	"github.com/scootec/rdb/internal/docker/dockertest"
)

// scriptCall is what a pre/post-backup script was run with.
type scriptCall struct {
	cmd     []string
	ctxErr  error
	timeout time.Duration // zero without a deadline
}

// fakeDocker is a Docker host with the given labelled containers. It shares
// its event log with fakeRestic, so tests can check the order of everything
// that happens in a run.
type fakeDocker struct {
	*dockertest.Engine
	containers  []docker.ContainerInfo
	idle        []docker.IdleContainer
	discoverErr error

	failScript string
	scripts    []scriptCall

	dump    io.Reader // what a database dump emits; nil for a good dump
	execErr error     // a dump that cannot be started
}

func (f *fakeDocker) DiscoverContainers(context.Context) ([]docker.ContainerInfo, error) {
	return f.containers, f.discoverErr
}

func (f *fakeDocker) DiscoverIdleContainers(context.Context) ([]docker.IdleContainer, error) {
	return f.idle, f.discoverErr
}

func (f *fakeDocker) ExecCommand(ctx context.Context, id string, cmd []string) error {
	call := scriptCall{cmd: cmd, ctxErr: ctx.Err()}
	if deadline, ok := ctx.Deadline(); ok {
		call.timeout = time.Until(deadline)
	}
	f.scripts = append(f.scripts, call)
	script := cmd[len(cmd)-1]
	f.Record("script %s", script)
	if !f.Running(id) {
		return errors.New("container is not running")
	}
	if script == f.failScript {
		return errors.New("boom")
	}
	return nil
}

func (f *fakeDocker) ExecDump(context.Context, string, []string, []string) (io.ReadCloser, error) {
	if f.execErr != nil {
		return nil, f.execErr
	}
	dump := f.dump
	if dump == nil {
		dump = strings.NewReader("CREATE TABLE t;")
	}
	return io.NopCloser(dump), nil
}

// fakeRestic is an in-memory repository that records what is done to it.
type fakeRestic struct {
	record func(format string, args ...any)

	snapshotID string // reported for each database dump
	forgetErr  error
	tagErr     error
	// fail makes a backup fail, by host path or database kind; during runs
	// in the middle of it.
	fail   map[string]error
	during map[string]func()

	tags          map[string][]string // of each backup, by path
	bytesStreamed int64
	forgotten     []string
	tagged        []string
	addedTags     []string
}

func (f *fakeRestic) backup(key, path string, tags []string) error {
	f.record("backup %s", key)
	if f.tags == nil {
		f.tags = map[string][]string{}
	}
	f.tags[path] = tags
	if during := f.during[key]; during != nil {
		during()
	}
	return f.fail[key]
}

func (f *fakeRestic) BackupDir(_ context.Context, path string, tags []string) error {
	return f.backup(path, path, tags)
}

func (f *fakeRestic) BackupFromStdin(_ context.Context, filename string, reader io.Reader, tags []string) (string, error) {
	n, copyErr := io.Copy(io.Discard, reader)
	f.bytesStreamed += n
	// Like os/exec: restic's own failure hides the error from its stdin.
	if err := f.backup(tags[1], filename, tags); err != nil {
		return f.snapshotID, err
	}
	if copyErr != nil {
		return f.snapshotID, fmt.Errorf("restic [backup]: %w", copyErr)
	}
	return f.snapshotID, nil
}

func (f *fakeRestic) ForgetSnapshot(ctx context.Context, snapshotID string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.forgotten = append(f.forgotten, snapshotID)
	return f.forgetErr
}

func (f *fakeRestic) TagSnapshot(_ context.Context, snapshotID string, tags []string) error {
	f.tagged = append(f.tagged, snapshotID)
	f.addedTags = append(f.addedTags, tags...)
	return f.tagErr
}

// newHost returns a Docker host on which the given containers run, and a
// repository to back them up to.
func newHost(containers ...docker.ContainerInfo) (*fakeDocker, *fakeRestic) {
	state := map[string]*dockertest.Container{}
	for _, ctr := range containers {
		state[ctr.ID] = &dockertest.Container{Running: true}
	}
	return newHostWithState(state, containers...)
}

func newHostWithState(state map[string]*dockertest.Container, containers ...docker.ContainerInfo) (*fakeDocker, *fakeRestic) {
	dc := &fakeDocker{Engine: dockertest.New(state), containers: containers}
	return dc, &fakeRestic{record: dc.Record, snapshotID: "abc123"}
}

func run(ctx context.Context, dc Docker, rc Restic) error {
	return New(&config.Config{}, dc, rc).Run(ctx)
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

// dumpOf is a dump that emits data and then ends with err, or cleanly if err
// is nil.
func dumpOf(data string, err error) io.Reader {
	if err == nil {
		return strings.NewReader(data)
	}
	return io.MultiReader(strings.NewReader(data), iotest.ErrReader(err))
}
