package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	// Embed the IANA time zone database so TZ works even in images
	// without /usr/share/zoneinfo.
	_ "time/tzdata"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/scootec/rdb/internal/backup"
	"github.com/scootec/rdb/internal/config"
	"github.com/scootec/rdb/internal/docker"
	"github.com/scootec/rdb/internal/jobs"
	"github.com/scootec/rdb/internal/restic"
	"github.com/scootec/rdb/internal/restore"
	"github.com/scootec/rdb/internal/scheduler"
	"github.com/scootec/rdb/internal/snapshot"
)

func main() {
	// Default pretty console logging until we have config
	log.Logger = log.Output(zerolog.ConsoleWriter{Out: os.Stderr})

	if len(os.Args) < 2 {
		printUsage(os.Stderr)
		os.Exit(1)
	}

	cmd := os.Args[1]

	// Help and unknown commands are settled before the configuration is
	// loaded, so neither needs any.
	switch cmd {
	case "help", "--help", "-h":
		printUsage(os.Stdout)
		return
	}
	run, ok := commands[cmd]
	if !ok {
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", cmd)
		printUsage(os.Stderr)
		os.Exit(1)
	}

	// Only restore takes arguments. Ignoring them elsewhere would turn a
	// request for help such as "rdb backup --help" into a real backup.
	if cmd != "restore" && len(os.Args) > 2 {
		fmt.Fprintf(os.Stderr, "unexpected argument %q: %s takes no arguments\n\n", os.Args[2], cmd)
		printUsage(os.Stderr)
		os.Exit(1)
	}

	// Every command requires a complete, valid configuration.
	cfg, err := config.Load()
	if err != nil {
		log.Fatal().Err(err).Msg("configuration error")
	}
	setupLogging(cfg.LogLevel)

	// "restic unlock" sends SIGHUP to the PID recorded in a lock to see if it
	// is alive. After a container restart that PID can match one of rdb's own
	// threads, and an unhandled SIGHUP would kill rdb.
	signal.Ignore(syscall.SIGHUP)

	run(cfg)
}

// commands maps each command name to its implementation.
var commands = map[string]func(*config.Config){
	"run":         runScheduler,
	"backup":      runBackup,
	"status":      runStatus,
	"snapshots":   runSnapshots,
	"restore":     runRestore,
	"maintenance": runMaintenance,
	"health":      runHealth,
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage: rdb <command>

Commands:
  run          Start the cron scheduler: backups, retention, maintenance (default container entrypoint)
  backup       Run a backup immediately
  status       Show discovered containers and their backup configuration
  snapshots    List restic snapshots
  restore      Restore a snapshot (use 'rdb snapshots' to find IDs)
  maintenance  Run forget + prune + check immediately
  health       Exit non-zero if the last run failed or is overdue (used by Docker HEALTHCHECK)
  help         Show this help`)
}

func setupLogging(level string) {
	l, err := zerolog.ParseLevel(level)
	if err != nil {
		l = zerolog.InfoLevel
	}
	zerolog.SetGlobalLevel(l)
	log.Logger = log.Output(zerolog.ConsoleWriter{Out: os.Stderr})
}

func buildDeps(cfg *config.Config) (*docker.Client, *restic.Runner, *backup.Orchestrator, error) {
	dc, err := docker.New()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("connecting to Docker: %w", err)
	}
	rc := restic.New(cfg.ResticHostname)
	orch := backup.New(cfg, dc, rc)
	return dc, rc, orch, nil
}

func runScheduler(cfg *config.Config) {
	dc, rc, orch, err := buildDeps(cfg)
	if err != nil {
		log.Fatal().Err(err).Send()
	}
	defer dc.Close()

	if !cfg.SkipInit {
		if err := rc.InitRepo(context.Background()); err != nil {
			log.Fatal().Err(err).Msg("failed to initialise restic repository")
		}
	}

	if !cfg.MaintenanceEnabled() {
		log.Warn().Msg("scheduled maintenance disabled (RDB_MAINTENANCE_CRON is empty or 'off') — run 'rdb maintenance' manually to prune and check the repository")
	}

	if err := jobs.MarkPending(cfg, time.Now()); err != nil {
		log.Warn().Err(err).Str("path", cfg.StateFile).Msg("failed to write health state file")
	}

	if err := scheduler.Run(jobs.Scheduled(cfg, orch.Run, rc), scheduler.Options{ShutdownGrace: cfg.ShutdownTimeout, Location: cfg.Location}); err != nil {
		log.Fatal().Err(err).Msg("scheduler error")
	}
}

func runBackup(cfg *config.Config) {
	dc, rc, orch, err := buildDeps(cfg)
	if err != nil {
		log.Fatal().Err(err).Send()
	}
	defer dc.Close()

	// Ctrl-C / SIGTERM cancels the run so hung dumps unblock and the
	// partial-snapshot cleanup still gets a chance to run.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	if err := jobs.RunBackup(ctx, cfg, orch.Run, rc); err != nil {
		log.Fatal().Err(err).Msg("backup failed")
	}
	log.Info().Msg("backup complete")
}

func runStatus(cfg *config.Config) {
	dc, err := docker.New()
	if err != nil {
		log.Fatal().Err(err).Send()
	}
	defer dc.Close()

	rc := restic.New(cfg.ResticHostname)
	orch := backup.New(cfg, dc, rc)

	ctx := context.Background()
	if err := orch.Status(ctx); err != nil {
		log.Fatal().Err(err).Send()
	}
}

func runSnapshots(cfg *config.Config) {
	rc := restic.New(cfg.ResticHostname)
	snaps, err := rc.SnapshotsAll(context.Background())
	if err != nil {
		log.Fatal().Err(err).Msg("failed to list snapshots")
	}

	if len(snaps) == 0 {
		fmt.Println("No snapshots found.")
		return
	}

	printSnapshots(os.Stdout, snaps, cfg.Location)
}

// printSnapshots writes a table of snapshots. State is the last column so that
// the others keep their position, and is empty unless there is something wrong
// with the snapshot.
func printSnapshots(out io.Writer, snaps []restic.Snapshot, loc *time.Location) {
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tTime\tType\tProject\tService\tPath\tState")
	fmt.Fprintln(w, "--\t----\t----\t-------\t-------\t----\t-----")
	for _, snap := range snaps {
		id := snapshot.Parse(snap.Tags)
		snapType := string(id.Kind)
		if snapType == "" {
			snapType = "unknown"
		}
		path := ""
		if len(snap.Paths) > 0 {
			path = snap.Paths[0]
		}
		t, err := time.Parse(time.RFC3339Nano, snap.Time)
		timeStr := snap.Time
		if err == nil {
			timeStr = t.In(loc).Format("2006-01-02 15:04")
		}
		state := ""
		if id.Incomplete {
			state = "incomplete"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", snap.ShortID, timeStr, snapType, id.Project, id.Service, path, state)
	}
	w.Flush()
}

const restoreUsage = "Usage: rdb restore <snapshot-id> [--output <path>] [--stop] [--force]"

func runRestore(cfg *config.Config) {
	opts, err := parseRestoreArgs(os.Args[2:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n%s\n", err, restoreUsage)
		os.Exit(1)
	}

	dc, err := docker.New()
	if err != nil {
		log.Fatal().Err(err).Msg("connecting to Docker")
	}
	defer dc.Close()

	rc := restic.New(cfg.ResticHostname)
	restorer := restore.New(dc, rc)

	// Ctrl-C / SIGTERM cancels the restore instead of killing the process
	// outright, so restic releases its locks and a container stopped via
	// --stop is still restarted.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	// A killed prune leaves an exclusive lock that would block the restore.
	if err := rc.Unlock(ctx); err != nil {
		log.Warn().Err(err).Msg("could not remove stale repository locks")
	}
	if err := restorer.Restore(ctx, opts); err != nil {
		log.Fatal().Err(err).Msg("restore failed")
	}
}

// parseRestoreArgs parses the arguments after "restore". It is strict on
// purpose: a database restore overwrites the live database, so a mistyped or
// unrecognised flag — "--output=dump.sql", "--ouput", a missing path — must
// fail instead of being ignored and falling through to an import.
func parseRestoreArgs(args []string) (restore.Options, error) {
	var opts restore.Options
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--output":
			if i+1 >= len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "-") {
				return restore.Options{}, fmt.Errorf("--output requires a file path")
			}
			opts.OutputPath = args[i+1]
			i++
		case strings.HasPrefix(arg, "--output="):
			opts.OutputPath = strings.TrimPrefix(arg, "--output=")
			if opts.OutputPath == "" {
				return restore.Options{}, fmt.Errorf("--output requires a file path")
			}
		case arg == "--force":
			opts.Force = true
		case arg == "--stop":
			opts.Stop = true
		case strings.HasPrefix(arg, "-"):
			return restore.Options{}, fmt.Errorf("unknown restore option %q", arg)
		case opts.SnapshotID == "":
			opts.SnapshotID = arg
		default:
			return restore.Options{}, fmt.Errorf("unexpected argument %q: restore takes a single snapshot ID", arg)
		}
	}
	if opts.SnapshotID == "" {
		return restore.Options{}, fmt.Errorf("missing snapshot ID")
	}
	return opts, nil
}

func runMaintenance(cfg *config.Config) {
	rc := restic.New(cfg.ResticHostname)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	if err := jobs.RunMaintenance(ctx, cfg, rc); err != nil {
		log.Fatal().Err(err).Msg("maintenance failed")
	}
	log.Info().Msg("maintenance complete")
}

// runHealth backs the Docker HEALTHCHECK: exit 0 when the last runs succeeded
// and are not overdue, exit 1 otherwise.
func runHealth(cfg *config.Config) {
	if err := jobs.CheckHealth(cfg, time.Now()); err != nil {
		fmt.Fprintf(os.Stderr, "unhealthy: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("healthy")
}
