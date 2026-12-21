package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/scootec/rdb/internal/config"
	"github.com/scootec/rdb/internal/docker"
)

// with returns a container with the given configuration.
func with(name string, cfg docker.BackupConfig, m ...string) docker.ContainerInfo {
	ctr := docker.ContainerInfo{ID: name, Name: name, BackupConfig: cfg}
	for _, volume := range m {
		ctr.Mounts = append(ctr.Mounts, mountPoint("volume", volume, "", "/"+volume))
	}
	return ctr
}

func volumePath(name string) string { return "/var/lib/docker/volumes/" + name + "/_data" }

func TestRunReportsMissingTargets(t *testing.T) {
	good := with("app", docker.BackupConfig{PostgresEnabled: true})
	optedOut := with("cache", docker.BackupConfig{OptedOut: true})
	tests := []struct {
		name    string
		inv     docker.Inventory
		want    []string
		backups int
	}{
		{"all targets running", docker.Inventory{Running: []docker.ContainerInfo{good}}, nil, 1},
		{"nothing discovered", docker.Inventory{}, []string{"no containers with rdb labels found"}, 0},
		{"stopped target alongside running ones",
			docker.Inventory{Running: []docker.ContainerInfo{good}, Idle: []docker.IdleContainer{{Name: "myapp-db-1", State: "exited"}}},
			[]string{"1 container backup(s) failed", "myapp-db-1 has rdb labels but is exited"}, 1},
		{"only stopped targets",
			docker.Inventory{Idle: []docker.IdleContainer{{Name: "a", State: "exited"}, {Name: "b", State: "restarting"}}},
			[]string{"2 container backup(s) failed", "a has rdb labels but is exited", "b has rdb labels but is restarting"}, 0},
		{"opted out containers are skipped quietly",
			docker.Inventory{Running: []docker.ContainerInfo{good, optedOut}, Idle: []docker.IdleContainer{{Name: "old", State: "exited", OptedOut: true}}},
			nil, 1},
		{"everything opted out", docker.Inventory{Running: []docker.ContainerInfo{optedOut}}, nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dc, rc := newHost(tt.inv.Running...)
			dc.inventory = tt.inv
			checkError(t, run(context.Background(), dc, rc), tt.want...)
			if len(rc.tags) != tt.backups {
				t.Errorf("%d backups made, want %d", len(rc.tags), tt.backups)
			}
		})
	}
}

func TestRunAndStatusReportDiscoveryFailure(t *testing.T) {
	dc, rc := newHost()
	dc.inventoryErr = errors.New("cannot connect to the Docker daemon")

	checkError(t, run(context.Background(), dc, rc), "discovering containers", "cannot connect")
	checkError(t, New(&config.Config{}, dc, rc).Status(context.Background()), "discovering containers", "cannot connect")
}

func TestRunFailsOnLabelProblemsButMakesValidBackups(t *testing.T) {
	dc, rc := newHost(with("app", docker.BackupConfig{
		MySQLEnabled:  true,
		LabelProblems: []string{"unknown label rdb.postgress"},
		PreBackupCmd:  "make-export",
	}))
	checkError(t, run(context.Background(), dc, rc), "1 container backup(s) failed", "container app", "rdb.postgress")
	checkEvents(t, dc, "script make-export", "backup mysql")
}

func TestStatusShowsProblems(t *testing.T) {
	var out bytes.Buffer
	old, level := log.Logger, zerolog.GlobalLevel()
	t.Cleanup(func() { log.Logger = old; zerolog.SetGlobalLevel(level) })
	log.Logger = zerolog.New(&out)

	dc, rc := newHost(
		with("app", docker.BackupConfig{VolumesEnabled: true, VolumesInclude: []string{"/typo"}}, "data"),
		with("db", docker.BackupConfig{LabelProblems: []string{"unknown label rdb.postgress"}}),
	)
	dc.inventory.Idle = []docker.IdleContainer{{Name: "stopped", State: "exited"}, {Name: "retired", State: "exited", OptedOut: true}}
	checkError(t, New(&config.Config{}, dc, rc).Status(context.Background()))
	for _, want := range []string{"/typo", "rdb.postgress", "stopped"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status does not mention %s:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "retired") {
		t.Errorf("status complains about an opted out container:\n%s", out.String())
	}
	checkEvents(t, dc)
}

func TestRunContinuesAfterFailures(t *testing.T) {
	dc, rc := newHost(
		with("a", docker.BackupConfig{PostgresEnabled: true, MySQLEnabled: true, VolumesEnabled: true}, "one", "two"),
		with("b", docker.BackupConfig{MariaDBEnabled: true}),
	)
	dumpErr, volumeErr := errors.New("exit status 1"), errors.New("exit status 3")
	rc.fail = map[string]error{"postgres": dumpErr, volumePath("one"): volumeErr}

	err := run(context.Background(), dc, rc)
	checkError(t, err, "1 container backup(s) failed", "postgres", "exit status 1", "volume /one on a", "exit status 3")
	if !errors.Is(err, dumpErr) || !errors.Is(err, volumeErr) {
		t.Errorf("error %q does not wrap both causes", err)
	}
	checkEvents(t, dc, "backup postgres", "backup mysql", "backup "+volumePath("one"), "backup "+volumePath("two"), "backup mariadb")
}

func TestRunStopsWhenCancelled(t *testing.T) {
	all := docker.BackupConfig{PostgresEnabled: true, MySQLEnabled: true, VolumesEnabled: true}
	tests := []struct {
		during string // the backup in which the run is cancelled
		want   []string
	}{
		{"postgres", []string{"mysql dump of container a", "container b was not backed up"}},
		{"mysql", []string{"volumes of container a", "container b was not backed up"}},
		{volumePath("one"), []string{"volume /two of container a", "container b was not backed up"}},
	}
	for _, tt := range tests {
		t.Run(tt.during, func(t *testing.T) {
			dc, rc := newHost(with("a", all, "one", "two"), with("b", all, "one"))
			ctx, cancel := context.WithCancel(context.Background())
			rc.during = map[string]func(){tt.during: cancel}

			err := run(ctx, dc, rc)
			checkError(t, err, append(tt.want, "2 container backup(s) failed")...)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("Run() error = %v, want context.Canceled", err)
			}
			if events := dc.Events(); events[len(events)-1] != "backup "+tt.during {
				t.Errorf("events = %q, want nothing after the cancellation", events)
			}
		})
	}
}

// A failure before the cancellation is still reported.
func TestRunReportsEarlierFailuresWhenCancelled(t *testing.T) {
	dc, rc := newHost(
		with("a", docker.BackupConfig{PostgresEnabled: true}),
		with("b", docker.BackupConfig{MySQLEnabled: true}),
		with("c", docker.BackupConfig{MariaDBEnabled: true}),
	)
	ctx, cancel := context.WithCancel(context.Background())
	rc.fail = map[string]error{"postgres": errors.New("exit status 1")}
	rc.during = map[string]func(){"mysql": cancel}
	checkError(t, run(ctx, dc, rc), "2 container backup(s) failed", "a/postgres", "exit status 1", "container c was not backed up")
}

func TestRunDumpsBeforeVolumes(t *testing.T) {
	// A container may be stopped for its volume backup; its databases must
	// be dumped while it is still up, not right after it restarts.
	dc, rc := newHost(with("app", docker.BackupConfig{
		VolumesEnabled: true, VolumeStopDuringBackup: true,
		PostgresEnabled: true, MySQLEnabled: true, MariaDBEnabled: true,
		PreBackupCmd: "make-export", PostBackupCmd: "rm-export",
	}, "data"))
	checkError(t, run(context.Background(), dc, rc))
	checkEvents(t, dc,
		"script make-export",
		"backup postgres", "backup mysql", "backup mariadb",
		"stopped app", "backup "+volumePath("data"), "started app",
		"script rm-export")
}

func TestRunSkipsDisabledBackups(t *testing.T) {
	dc, rc := newHost(with("app", docker.BackupConfig{MySQLEnabled: true}, "data"))
	checkError(t, run(context.Background(), dc, rc))
	checkEvents(t, dc, "backup mysql")
}

func TestRunErrorIsBoundedSingleLine(t *testing.T) {
	long := errors.New("first line\n" + strings.Repeat("é", 20000) + "\nFatal: the cause")
	for _, n := range []int{1, 2, 7, 100} {
		var ctrs []docker.ContainerInfo
		for i := range n {
			ctrs = append(ctrs, with(fmt.Sprintf("ctr%d", i), docker.BackupConfig{MySQLEnabled: true}))
		}
		dc, rc := newHost(ctrs...)
		rc.fail = map[string]error{"mysql": long}

		msg := run(context.Background(), dc, rc).Error()
		if !strings.HasPrefix(msg, fmt.Sprintf("%d container backup(s) failed: ", n)) {
			t.Errorf("%d failures: error starts with %.60q", n, msg)
		}
		if len(msg) > maxRunError+100 || strings.Contains(msg, "\n") || !utf8.ValidString(msg) {
			t.Errorf("%d failures: error of %d bytes is too long, has line breaks or is not valid UTF-8", n, len(msg))
		}
		for _, want := range []string{"ctr0/mysql", "first line", "Fatal: the cause"} {
			if !strings.Contains(msg, want) {
				t.Errorf("%d failures: error does not contain %q", n, want)
			}
		}
		if got := strings.Contains(msg, "more, see the log"); got != (n == 100) {
			t.Errorf("%d failures: causes left out = %t", n, got)
		}
	}
}
