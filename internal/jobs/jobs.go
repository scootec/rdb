// Package jobs defines rdb's two jobs, backup and maintenance: their steps,
// schedule, timeout, and how each run is reported. The scheduler, the manual
// commands and `rdb health` all go through it, so they cannot disagree.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/scootec/rdb/internal/config"
	"github.com/scootec/rdb/internal/health"
	"github.com/scootec/rdb/internal/restic"
	"github.com/scootec/rdb/internal/scheduler"
)

// Repository is the subset of restic.Runner the jobs use.
type Repository interface {
	InitRepo(ctx context.Context) error
	Unlock(ctx context.Context) error
	Forget(ctx context.Context, policy restic.RetentionPolicy) error
	Prune(ctx context.Context) error
	Check(ctx context.Context) error
}

// BackupFunc backs up all labelled containers, e.g. Orchestrator.Run.
type BackupFunc func(ctx context.Context) error

// job holds the settings of a job that do not depend on how it is started.
type job struct {
	name     string // key in the health state file
	schedule string // empty when the job is not scheduled
	timeout  time.Duration
	pingURL  string
}

func backupJob(cfg *config.Config) job {
	return job{
		name:     "backup",
		schedule: cfg.CronSchedule,
		timeout:  cfg.BackupTimeout,
		pingURL:  cfg.HealthcheckURL,
	}
}

func maintenanceJob(cfg *config.Config) job {
	j := job{
		name:     "maintenance",
		schedule: cfg.MaintenanceCron,
		timeout:  cfg.MaintenanceTimeout,
		pingURL:  cfg.MaintenanceHealthcheckURL,
	}
	if !cfg.MaintenanceEnabled() {
		j.schedule = ""
	}
	return j
}

// schedules maps the name of each scheduled job to its cron schedule.
func schedules(cfg *config.Config) map[string]string {
	s := map[string]string{}
	for _, j := range []job{backupJob(cfg), maintenanceJob(cfg)} {
		if j.schedule != "" {
			s[j.name] = j.schedule
		}
	}
	return s
}

// Scheduled returns the jobs for scheduler.Run, which applies their timeouts.
// Maintenance is left out when it is disabled.
//
// The scheduled backup applies the retention policy after the backup, so
// scheduled maintenance only prunes and checks.
func Scheduled(cfg *config.Config, backup BackupFunc, repo Repository) []scheduler.Job {
	b := backupJob(cfg)
	scheduled := []scheduler.Job{b.scheduled(cfg, repo, func(ctx context.Context) error {
		return backupAndForget(ctx, cfg, backup, repo)
	})}

	if m := maintenanceJob(cfg); m.schedule != "" {
		scheduled = append(scheduled, m.scheduled(cfg, repo, func(ctx context.Context) error {
			return pruneAndCheck(ctx, repo)
		}))
	}
	return scheduled
}

func (j job) scheduled(cfg *config.Config, repo Repository, steps func(context.Context) error) scheduler.Job {
	return scheduler.Job{
		Name:     j.name,
		Schedule: j.schedule,
		Timeout:  j.timeout,
		Fn: func(ctx context.Context) error {
			return j.run(ctx, cfg.StateFile, repo, steps)
		},
	}
}

// RunBackup runs a backup now, for `rdb backup`. Unlike the scheduled job it
// does not apply the retention policy, so a manual backup never removes
// snapshots. It is bounded by the same timeout.
//
// It first initialises the repository unless that is disabled. A failure there
// is returned but not reported, because no backup run took place.
func RunBackup(ctx context.Context, cfg *config.Config, backup BackupFunc, repo Repository) error {
	j := backupJob(cfg)
	if j.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, j.timeout)
		defer cancel()
	}
	if !cfg.SkipInit {
		if err := repo.InitRepo(ctx); err != nil {
			return fmt.Errorf("failed to initialise restic repository: %w", err)
		}
	}
	return j.run(ctx, cfg.StateFile, repo, backup)
}

// RunMaintenance runs maintenance now, for `rdb maintenance`. Unlike the
// scheduled job it also applies the retention policy, so one command brings
// the repository fully up to date, and it has no timeout: someone is there to
// interrupt it.
func RunMaintenance(ctx context.Context, cfg *config.Config, repo Repository) error {
	return maintenanceJob(cfg).run(ctx, cfg.StateFile, repo, func(ctx context.Context) error {
		if err := repo.Forget(ctx, retentionPolicy(cfg)); err != nil {
			return fmt.Errorf("forget failed: %w", err)
		}
		return pruneAndCheck(ctx, repo)
	})
}

// run clears stale locks, runs the job's steps, and reports the outcome once.
func (j job) run(ctx context.Context, stateFile string, repo Repository, steps func(context.Context) error) error {
	// A restic process that was killed leaves its lock behind, which would
	// fail every later forget and prune. This is best effort: if a lock really
	// is in the way, the step that needs the repository reports it.
	if err := repo.Unlock(ctx); err != nil {
		log.Warn().Err(err).Str("job", j.name).Msg("could not remove stale repository locks")
	}

	runErr := steps(ctx)
	j.report(stateFile, runErr)
	return runErr
}

// report records a run's outcome and pings the healthcheck URL. Reporting
// problems are logged but never affect the run result.
func (j job) report(stateFile string, runErr error) {
	if err := health.Record(stateFile, j.name, runErr, time.Now()); err != nil {
		log.Warn().Err(err).Str("path", stateFile).Msg("failed to write health state file")
	}
	health.NewPinger(j.pingURL).Ping(j.name, runErr)
}

// backupAndForget backs up and then applies the retention policy, even if the
// backup failed: otherwise one stopped container would end retention for all
// of them. That is safe because the policy counts existing snapshots, so a
// container that is not being backed up keeps those it has.
//
// A cancelled or timed-out run skips retention, since it has to end now.
func backupAndForget(ctx context.Context, cfg *config.Config, backup BackupFunc, repo Repository) error {
	backupErr := backup(ctx)
	if err := ctx.Err(); err != nil {
		return errors.Join(backupErr, fmt.Errorf("retention policy not applied: %w", err))
	}

	log.Info().Msg("applying retention policy")
	if err := repo.Forget(ctx, retentionPolicy(cfg)); err != nil {
		return errors.Join(backupErr, fmt.Errorf("forget failed: %w", err))
	}
	return backupErr
}

func pruneAndCheck(ctx context.Context, repo Repository) error {
	if err := repo.Prune(ctx); err != nil {
		return fmt.Errorf("prune failed: %w", err)
	}
	if err := repo.Check(ctx); err != nil {
		return fmt.Errorf("check failed: %w", err)
	}
	return nil
}

func retentionPolicy(cfg *config.Config) restic.RetentionPolicy {
	return restic.RetentionPolicy{
		Daily:   cfg.KeepDaily,
		Weekly:  cfg.KeepWeekly,
		Monthly: cfg.KeepMonthly,
		Yearly:  cfg.KeepYearly,
		Last:    cfg.KeepLast,
		Hourly:  cfg.KeepHourly,
		Within:  cfg.KeepWithin,
	}
}

// MarkPending records at scheduler startup that the scheduled jobs are due to
// run, so that CheckHealth also notices a job that never does.
func MarkPending(cfg *config.Config, now time.Time) error {
	var names []string
	for name := range schedules(cfg) {
		names = append(names, name)
	}
	return health.MarkPending(cfg.StateFile, now, names...)
}

// CheckHealth returns an error if the last run of a job failed or a scheduled
// run is overdue at now.
func CheckHealth(cfg *config.Config, now time.Time) error {
	state, err := health.ReadState(cfg.StateFile)
	if err != nil {
		return fmt.Errorf("no run state at %s (scheduler not running?): %w", cfg.StateFile, err)
	}
	return health.Evaluate(state, schedules(cfg), cfg.HealthGrace, now.In(cfg.Location))
}
