// Package dockertest provides an in-memory stand-in for the parts of Docker
// that several packages' tests need.
package dockertest

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/scootec/rdb/internal/docker"
)

// Container is the simulated state of one container.
type Container struct {
	Running    bool
	AutoRemove bool

	// StopTakes is how long Docker needs to stop the container.
	StopTakes time.Duration
	// StopErr makes Docker refuse to stop the container, StartErr to start it.
	StopErr  error
	StartErr error
}

// Engine simulates running, stopping and starting containers. Like the real
// Docker Engine it completes a stop whose client has gone, and ignores a
// request to start a container that is still running.
type Engine struct {
	mu         sync.Mutex
	containers map[string]*Container
	events     []string
}

// New returns an Engine with the given containers, by ID.
func New(containers map[string]*Container) *Engine {
	return &Engine{containers: containers}
}

// Record appends to the event log, so that a test can check what else
// happened between the stops and starts.
func (e *Engine) Record(format string, args ...any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, fmt.Sprintf(format, args...))
}

// Events returns everything recorded so far, including "stopped <id>" and
// "started <id>" for each actual change of state.
func (e *Engine) Events() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.events...)
}

// Running reports whether the container is running.
func (e *Engine) Running(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.containers[id].Running
}

func (e *Engine) lookup(ctx context.Context, id string) (*Container, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctr, ok := e.containers[id]
	if !ok {
		return nil, fmt.Errorf("no such container: %s", id)
	}
	return ctr, nil
}

// RunState implements quiesce.Engine.
func (e *Engine) RunState(ctx context.Context, id string) (docker.RunState, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ctr, err := e.lookup(ctx, id)
	if err != nil {
		return docker.RunState{}, err
	}
	return docker.RunState{Running: ctr.Running, AutoRemove: ctr.AutoRemove}, nil
}

// StopContainer implements quiesce.Engine.
func (e *Engine) StopContainer(ctx context.Context, id string) error {
	e.mu.Lock()
	ctr, err := e.lookup(ctx, id)
	if err == nil {
		err = ctr.StopErr
	}
	e.mu.Unlock()
	if err != nil {
		return err
	}

	done := make(chan struct{})
	time.AfterFunc(ctr.StopTakes, func() {
		defer close(done)
		e.mu.Lock()
		defer e.mu.Unlock()
		if ctr.Running {
			ctr.Running = false
			e.events = append(e.events, "stopped "+id)
		}
	})
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// StartContainer implements quiesce.Engine.
func (e *Engine) StartContainer(ctx context.Context, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	ctr, err := e.lookup(ctx, id)
	if err != nil {
		return err
	}
	if ctr.Running {
		return nil
	}
	if ctr.StartErr != nil {
		return ctr.StartErr
	}
	ctr.Running = true
	e.events = append(e.events, "started "+id)
	return nil
}
