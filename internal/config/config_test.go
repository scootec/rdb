package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestEnvOrDefault(t *testing.T) {
	t.Run("set value wins", func(t *testing.T) {
		t.Setenv("RDB_TEST_STR", "custom")
		if got := envOrDefault("RDB_TEST_STR", "def"); got != "custom" {
			t.Errorf("envOrDefault() = %q, want %q", got, "custom")
		}
	})

	t.Run("unset falls back to default", func(t *testing.T) {
		if got := envOrDefault("RDB_TEST_UNSET", "def"); got != "def" {
			t.Errorf("envOrDefault() = %q, want %q", got, "def")
		}
	})

	t.Run("empty value falls back to default", func(t *testing.T) {
		t.Setenv("RDB_TEST_EMPTY", "")
		if got := envOrDefault("RDB_TEST_EMPTY", "def"); got != "def" {
			t.Errorf("envOrDefault() = %q, want %q", got, "def")
		}
	})
}

// checkProblems asserts that p recorded a problem naming key and value exactly
// when wantErr is set.
func checkProblems(t *testing.T, p envParser, key, value string, wantErr bool) {
	t.Helper()
	if !wantErr {
		if len(p.problems) != 0 {
			t.Errorf("unexpected problems for %q: %v", value, p.problems)
		}
		return
	}
	if len(p.problems) != 1 {
		t.Fatalf("got %d problems for %q, want 1: %v", len(p.problems), value, p.problems)
	}
	if !strings.Contains(p.problems[0], key) || !strings.Contains(p.problems[0], value) {
		t.Errorf("problem %q does not name %s and %q", p.problems[0], key, value)
	}
}

func TestEnvBool(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		set     bool
		def     bool
		want    bool
		wantErr bool
	}{
		{name: "unset returns default true", def: true, want: true},
		{name: "unset returns default false"},
		{name: "empty returns default", set: true, def: true, want: true},
		{name: "blank returns default", value: "  ", set: true, def: true, want: true},
		{name: "true", value: "true", set: true, want: true},
		{name: "1", value: "1", set: true, want: true},
		{name: "TRUE", value: "TRUE", set: true, want: true},
		{name: "t", value: "t", set: true, want: true},
		{name: "yes", value: "yes", set: true, want: true},
		{name: "On", value: "On", set: true, want: true},
		{name: "surrounding space", value: " YES ", set: true, want: true},
		{name: "false", value: "false", set: true, def: true},
		{name: "0", value: "0", set: true, def: true},
		{name: "No", value: "No", set: true, def: true},
		{name: "OFF", value: "OFF", set: true, def: true},
		{name: "garbage is an error", value: "banana", set: true, def: true, want: true, wantErr: true},
		{name: "other number is an error", value: "2", set: true, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.set {
				t.Setenv("RDB_TEST_BOOL", tt.value)
			}
			var p envParser
			if got := p.bool("RDB_TEST_BOOL", tt.def); got != tt.want {
				t.Errorf("bool(%q, %v) = %v, want %v", tt.value, tt.def, got, tt.want)
			}
			checkProblems(t, p, "RDB_TEST_BOOL", tt.value, tt.wantErr)
		})
	}
}

func TestEnvInt(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		set     bool
		want    int
		wantErr bool
		// countErr is whether the value is rejected by count, which also
		// refuses negatives.
		countErr bool
	}{
		{name: "unset returns default", want: 7},
		{name: "empty returns default", set: true, want: 7},
		{name: "valid int", value: "42", set: true, want: 42},
		{name: "surrounding space", value: " 42 ", set: true, want: 42},
		{name: "zero", value: "0", set: true, want: 0},
		{name: "negative", value: "-3", set: true, want: -3, countErr: true},
		{name: "garbage is an error", value: "many", set: true, want: 7, wantErr: true, countErr: true},
		{name: "unit is an error", value: "30d", set: true, want: 7, wantErr: true, countErr: true},
		{name: "float is an error", value: "1.5", set: true, want: 7, wantErr: true, countErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.set {
				t.Setenv("RDB_TEST_INT", tt.value)
			}
			var p envParser
			if got := p.int("RDB_TEST_INT", 7); got != tt.want {
				t.Errorf("int(%q) = %d, want %d", tt.value, got, tt.want)
			}
			checkProblems(t, p, "RDB_TEST_INT", tt.value, tt.wantErr)

			var pc envParser
			pc.count("RDB_TEST_INT", 7)
			checkProblems(t, pc, "RDB_TEST_INT", tt.value, tt.countErr)
		})
	}
}

func TestEnvDuration(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		set     bool
		want    time.Duration
		wantErr bool
	}{
		{name: "unset returns default", want: time.Hour},
		{name: "empty returns default", set: true, want: time.Hour},
		{name: "valid duration", value: "90m", set: true, want: 90 * time.Minute},
		{name: "seconds", value: "30s", set: true, want: 30 * time.Second},
		{name: "surrounding space", value: " 30s ", set: true, want: 30 * time.Second},
		{name: "zero needs no unit", value: "0", set: true, want: 0},
		{name: "garbage is an error", value: "soon", set: true, want: time.Hour, wantErr: true},
		{name: "bare number is an error", value: "5", set: true, want: time.Hour, wantErr: true},
		{name: "negative is an error", value: "-5m", set: true, want: time.Hour, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.set {
				t.Setenv("RDB_TEST_DURATION", tt.value)
			}
			var p envParser
			if got := p.duration("RDB_TEST_DURATION", time.Hour); got != tt.want {
				t.Errorf("duration(%q) = %v, want %v", tt.value, got, tt.want)
			}
			checkProblems(t, p, "RDB_TEST_DURATION", tt.value, tt.wantErr)
		})
	}
}

func TestLoad(t *testing.T) {
	// Clear every variable Load reads so ambient environment cannot leak in.
	// t.Setenv registers restoration of the original value; the subsequent
	// Unsetenv makes the variable truly unset (set-but-empty is meaningful
	// for RDB_MAINTENANCE_CRON).
	clearEnv := func(t *testing.T) {
		for _, key := range []string{
			"RESTIC_REPOSITORY", "RESTIC_PASSWORD",
			"RDB_CRON_SCHEDULE", "RDB_MAINTENANCE_CRON", "RDB_LOG_LEVEL",
			"RDB_INCLUDE_PROJECT_NAME", "RDB_EXCLUDE_BIND_MOUNTS", "RDB_SKIP_INIT",
			"RDB_RESTIC_HOSTNAME",
			"RESTIC_KEEP_DAILY", "RESTIC_KEEP_WEEKLY", "RESTIC_KEEP_MONTHLY",
			"RESTIC_KEEP_YEARLY", "RESTIC_KEEP_LAST", "RESTIC_KEEP_HOURLY",
			"RESTIC_KEEP_WITHIN",
			"RDB_HEALTHCHECK_URL", "RDB_MAINTENANCE_HEALTHCHECK_URL",
			"RDB_STATE_FILE", "RDB_HEALTH_GRACE",
			"RDB_BACKUP_TIMEOUT", "RDB_MAINTENANCE_TIMEOUT", "RDB_SHUTDOWN_TIMEOUT", "TZ",
		} {
			t.Setenv(key, "")
			os.Unsetenv(key)
		}
	}

	t.Run("missing RESTIC_REPOSITORY errors", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("RESTIC_PASSWORD", "pw")
		if _, err := Load(); err == nil {
			t.Fatal("Load() expected error for missing RESTIC_REPOSITORY, got nil")
		}
	})

	t.Run("missing RESTIC_PASSWORD errors", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("RESTIC_REPOSITORY", "/repo")
		if _, err := Load(); err == nil {
			t.Fatal("Load() expected error for missing RESTIC_PASSWORD, got nil")
		}
	})

	t.Run("defaults applied when only required vars set", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("RESTIC_REPOSITORY", "/repo")
		t.Setenv("RESTIC_PASSWORD", "pw")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() unexpected error: %v", err)
		}
		if cfg.CronSchedule != "0 2 * * *" {
			t.Errorf("CronSchedule = %q, want %q", cfg.CronSchedule, "0 2 * * *")
		}
		if cfg.MaintenanceCron != "0 4 * * 0" {
			t.Errorf("MaintenanceCron = %q, want %q", cfg.MaintenanceCron, "0 4 * * 0")
		}
		if !cfg.MaintenanceEnabled() {
			t.Error("MaintenanceEnabled() = false, want true by default")
		}
		if cfg.ResticHostname != "rdb" {
			t.Errorf("ResticHostname = %q, want %q", cfg.ResticHostname, "rdb")
		}
		if cfg.LogLevel != "info" {
			t.Errorf("LogLevel = %q, want %q", cfg.LogLevel, "info")
		}
		if cfg.ExcludeBindMounts || cfg.SkipInit {
			t.Errorf("bool defaults = %v/%v, want both false",
				cfg.ExcludeBindMounts, cfg.SkipInit)
		}
		if cfg.KeepDaily != 7 || cfg.KeepWeekly != 4 || cfg.KeepMonthly != 12 || cfg.KeepYearly != 3 {
			t.Errorf("retention defaults = %d/%d/%d/%d, want 7/4/12/3",
				cfg.KeepDaily, cfg.KeepWeekly, cfg.KeepMonthly, cfg.KeepYearly)
		}
		if cfg.KeepLast != 0 || cfg.KeepHourly != 0 || cfg.KeepWithin != "" {
			t.Errorf("KeepLast/KeepHourly/KeepWithin = %d/%d/%q, want 0/0/\"\"",
				cfg.KeepLast, cfg.KeepHourly, cfg.KeepWithin)
		}
		if cfg.HealthcheckURL != "" || cfg.MaintenanceHealthcheckURL != "" {
			t.Errorf("healthcheck URLs = %q/%q, want both empty by default",
				cfg.HealthcheckURL, cfg.MaintenanceHealthcheckURL)
		}
		if cfg.StateFile != "/tmp/rdb-status" {
			t.Errorf("StateFile = %q, want %q", cfg.StateFile, "/tmp/rdb-status")
		}
		if cfg.HealthGrace != time.Hour {
			t.Errorf("HealthGrace = %v, want %v", cfg.HealthGrace, time.Hour)
		}
		if cfg.BackupTimeout != 2*time.Hour {
			t.Errorf("BackupTimeout = %v, want %v", cfg.BackupTimeout, 2*time.Hour)
		}
		if cfg.MaintenanceTimeout != 12*time.Hour {
			t.Errorf("MaintenanceTimeout = %v, want %v", cfg.MaintenanceTimeout, 12*time.Hour)
		}
		if cfg.ShutdownTimeout != 5*time.Minute {
			t.Errorf("ShutdownTimeout = %v, want %v", cfg.ShutdownTimeout, 5*time.Minute)
		}
	})

	t.Run("explicit values override defaults", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("RESTIC_REPOSITORY", "s3:s3.example.com/bucket")
		t.Setenv("RESTIC_PASSWORD", "pw")
		t.Setenv("RDB_CRON_SCHEDULE", "*/15 * * * *")
		t.Setenv("RDB_MAINTENANCE_CRON", "30 3 * * 6")
		t.Setenv("RDB_RESTIC_HOSTNAME", "my-backup-host")
		t.Setenv("RDB_LOG_LEVEL", "debug")
		t.Setenv("RDB_EXCLUDE_BIND_MOUNTS", "1")
		t.Setenv("RDB_SKIP_INIT", "true")
		t.Setenv("RESTIC_KEEP_DAILY", "14")
		t.Setenv("RESTIC_KEEP_LAST", "5")
		t.Setenv("RESTIC_KEEP_WITHIN", "30d")
		t.Setenv("RDB_HEALTHCHECK_URL", "https://hc.example.com/ping/uuid-1")
		t.Setenv("RDB_MAINTENANCE_HEALTHCHECK_URL", "https://hc.example.com/ping/uuid-2")
		t.Setenv("RDB_STATE_FILE", "/var/lib/rdb/status")
		t.Setenv("RDB_HEALTH_GRACE", "2h")
		t.Setenv("RDB_BACKUP_TIMEOUT", "45m")
		t.Setenv("RDB_MAINTENANCE_TIMEOUT", "6h")
		t.Setenv("RDB_SHUTDOWN_TIMEOUT", "90s")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() unexpected error: %v", err)
		}
		if cfg.ResticRepository != "s3:s3.example.com/bucket" {
			t.Errorf("ResticRepository = %q", cfg.ResticRepository)
		}
		if cfg.CronSchedule != "*/15 * * * *" {
			t.Errorf("CronSchedule = %q", cfg.CronSchedule)
		}
		if cfg.LogLevel != "debug" {
			t.Errorf("LogLevel = %q", cfg.LogLevel)
		}
		if !cfg.ExcludeBindMounts || !cfg.SkipInit {
			t.Errorf("bools = %v/%v, want both true",
				cfg.ExcludeBindMounts, cfg.SkipInit)
		}
		if cfg.KeepDaily != 14 || cfg.KeepLast != 5 || cfg.KeepWithin != "30d" {
			t.Errorf("KeepDaily/KeepLast/KeepWithin = %d/%d/%q, want 14/5/30d",
				cfg.KeepDaily, cfg.KeepLast, cfg.KeepWithin)
		}
		if cfg.MaintenanceCron != "30 3 * * 6" {
			t.Errorf("MaintenanceCron = %q, want %q", cfg.MaintenanceCron, "30 3 * * 6")
		}
		if cfg.ResticHostname != "my-backup-host" {
			t.Errorf("ResticHostname = %q, want %q", cfg.ResticHostname, "my-backup-host")
		}
		if cfg.HealthcheckURL != "https://hc.example.com/ping/uuid-1" {
			t.Errorf("HealthcheckURL = %q", cfg.HealthcheckURL)
		}
		if cfg.MaintenanceHealthcheckURL != "https://hc.example.com/ping/uuid-2" {
			t.Errorf("MaintenanceHealthcheckURL = %q", cfg.MaintenanceHealthcheckURL)
		}
		if cfg.StateFile != "/var/lib/rdb/status" {
			t.Errorf("StateFile = %q", cfg.StateFile)
		}
		if cfg.HealthGrace != 2*time.Hour {
			t.Errorf("HealthGrace = %v, want 2h", cfg.HealthGrace)
		}
		if cfg.BackupTimeout != 45*time.Minute {
			t.Errorf("BackupTimeout = %v, want 45m", cfg.BackupTimeout)
		}
		if cfg.MaintenanceTimeout != 6*time.Hour {
			t.Errorf("MaintenanceTimeout = %v, want 6h", cfg.MaintenanceTimeout)
		}
		if cfg.ShutdownTimeout != 90*time.Second {
			t.Errorf("ShutdownTimeout = %v, want 90s", cfg.ShutdownTimeout)
		}
	})

	t.Run("empty RDB_MAINTENANCE_CRON disables maintenance", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("RESTIC_REPOSITORY", "/repo")
		t.Setenv("RESTIC_PASSWORD", "pw")
		t.Setenv("RDB_MAINTENANCE_CRON", "")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() unexpected error: %v", err)
		}
		if cfg.MaintenanceEnabled() {
			t.Error("MaintenanceEnabled() = true, want false for empty value")
		}
	})

	t.Run("RDB_MAINTENANCE_CRON=off disables maintenance", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("RESTIC_REPOSITORY", "/repo")
		t.Setenv("RESTIC_PASSWORD", "pw")
		t.Setenv("RDB_MAINTENANCE_CRON", "OFF")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() unexpected error: %v", err)
		}
		if cfg.MaintenanceEnabled() {
			t.Error("MaintenanceEnabled() = true, want false for 'OFF'")
		}
	})

	t.Run("TZ unset uses the system zone", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("RESTIC_REPOSITORY", "/repo")
		t.Setenv("RESTIC_PASSWORD", "pw")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() unexpected error: %v", err)
		}
		if cfg.Location != time.Local {
			t.Errorf("Location = %v, want time.Local", cfg.Location)
		}
	})

	t.Run("TZ selects the schedule time zone", func(t *testing.T) {
		for _, tz := range []string{"Australia/Sydney", ":Australia/Sydney"} {
			clearEnv(t)
			t.Setenv("RESTIC_REPOSITORY", "/repo")
			t.Setenv("RESTIC_PASSWORD", "pw")
			t.Setenv("TZ", tz)

			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() with TZ=%q unexpected error: %v", tz, err)
			}
			if got := cfg.Location.String(); got != "Australia/Sydney" {
				t.Errorf("TZ=%q: Location = %q, want Australia/Sydney", tz, got)
			}
		}
	})

	t.Run("empty TZ means UTC", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("RESTIC_REPOSITORY", "/repo")
		t.Setenv("RESTIC_PASSWORD", "pw")
		t.Setenv("TZ", "")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() unexpected error: %v", err)
		}
		if cfg.Location != time.UTC {
			t.Errorf("Location = %v, want UTC", cfg.Location)
		}
	})

	t.Run("unknown TZ errors", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("RESTIC_REPOSITORY", "/repo")
		t.Setenv("RESTIC_PASSWORD", "pw")
		t.Setenv("TZ", "Mars/Olympus_Mons")

		if _, err := Load(); err == nil {
			t.Fatal("Load() expected error for unknown TZ, got nil")
		}
	})

	setRequired := func(t *testing.T) {
		clearEnv(t)
		t.Setenv("RESTIC_REPOSITORY", "/repo")
		t.Setenv("RESTIC_PASSWORD", "pw")
	}

	t.Run("removed RDB_INCLUDE_PROJECT_NAME is ignored", func(t *testing.T) {
		setRequired(t)
		t.Setenv("RDB_INCLUDE_PROJECT_NAME", "banana")
		if _, err := Load(); err != nil {
			t.Fatalf("Load() unexpected error: %v", err)
		}
	})

	t.Run("accepted values", func(t *testing.T) {
		for _, tt := range []struct{ key, value string }{
			{"RDB_CRON_SCHEDULE", "@daily"},
			{"RDB_CRON_SCHEDULE", "CRON_TZ=America/New_York 0 4 * * 0"},
			{"RDB_MAINTENANCE_CRON", "CRON_TZ=America/New_York 0 4 * * 0"},
			{"RDB_LOG_LEVEL", "WARN"},
			{"RDB_LOG_LEVEL", "disabled"},
			{"RDB_BACKUP_TIMEOUT", "0"},
			// Only passed to restic when positive, so negative means off.
			{"RESTIC_KEEP_LAST", "-1"},
			{"RESTIC_KEEP_HOURLY", "-1"},
		} {
			setRequired(t)
			t.Setenv(tt.key, tt.value)
			if _, err := Load(); err != nil {
				t.Errorf("Load() with %s=%q unexpected error: %v", tt.key, tt.value, err)
			}
		}
	})

	t.Run("invalid values are errors naming the variable and value", func(t *testing.T) {
		for _, tt := range []struct{ key, value string }{
			{"RDB_CRON_SCHEDULE", "daily"},
			{"RDB_CRON_SCHEDULE", "0 0 2 * * *"},
			{"RDB_CRON_SCHEDULE", "CRON_TZ=Mars/Olympus_Mons 0 2 * * *"},
			{"RDB_CRON_SCHEDULE", "CRON_TZ=UTC"},
			{"RDB_MAINTENANCE_CRON", "never"},
			{"RDB_LOG_LEVEL", "verbose"},
			{"RDB_EXCLUDE_BIND_MOUNTS", "banana"},
			{"RDB_SKIP_INIT", "banana"},
			{"RDB_BACKUP_TIMEOUT", "-1h"},
			{"RDB_MAINTENANCE_TIMEOUT", "12"},
			{"RDB_SHUTDOWN_TIMEOUT", "soon"},
			{"RDB_HEALTH_GRACE", "1 hour"},
			// Always passed to restic, which rejects negative counts.
			{"RESTIC_KEEP_DAILY", "-1"},
			{"RESTIC_KEEP_WEEKLY", "-1"},
			{"RESTIC_KEEP_MONTHLY", "-1"},
			{"RESTIC_KEEP_YEARLY", "-1"},
			{"RESTIC_KEEP_LAST", "all"},
			{"RESTIC_KEEP_HOURLY", "24h"},
		} {
			setRequired(t)
			t.Setenv(tt.key, tt.value)
			_, err := Load()
			if err == nil {
				t.Errorf("Load() with %s=%q expected error, got nil", tt.key, tt.value)
				continue
			}
			if !strings.Contains(err.Error(), tt.key) || !strings.Contains(err.Error(), tt.value) {
				t.Errorf("error %q does not name %s and %q", err, tt.key, tt.value)
			}
		}
	})

	t.Run("all problems are reported in one error", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("RESTIC_REPOSITORY", "/repo")
		t.Setenv("RDB_EXCLUDE_BIND_MOUNTS", "banana")
		t.Setenv("RESTIC_KEEP_DAILY", "30d")
		t.Setenv("RDB_CRON_SCHEDULE", "daily")
		t.Setenv("TZ", "Mars/Olympus_Mons")

		_, err := Load()
		if err == nil {
			t.Fatal("Load() expected error, got nil")
		}
		for _, key := range []string{
			"RESTIC_PASSWORD", "RDB_EXCLUDE_BIND_MOUNTS", "RESTIC_KEEP_DAILY", "RDB_CRON_SCHEDULE", "TZ",
		} {
			if !strings.Contains(err.Error(), key) {
				t.Errorf("error %q does not mention %s", err, key)
			}
		}
	})
}
