package jobs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/scootec/rdb/internal/config"
	"github.com/scootec/rdb/internal/health"
	"github.com/scootec/rdb/internal/restic"
	"github.com/scootec/rdb/internal/scheduler"
)

// fakeRepo records the operations performed on it, including the backup, and
// fails those listed in errs.
type fakeRepo struct {
	ops    []string
	errs   map[string]error
	policy restic.RetentionPolicy
	// deadline is whether the context of the last operation had one.
	deadline bool
}

func (f *fakeRepo) do(ctx context.Context, op string) error {
	f.ops = append(f.ops, op)
	_, f.deadline = ctx.Deadline()
	return f.errs[op]
}

func (f *fakeRepo) InitRepo(ctx context.Context) error { return f.do(ctx, "init") }
func (f *fakeRepo) Unlock(ctx context.Context) error   { return f.do(ctx, "unlock") }
func (f *fakeRepo) Prune(ctx context.Context) error    { return f.do(ctx, "prune") }
func (f *fakeRepo) Check(ctx context.Context) error    { return f.do(ctx, "check") }
func (f *fakeRepo) backup(ctx context.Context) error   { return f.do(ctx, "backup") }
func (f *fakeRepo) Forget(ctx context.Context, p restic.RetentionPolicy) error {
	f.policy = p
	return f.do(ctx, "forget")
}

// pings records the requests a job's ping URL receives.
type pings struct {
	paths  []string
	bodies []string
}

func pingServer(t *testing.T) (*pings, string) {
	t.Helper()
	p := &pings{}
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		p.paths = append(p.paths, r.URL.Path)
		p.bodies = append(p.bodies, string(body))
	}))
	t.Cleanup(srv.Close)
	return p, srv.URL
}

// testConfig returns a config whose ping URLs are <url>/b for backup and
// <url>/m for maintenance, or unset if url is empty.
func testConfig(t *testing.T, url string) *config.Config {
	t.Helper()
	cfg := &config.Config{
		CronSchedule:       "0 2 * * *",
		MaintenanceCron:    "0 4 * * 0",
		BackupTimeout:      time.Hour,
		MaintenanceTimeout: 12 * time.Hour,
		Location:           time.UTC,
		KeepDaily:          7,
		StateFile:          filepath.Join(t.TempDir(), "state"),
		HealthGrace:        time.Hour,
	}
	if url != "" {
		cfg.HealthcheckURL = url + "/b"
		cfg.MaintenanceHealthcheckURL = url + "/m"
	}
	return cfg
}

func scheduledJob(t *testing.T, cfg *config.Config, repo *fakeRepo, name string) scheduler.Job {
	t.Helper()
	for _, j := range Scheduled(cfg, repo.backup, repo) {
		if j.Name == name {
			return j
		}
	}
	t.Fatalf("no scheduled job %q", name)
	return scheduler.Job{}
}

func TestRuns(t *testing.T) {
	backupErr := errors.New("1 container backup(s) failed")
	otherErr := errors.New("repository trouble")

	tests := []struct {
		name string
		// start is "scheduled backup", "manual backup" and so on.
		start    string
		errs     map[string]error
		skipInit bool
		wantOps  []string
		wantErrs []error
	}{
		{"scheduled backup applies retention", "scheduled backup", nil, false,
			[]string{"unlock", "backup", "forget"}, nil},
		{"scheduled backup applies retention after a partial failure", "scheduled backup",
			map[string]error{"backup": backupErr}, false,
			[]string{"unlock", "backup", "forget"}, []error{backupErr}},
		{"scheduled backup joins backup and forget errors", "scheduled backup",
			map[string]error{"backup": backupErr, "forget": otherErr}, false,
			[]string{"unlock", "backup", "forget"}, []error{backupErr, otherErr}},
		{"scheduled backup fails when only forget fails", "scheduled backup",
			map[string]error{"forget": otherErr}, false,
			[]string{"unlock", "backup", "forget"}, []error{otherErr}},
		{"scheduled backup survives a failed unlock", "scheduled backup",
			map[string]error{"unlock": otherErr}, false,
			[]string{"unlock", "backup", "forget"}, nil},
		{"manual backup does not apply retention", "manual backup", nil, false,
			[]string{"init", "unlock", "backup"}, nil},
		{"manual backup without init", "manual backup",
			map[string]error{"backup": backupErr}, true,
			[]string{"unlock", "backup"}, []error{backupErr}},
		{"scheduled maintenance does not forget", "scheduled maintenance", nil, false,
			[]string{"unlock", "prune", "check"}, nil},
		{"scheduled maintenance stops after a failed prune", "scheduled maintenance",
			map[string]error{"prune": otherErr}, false,
			[]string{"unlock", "prune"}, []error{otherErr}},
		{"manual maintenance also forgets", "manual maintenance", nil, false,
			[]string{"unlock", "forget", "prune", "check"}, nil},
		{"manual maintenance survives a failed unlock", "manual maintenance",
			map[string]error{"unlock": otherErr, "check": backupErr}, false,
			[]string{"unlock", "forget", "prune", "check"}, []error{backupErr}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, url := pingServer(t)
			cfg := testConfig(t, url)
			cfg.SkipInit = tt.skipInit
			repo := &fakeRepo{errs: tt.errs}
			ctx := context.Background()

			how, name, _ := strings.Cut(tt.start, " ")
			var err error
			switch {
			case how == "scheduled":
				err = scheduledJob(t, cfg, repo, name).Fn(ctx)
			case name == "backup":
				err = RunBackup(ctx, cfg, repo.backup, repo)
			default:
				err = RunMaintenance(ctx, cfg, repo)
			}

			if !reflect.DeepEqual(repo.ops, tt.wantOps) {
				t.Errorf("operations = %v, want %v", repo.ops, tt.wantOps)
			}
			if (err != nil) != (len(tt.wantErrs) > 0) {
				t.Errorf("error = %v, want %v", err, tt.wantErrs)
			}
			for _, want := range tt.wantErrs {
				if !errors.Is(err, want) {
					t.Errorf("error = %v, want it to include %q", err, want)
				}
			}
			checkReported(t, cfg, got, name, err)
		})
	}
}

// checkReported verifies that a run which returned runErr was reported once,
// to the state file and to the ping URL of that job only.
func checkReported(t *testing.T, cfg *config.Config, got *pings, name string, runErr error) {
	t.Helper()

	state, err := health.ReadState(cfg.StateFile)
	if err != nil {
		t.Fatalf("ReadState() = %v", err)
	}
	r, ok := state[name]
	if !ok || len(state) != 1 {
		t.Fatalf("state = %v, want only an entry for %s", state, name)
	}
	if r.OK != (runErr == nil) || r.Pending {
		t.Errorf("recorded result = %+v, want outcome of error %v", r, runErr)
	}

	wantPath := "/" + name[:1]
	if runErr != nil {
		wantPath += "/fail"
	}
	if !reflect.DeepEqual(got.paths, []string{wantPath}) {
		t.Fatalf("pings = %v, want one to %s", got.paths, wantPath)
	}
	if runErr != nil && (r.Error == "" || got.bodies[0] == "") {
		t.Errorf("recorded %q and pinged %q, want both to describe %q", r.Error, got.bodies[0], runErr)
	}
}

func TestScheduledBackupSkipsRetentionWhenRunEnded(t *testing.T) {
	backupErr := errors.New("dump aborted")
	tests := []struct {
		name      string
		timeout   time.Duration // zero means the run is cancelled instead
		backupErr error
		want      error
	}{
		{"cancelled", 0, backupErr, context.Canceled},
		{"timed out", 20 * time.Millisecond, backupErr, context.DeadlineExceeded},
		// The backup itself finished, but the run did not do all its work.
		{"timed out as the backup succeeded", 20 * time.Millisecond, nil, context.DeadlineExceeded},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, url := pingServer(t)
			cfg := testConfig(t, url)
			repo := &fakeRepo{}
			ctx, cancel := context.WithCancel(context.Background())
			if tt.timeout > 0 {
				ctx, cancel = context.WithTimeout(context.Background(), tt.timeout)
			}
			defer cancel()

			backup := func(ctx context.Context) error {
				if tt.timeout == 0 {
					cancel()
				}
				<-ctx.Done()
				return tt.backupErr
			}
			err := Scheduled(cfg, backup, repo)[0].Fn(ctx)

			if want := []string{"unlock"}; !reflect.DeepEqual(repo.ops, want) {
				t.Errorf("operations = %v, want %v (no forget)", repo.ops, want)
			}
			if !errors.Is(err, tt.want) {
				t.Errorf("error = %v, want it to include %v", err, tt.want)
			}
			if tt.backupErr != nil && !errors.Is(err, tt.backupErr) {
				t.Errorf("error = %v, want it to include %v", err, tt.backupErr)
			}
			checkReported(t, cfg, got, "backup", err)
		})
	}
}

func TestRunBackupInitFailureIsNotReported(t *testing.T) {
	got, url := pingServer(t)
	cfg := testConfig(t, url)
	initErr := errors.New("wrong password")
	repo := &fakeRepo{errs: map[string]error{"init": initErr}}

	if err := RunBackup(context.Background(), cfg, repo.backup, repo); !errors.Is(err, initErr) {
		t.Errorf("RunBackup() = %v, want %v", err, initErr)
	}
	if want := []string{"init"}; !reflect.DeepEqual(repo.ops, want) {
		t.Errorf("operations = %v, want %v", repo.ops, want)
	}
	if _, err := health.ReadState(cfg.StateFile); err == nil || len(got.paths) != 0 {
		t.Errorf("run was reported (pings %v), want no report", got.paths)
	}
}

func TestManualTimeouts(t *testing.T) {
	cfg := testConfig(t, "")
	repo := &fakeRepo{}

	if err := RunBackup(context.Background(), cfg, repo.backup, repo); err != nil || !repo.deadline {
		t.Errorf("RunBackup() = %v, bounded = %v; want nil, true", err, repo.deadline)
	}
	if err := RunMaintenance(context.Background(), cfg, repo); err != nil || repo.deadline {
		t.Errorf("RunMaintenance() = %v, bounded = %v; want nil, false", err, repo.deadline)
	}
	cfg.BackupTimeout = 0
	if err := RunBackup(context.Background(), cfg, repo.backup, repo); err != nil || repo.deadline {
		t.Errorf("RunBackup() with timeout 0 = %v, bounded = %v; want nil, false", err, repo.deadline)
	}
}

func TestRetentionPolicyComesFromConfig(t *testing.T) {
	cfg := testConfig(t, "")
	cfg.KeepDaily, cfg.KeepWeekly, cfg.KeepMonthly, cfg.KeepYearly = 1, 2, 3, 4
	cfg.KeepLast, cfg.KeepHourly, cfg.KeepWithin = 5, 6, "30d"
	repo := &fakeRepo{}

	if err := RunMaintenance(context.Background(), cfg, repo); err != nil {
		t.Fatal(err)
	}
	want := restic.RetentionPolicy{Daily: 1, Weekly: 2, Monthly: 3, Yearly: 4, Last: 5, Hourly: 6, Within: "30d"}
	if repo.policy != want {
		t.Errorf("policy = %+v, want %+v", repo.policy, want)
	}
}

func TestScheduledSettings(t *testing.T) {
	cfg := testConfig(t, "")
	repo := &fakeRepo{}

	b := scheduledJob(t, cfg, repo, "backup")
	if b.Schedule != cfg.CronSchedule || b.Timeout != cfg.BackupTimeout {
		t.Errorf("backup = %q, %v", b.Schedule, b.Timeout)
	}
	m := scheduledJob(t, cfg, repo, "maintenance")
	if m.Schedule != cfg.MaintenanceCron || m.Timeout != cfg.MaintenanceTimeout {
		t.Errorf("maintenance = %q, %v", m.Schedule, m.Timeout)
	}

	for _, off := range []string{"", "off"} {
		cfg.MaintenanceCron = off
		if jobs := Scheduled(cfg, repo.backup, repo); len(jobs) != 1 || jobs[0].Name != "backup" {
			t.Errorf("MaintenanceCron %q: got %d jobs, want only backup", off, len(jobs))
		}
	}
}

func TestCheckHealth(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name        string
		maintenance string
		after       time.Duration
		want        string // substring of the error; empty means healthy
	}{
		{"nothing due yet", "0 4 * * 0", time.Hour, ""},
		{"backup overdue", "0 4 * * 0", 4 * time.Hour, "backup run overdue"},
		{"maintenance overdue", "0 1 * * *", 2*time.Hour + time.Minute, "maintenance run overdue"},
		{"disabled maintenance is never overdue", "off", 2*time.Hour + time.Minute, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig(t, "")
			cfg.MaintenanceCron = tt.maintenance
			if err := CheckHealth(cfg, start); err == nil || !strings.Contains(err.Error(), "no run state") {
				t.Errorf("CheckHealth() before startup = %v, want missing state", err)
			}
			if err := MarkPending(cfg, start); err != nil {
				t.Fatal(err)
			}
			err := CheckHealth(cfg, start.Add(tt.after))
			if tt.want == "" && err != nil {
				t.Errorf("CheckHealth() = %v, want nil", err)
			}
			if tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("CheckHealth() = %v, want %q", err, tt.want)
			}
		})
	}
}
