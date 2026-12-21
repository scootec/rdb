package backup

import (
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/scootec/rdb/internal/docker"
)

// runScript runs a single hook script inside the container via `sh -c`,
// bounded by the hook's timeout.
func (o *Orchestrator) runScript(ctx context.Context, ctr docker.ContainerInfo, phase, script string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = docker.DefaultHookTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	log.Info().Str("container", ctr.Name).Str("phase", phase).Msg("running backup script")
	if err := o.dc.ExecCommand(ctx, ctr.ID, []string{"sh", "-c", script}); err != nil {
		return fmt.Errorf("%s script on %s: %w", phase, ctr.Name, err)
	}
	log.Info().Str("container", ctr.Name).Str("phase", phase).Msg("backup script complete")
	return nil
}
