// Package quiesce stops containers for the duration of some work on their
// volumes and brings them back afterwards.
package quiesce

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/scootec/rdb/internal/docker"
)

// Engine is what quiescing needs from Docker.
type Engine interface {
	RunState(ctx context.Context, containerID string) (docker.RunState, error)
	StopContainer(ctx context.Context, containerID string) error
	StartContainer(ctx context.Context, containerID string) error
}

// Container identifies a container to stop. Name is used in messages.
type Container struct {
	ID   string
	Name string
}

const (
	// settleLimit bounds the wait for a stop whose request failed. Docker
	// kills a container that ignores the stop signal for docker.StopTimeout,
	// and may then take several seconds more to see it exit.
	settleLimit    = docker.StopTimeout + 30*time.Second
	settleInterval = 500 * time.Millisecond

	// startLimit bounds starting one container again.
	startLimit = time.Minute
)

// WithStopped stops the containers in the given order, runs work, and starts
// them again in reverse order. A container that is not running is left alone:
// it is neither stopped nor started.
//
// If a container cannot be stopped, work does not run. Either way — and also
// when work fails or panics, or ctx is cancelled — every container this call
// stopped is started again, on a context detached from ctx. A container that
// could not be started is reported in the returned error, joined with the
// error of the work.
func WithStopped(ctx context.Context, engine Engine, containers []Container, work func(context.Context) error) (err error) {
	// Checked for all of them before touching any.
	for _, ctr := range containers {
		state, err := engine.RunState(ctx, ctr.ID)
		if err != nil {
			return fmt.Errorf("checking container %s before stopping it: %w", ctr.Name, err)
		}
		if state.Running && state.AutoRemove {
			return fmt.Errorf("container %s was started with --rm: Docker would delete it when it is stopped, so it could not be started again", ctr.Name)
		}
	}

	var stopped []Container
	// The last container whose stop was requested, if that request failed.
	var unsettled string
	defer func() {
		for i := len(stopped) - 1; i >= 0; i-- {
			ctr := stopped[i]
			if startErr := restart(context.WithoutCancel(ctx), engine, ctr, ctr.ID == unsettled); startErr != nil {
				// Logged as well because a panic discards the returned error.
				log.Error().Err(startErr).Str("container", ctr.Name).Msg("container is left stopped")
				err = errors.Join(err, startErr)
			}
		}
	}()

	for _, ctr := range containers {
		// Looked up again: stopping the previous containers can take long
		// enough for this one to have been stopped by someone else, and then
		// it is not ours to start.
		state, err := engine.RunState(ctx, ctr.ID)
		if err != nil {
			return fmt.Errorf("checking container %s before stopping it: %w", ctr.Name, err)
		}
		if !state.Running {
			log.Info().Str("container", ctr.Name).Msg("container is not running, no need to stop it")
			continue
		}

		log.Info().Str("container", ctr.Name).Msg("stopping container")
		stopped = append(stopped, ctr)
		if err := engine.StopContainer(ctx, ctr.ID); err != nil {
			unsettled = ctr.ID
			return fmt.Errorf("stopping container %s: %w", ctr.Name, err)
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	return work(ctx)
}

// restart starts a container again. ctx must not be subject to the
// cancellation of the run.
//
// With unsettled set, the request to stop the container failed, which does
// not mean that it keeps running: Docker carries on with a stop after the
// client has gone. Until that stop completes the container counts as running,
// so starting it is a no-op ("304 Not Modified"), after which it dies. Hence
// wait for it to have stopped first.
func restart(ctx context.Context, engine Engine, ctr Container, unsettled bool) error {
	if unsettled && !waitStopped(ctx, engine, ctr) {
		log.Info().Str("container", ctr.Name).Msg("container is still running, its stop did not take effect")
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, startLimit)
	defer cancel()
	log.Info().Str("container", ctr.Name).Msg("starting container again")
	if err := engine.StartContainer(ctx, ctr.ID); err != nil {
		return fmt.Errorf("container %s was stopped and could not be started again: %w", ctr.Name, err)
	}
	return nil
}

// waitStopped waits until the container is no longer running. It returns
// false if the container is still running at the end of settleLimit, by when
// Docker would have completed any stop. Failed lookups are retried, and if
// the state is still unknown at the end the container counts as stopped:
// starting one that is running does no harm.
func waitStopped(ctx context.Context, engine Engine, ctr Container) bool {
	ctx, cancel := context.WithTimeout(ctx, settleLimit)
	defer cancel()

	running := false
	for {
		state, err := engine.RunState(ctx, ctr.ID)
		switch {
		case ctx.Err() != nil:
			return !running
		case err != nil:
			log.Warn().Err(err).Str("container", ctr.Name).Msg("could not check whether the container has stopped")
			running = false
		case !state.Running:
			return true
		default:
			running = true
		}
		select {
		case <-ctx.Done():
			return !running
		case <-time.After(settleInterval):
		}
	}
}
