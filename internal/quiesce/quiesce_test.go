package quiesce

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/scootec/rdb/internal/docker"
	"github.com/scootec/rdb/internal/docker/dockertest"
)

func containers(ids ...string) []Container {
	var out []Container
	for _, id := range ids {
		out = append(out, Container{ID: id, Name: id + "-name"})
	}
	return out
}

func checkEvents(t *testing.T, engine *dockertest.Engine, want ...string) {
	t.Helper()
	if got := engine.Events(); !reflect.DeepEqual(got, want) {
		t.Errorf("events = %q, want %q", got, want)
	}
}

func checkError(t *testing.T, err error, wants ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want it to contain %q", wants)
	}
	for _, want := range wants {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

func TestWithStoppedStartsInReverseOrder(t *testing.T) {
	engine := dockertest.New(map[string]*dockertest.Container{"app": {Running: true}, "db": {Running: true}})

	err := WithStopped(context.Background(), engine, containers("app", "db"), func(context.Context) error {
		engine.Record("work")
		return nil
	})
	if err != nil {
		t.Fatalf("WithStopped() error = %v", err)
	}
	checkEvents(t, engine, "stopped app", "stopped db", "work", "started db", "started app")
}

func TestWithStoppedWithoutContainersRunsWork(t *testing.T) {
	ran := false
	err := WithStopped(context.Background(), dockertest.New(nil), nil, func(context.Context) error {
		ran = true
		return nil
	})
	if err != nil || !ran {
		t.Errorf("WithStopped() = %v, work ran: %t; want nil, true", err, ran)
	}
}

func TestWithStoppedLeavesStoppedContainerAlone(t *testing.T) {
	engine := dockertest.New(map[string]*dockertest.Container{"app": {}, "db": {Running: true}})

	err := WithStopped(context.Background(), engine, containers("app", "db"), func(context.Context) error { return nil })
	if err != nil {
		t.Fatalf("WithStopped() error = %v", err)
	}
	checkEvents(t, engine, "stopped db", "started db")
}

// A container started with --rm no longer exists once it has stopped.
func TestWithStoppedRefusesAutoRemovedContainer(t *testing.T) {
	engine := dockertest.New(map[string]*dockertest.Container{"app": {Running: true}, "job": {Running: true, AutoRemove: true}})

	err := WithStopped(context.Background(), engine, containers("app", "job"), func(context.Context) error {
		t.Error("work ran")
		return nil
	})
	checkError(t, err, "job-name", "--rm")
	checkEvents(t, engine)
}

func TestWithStoppedReportsFailedRestart(t *testing.T) {
	workErr, startErr := errors.New("work failed"), errors.New("port already allocated")
	for _, tt := range []struct {
		name string
		work error
	}{{"work succeeded", nil}, {"work failed too", workErr}} {
		t.Run(tt.name, func(t *testing.T) {
			engine := dockertest.New(map[string]*dockertest.Container{
				"app": {Running: true},
				"db":  {Running: true, StartErr: startErr},
			})
			err := WithStopped(context.Background(), engine, containers("app", "db"), func(context.Context) error { return tt.work })
			checkError(t, err, "db-name", "port already allocated")
			if !errors.Is(err, startErr) || (tt.work != nil && !errors.Is(err, tt.work)) {
				t.Errorf("error %q does not wrap both failures", err)
			}
			if !engine.Running("app") {
				t.Error("the failed restart kept the other container from being started")
			}
		})
	}
}

func TestWithStoppedRestartsAfterCancellationAndPanic(t *testing.T) {
	t.Run("cancelled", func(t *testing.T) {
		engine := dockertest.New(map[string]*dockertest.Container{"app": {Running: true}})
		ctx, cancel := context.WithCancel(context.Background())
		err := WithStopped(ctx, engine, containers("app"), func(ctx context.Context) error {
			cancel()
			return ctx.Err()
		})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("WithStopped() error = %v, want context.Canceled", err)
		}
		checkEvents(t, engine, "stopped app", "started app")
	})
	t.Run("panic", func(t *testing.T) {
		engine := dockertest.New(map[string]*dockertest.Container{"app": {Running: true}})
		func() {
			defer func() {
				if recover() == nil {
					t.Error("the panic was swallowed")
				}
			}()
			_ = WithStopped(context.Background(), engine, containers("app"), func(context.Context) error { panic("boom") })
		}()
		checkEvents(t, engine, "stopped app", "started app")
	})
}

// Docker completes a stop whose client has gone, and until then ignores
// requests to start the container.
func TestWithStoppedWaitsForAbandonedStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		engine := dockertest.New(map[string]*dockertest.Container{
			"app": {Running: true},
			"db":  {Running: true, StopTakes: docker.StopTimeout + 10*time.Second},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		err := WithStopped(ctx, engine, containers("app", "db"), func(context.Context) error {
			t.Error("work ran although a container was not stopped")
			return nil
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("WithStopped() error = %v, want context.DeadlineExceeded", err)
		}
		checkEvents(t, engine, "stopped app", "stopped db", "started db", "started app")

		time.Sleep(time.Hour)
		if !engine.Running("db") || !engine.Running("app") {
			t.Error("a container is down after WithStopped returned")
		}
	})
}

func TestWithStoppedRefusedStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		engine := dockertest.New(map[string]*dockertest.Container{
			"app": {Running: true},
			"db":  {Running: true, StopErr: errors.New("permission denied")},
		})
		err := WithStopped(context.Background(), engine, containers("app", "db"), func(context.Context) error {
			t.Error("work ran although a container was not stopped")
			return nil
		})
		checkError(t, err, "stopping container db-name", "permission denied")
		checkEvents(t, engine, "stopped app", "started app")
	})
}

// flakyEngine fails every lookup made after a stop was requested.
type flakyEngine struct {
	*dockertest.Engine
	stopRequested bool
}

func (e *flakyEngine) StopContainer(ctx context.Context, id string) error {
	e.stopRequested = true
	_ = e.Engine.StopContainer(ctx, id)
	return errors.New("connection reset")
}

func (e *flakyEngine) RunState(ctx context.Context, id string) (docker.RunState, error) {
	if e.stopRequested {
		return docker.RunState{}, errors.New("connection refused")
	}
	return e.Engine.RunState(ctx, id)
}

func TestWithStoppedStartsContainerInUnknownState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		engine := &flakyEngine{Engine: dockertest.New(map[string]*dockertest.Container{"app": {Running: true}})}
		err := WithStopped(context.Background(), engine, containers("app"), func(context.Context) error { return nil })
		checkError(t, err, "connection reset")
		checkEvents(t, engine.Engine, "stopped app", "started app")
	})
}
