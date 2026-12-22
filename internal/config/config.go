package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/rs/zerolog"
)

// Config holds all configuration parsed from environment variables.
type Config struct {
	// Required restic settings
	ResticRepository string
	ResticPassword   string

	// Scheduler
	CronSchedule string
	// Location is the time zone cron schedules are evaluated in, taken from
	// the standard TZ variable. Unset TZ falls back to the system zone.
	Location *time.Location
	// MaintenanceCron schedules prune + check. Empty or "off" disables it.
	MaintenanceCron string
	// BackupTimeout bounds a single scheduled backup run: when it expires
	// the run's context is cancelled, aborting hung dumps and restic
	// invocations. Zero disables the timeout.
	BackupTimeout time.Duration
	// MaintenanceTimeout bounds a single scheduled maintenance run (prune +
	// check), which on large repositories takes far longer than a backup.
	// Zero disables the timeout.
	MaintenanceTimeout time.Duration
	// ShutdownTimeout is how long, after SIGTERM/SIGINT, an in-flight run may
	// keep going before it is aborted. Zero aborts in-flight runs immediately.
	ShutdownTimeout time.Duration

	// Logging
	LogLevel string

	// Backup behaviour
	ExcludeBindMounts bool
	SkipInit          bool
	// ResticHostname is recorded as the snapshot hostname on backups so that
	// parent-snapshot selection survives container recreations.
	ResticHostname string

	// Retention policy
	KeepDaily   int
	KeepWeekly  int
	KeepMonthly int
	KeepYearly  int
	KeepLast    int
	KeepHourly  int
	KeepWithin  string

	// Health reporting. HealthcheckURL is pinged after each backup run and
	// MaintenanceHealthcheckURL after each maintenance run, both with
	// healthchecks.io semantics (success to the URL, failures to its path + /fail).
	HealthcheckURL            string
	MaintenanceHealthcheckURL string
	// StateFile records the outcome of the last runs for `rdb health`.
	StateFile string
	// HealthGrace is how far past its next scheduled run a job may be before
	// `rdb health` reports it overdue; it must cover the run duration itself,
	// since state is written when a run completes.
	HealthGrace time.Duration
}

// Load reads configuration from environment variables and returns a validated
// Config. A value that cannot be used is an error rather than a silent fall
// back to the default, and all problems are reported together so they can be
// fixed in one go. Unset and empty variables take their default.
func Load() (*Config, error) {
	var env envParser
	cfg := &Config{
		ResticRepository:   os.Getenv("RESTIC_REPOSITORY"),
		ResticPassword:     os.Getenv("RESTIC_PASSWORD"),
		CronSchedule:       envOrDefault("RDB_CRON_SCHEDULE", "0 2 * * *"),
		MaintenanceCron:    envAllowEmpty("RDB_MAINTENANCE_CRON", "0 4 * * 0"),
		BackupTimeout:      env.duration("RDB_BACKUP_TIMEOUT", 2*time.Hour),
		MaintenanceTimeout: env.duration("RDB_MAINTENANCE_TIMEOUT", 12*time.Hour),
		ShutdownTimeout:    env.duration("RDB_SHUTDOWN_TIMEOUT", 5*time.Minute),
		ResticHostname:     envOrDefault("RDB_RESTIC_HOSTNAME", "rdb"),
		LogLevel:           env.logLevel("RDB_LOG_LEVEL", "info"),
		ExcludeBindMounts:  env.bool("RDB_EXCLUDE_BIND_MOUNTS", false),
		SkipInit:           env.bool("RDB_SKIP_INIT", false),
		KeepDaily:          env.count("RESTIC_KEEP_DAILY", 7),
		KeepWeekly:         env.count("RESTIC_KEEP_WEEKLY", 4),
		KeepMonthly:        env.count("RESTIC_KEEP_MONTHLY", 12),
		KeepYearly:         env.count("RESTIC_KEEP_YEARLY", 3),
		KeepLast:           env.int("RESTIC_KEEP_LAST", 0),
		KeepHourly:         env.int("RESTIC_KEEP_HOURLY", 0),
		KeepWithin:         envOrDefault("RESTIC_KEEP_WITHIN", ""),

		HealthcheckURL:            os.Getenv("RDB_HEALTHCHECK_URL"),
		MaintenanceHealthcheckURL: os.Getenv("RDB_MAINTENANCE_HEALTHCHECK_URL"),
		StateFile:                 envOrDefault("RDB_STATE_FILE", "/tmp/rdb-status"),
		HealthGrace:               env.duration("RDB_HEALTH_GRACE", time.Hour),
	}

	loc, err := loadLocation()
	if err != nil {
		env.problems = append(env.problems, err.Error())
	}
	cfg.Location = loc

	env.checkCron("RDB_CRON_SCHEDULE", cfg.CronSchedule, "")
	if cfg.MaintenanceEnabled() {
		env.checkCron("RDB_MAINTENANCE_CRON", cfg.MaintenanceCron, `, or "off" to disable`)
	}

	if cfg.ResticRepository == "" {
		env.problems = append(env.problems, "RESTIC_REPOSITORY is required")
	}
	if cfg.ResticPassword == "" {
		env.problems = append(env.problems, "RESTIC_PASSWORD is required")
	}

	if len(env.problems) > 0 {
		return nil, errors.New(strings.Join(env.problems, "; "))
	}
	return cfg, nil
}

// MaintenanceEnabled reports whether the scheduled prune + check job is enabled.
func (c *Config) MaintenanceEnabled() bool {
	return c.MaintenanceCron != "" && !strings.EqualFold(c.MaintenanceCron, "off")
}

// loadLocation resolves the TZ variable the way the Go runtime does for
// time.Local, but fails loudly on an unknown zone instead of silently
// falling back to UTC, which would shift every scheduled run.
func loadLocation() (*time.Location, error) {
	tz, ok := os.LookupEnv("TZ")
	if !ok {
		return time.Local, nil
	}
	tz = strings.TrimPrefix(tz, ":")
	if strings.HasPrefix(tz, "/") {
		data, err := os.ReadFile(tz)
		if err != nil {
			return nil, fmt.Errorf("TZ: %w", err)
		}
		loc, err := time.LoadLocationFromTZData(tz, data)
		if err != nil {
			return nil, fmt.Errorf("TZ: invalid time zone file %s: %w", tz, err)
		}
		return loc, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("TZ: unknown time zone %q (use an IANA name such as Europe/London)", tz)
	}
	return loc, nil
}

// envAllowEmpty returns the default only when key is unset. Unlike
// envOrDefault, a variable explicitly set to the empty string is preserved,
// so operators can use an empty value to disable a feature.
func envAllowEmpty(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envParser reads typed environment variables, collecting a problem for each
// value it cannot use so that Load can report them all at once.
type envParser struct {
	problems []string
}

func (p *envParser) invalid(key, value, accepted string) {
	p.problems = append(p.problems, fmt.Sprintf("%s: invalid value %q (use %s)", key, value, accepted))
}

func (p *envParser) bool(key string, def bool) bool {
	raw := os.Getenv(key)
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "":
		return def
	case "yes", "on":
		return true
	case "no", "off":
		return false
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		p.invalid(key, raw, "true/false, yes/no, on/off or 1/0")
		return def
	}
	return b
}

func (p *envParser) duration(key string, def time.Duration) time.Duration {
	raw := os.Getenv(key)
	v := strings.TrimSpace(raw)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		p.invalid(key, raw, "a duration of 0 or more with a unit, such as 90s, 45m or 2h")
		return def
	}
	return d
}

func (p *envParser) int(key string, def int) int {
	raw := os.Getenv(key)
	v := strings.TrimSpace(raw)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		p.invalid(key, raw, "a whole number, such as 7")
		return def
	}
	return n
}

// count is int for the --keep-* options that are always passed to restic,
// which rejects negative values and would fail every forget. The options that
// are only passed when positive use int: a negative value there means off.
func (p *envParser) count(key string, def int) int {
	n := p.int(key, def)
	if n < 0 {
		p.invalid(key, os.Getenv(key), "a whole number of 0 or more")
		return def
	}
	return n
}

func (p *envParser) logLevel(key, def string) string {
	raw := os.Getenv(key)
	v := strings.TrimSpace(raw)
	if v == "" {
		return def
	}
	if _, err := zerolog.ParseLevel(v); err != nil {
		p.invalid(key, raw, "trace, debug, info, warn, error, fatal, panic or disabled")
		return def
	}
	return v
}

// checkCron records a problem if spec is not a schedule the scheduler accepts.
// alternative is appended to the description of what is accepted.
func (p *envParser) checkCron(key, spec, alternative string) {
	var err error
	if (strings.HasPrefix(spec, "TZ=") || strings.HasPrefix(spec, "CRON_TZ=")) && !strings.Contains(spec, " ") {
		// cron.ParseStandard panics on a time zone with nothing after it.
		err = errors.New("no schedule after the time zone")
	} else {
		_, err = cron.ParseStandard(spec)
	}
	if err != nil {
		p.invalid(key, spec, fmt.Sprintf("a 5-field cron schedule such as \"0 2 * * *\"%s: %v", alternative, err))
	}
}
