# rdb — restic-docker-backup

Automated [restic](https://restic.net) backups for Docker Compose environments. Discovers containers via Docker labels and backs up named volumes and database dumps (PostgreSQL, MySQL, MariaDB) on a cron schedule.

## Quick start

```yaml
# docker-compose.yml
services:
  rdb:
    image: ghcr.io/scootec/rdb:latest
    stop_grace_period: 8m # lets a running backup finish, see "Scheduler lifecycle"
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock:ro
      - /var/lib/docker/volumes:/var/lib/docker/volumes:ro
    environment:
      RESTIC_REPOSITORY: s3:s3.amazonaws.com/my-bucket/backups
      RESTIC_PASSWORD: a-strong-password
      AWS_ACCESS_KEY_ID: ...
      AWS_SECRET_ACCESS_KEY: ...

  postgres:
    image: postgres:18
    labels:
      rdb.postgres: "true"
    environment:
      POSTGRES_USER: app
      POSTGRES_PASSWORD: secret

  app:
    image: myapp
    labels:
      rdb.volumes: "true"
    volumes:
      - app-data:/data

volumes:
  app-data:
```

rdb initialises the repository on first run, backs up on the configured schedule (default: 02:00 daily), applies the retention policy after each backup cycle, and prunes + checks the repository weekly (default: 04:00 Sunday). See [Retention and maintenance](#retention-and-maintenance).

## Container labels

| Label | Values | Description |
|---|---|---|
| `rdb.volumes` | `true` | Back up this container's named volumes |
| `rdb.volumes.include` | comma-separated paths | Only back up these mount destinations |
| `rdb.volumes.exclude` | comma-separated paths | Skip these mount destinations |
| `rdb.volumes.stop-during-backup` | `true` | Stop the container while backing up (for crash-consistency) |
| `rdb.postgres` | `true` | Dump all PostgreSQL databases (`pg_dumpall`) |
| `rdb.mysql` | `true` | Dump all MySQL databases (`mysqldump --all-databases`) |
| `rdb.mariadb` | `true` | Dump all MariaDB databases (`mariadb-dump --all-databases`) |
| `rdb.pre-backup` | shell command | Run this command inside the container before backing it up (see [Pre- and post-backup scripts](#pre--and-post-backup-scripts)) |
| `rdb.pre-backup.timeout` | Go duration | Time limit for the pre-backup script (default `15m`) |
| `rdb.post-backup` | shell command | Run this command inside the container after backing it up |
| `rdb.post-backup.timeout` | Go duration | Time limit for the post-backup script (default `15m`) |

Boolean labels accept `true`/`false`, `yes`/`no`, `on`/`off` and `1`/`0`. Include and exclude paths are case-sensitive; a trailing slash is ignored. To leave a container out on purpose, set its backup labels to `false`.

Mistakes fail the container's backup instead of being ignored: an unknown `rdb.*` label, an unrecognised boolean, labels that enable nothing, an `rdb.volumes.include` entry where nothing is mounted, or `rdb.volumes` with no mount left to back up. Whatever is validly configured is still backed up. `rdb status` shows these problems without running a backup.

## Environment variables

| Variable | Default | Description |
|---|---|---|
| `RESTIC_REPOSITORY` | **required** | Restic repository URL |
| `RESTIC_PASSWORD` | **required** | Repository encryption password |
| `RDB_CRON_SCHEDULE` | `0 2 * * *` | Backup schedule (5-field cron) |
| `RDB_MAINTENANCE_CRON` | `0 4 * * 0` | Prune + check schedule (5-field cron). Empty or `off` disables scheduled maintenance |
| `TZ` | system zone (UTC in the image) | IANA time zone the cron schedules run in, e.g. `Australia/Sydney` (see [Time zone](#time-zone)) |
| `RDB_BACKUP_TIMEOUT` | `2h` | Maximum duration of a single scheduled backup run (Go duration). A run that exceeds it is aborted so a hung dump cannot block future backups. `0` disables the limit |
| `RDB_MAINTENANCE_TIMEOUT` | `12h` | Maximum duration of a single scheduled maintenance run (prune + check, Go duration). Prune and check of a large remote repository can take hours, so this is separate from and longer than the backup timeout. `0` disables the limit |
| `RDB_SHUTDOWN_TIMEOUT` | `5m` | On SIGTERM/SIGINT, how long an in-flight run may keep going before it is aborted (Go duration, see [Scheduler lifecycle](#scheduler-lifecycle)). `0` aborts it immediately |
| `RDB_RESTIC_HOSTNAME` | `rdb` | Stable hostname recorded on snapshots (see [Retention and maintenance](#retention-and-maintenance)) |
| `RDB_LOG_LEVEL` | `info` | Log level: `trace`, `debug`, `info`, `warn`, `error`, `fatal`, `panic` or `disabled` |
| `RDB_EXCLUDE_BIND_MOUNTS` | `false` | Skip host bind mounts during volume backup |
| `RDB_SKIP_INIT` | `false` | Skip automatic repository initialisation |
| `RESTIC_KEEP_DAILY` | `7` | Daily snapshots to keep |
| `RESTIC_KEEP_WEEKLY` | `4` | Weekly snapshots to keep |
| `RESTIC_KEEP_MONTHLY` | `12` | Monthly snapshots to keep |
| `RESTIC_KEEP_YEARLY` | `3` | Yearly snapshots to keep |
| `RESTIC_KEEP_LAST` | `0` (off) | Keep the last N snapshots regardless of date |
| `RESTIC_KEEP_HOURLY` | `0` (off) | Hourly snapshots to keep |
| `RESTIC_KEEP_WITHIN` | `` (off) | Keep all snapshots within a duration (e.g. `2w3d`, `1y`) |
| `RDB_HEALTHCHECK_URL` | `` (off) | Ping URL notified after each backup run (see [Health monitoring](#health-monitoring)) |
| `RDB_MAINTENANCE_HEALTHCHECK_URL` | `` (off) | Ping URL notified after each maintenance run |
| `RDB_STATE_FILE` | `/tmp/rdb-status` | Where the last-run state for `rdb health` is written |
| `RDB_HEALTH_GRACE` | `1h` | How far past its scheduled time a run may be before `rdb health` reports it overdue (Go duration, e.g. `90m`) |

All backend credentials recognised by restic (`AWS_*`, `B2_*`, `AZURE_*`, `GOOGLE_*`, etc.) are passed through automatically.

### Invalid values

rdb refuses to start when a setting is invalid, rather than ignoring it and using the default. The error lists every invalid variable with its value and what is accepted. This applies to all commands, including `rdb health` and `rdb restore`. An unset or empty variable uses its default, except that an empty `RDB_MAINTENANCE_CRON` disables maintenance and an empty `TZ` means UTC.

- **Booleans** accept `true`/`false`, `yes`/`no`, `on`/`off` and `1`/`0`, in any case.
- **Durations** (the timeouts and `RDB_HEALTH_GRACE`) need a unit, such as `90s`, `45m` or `2h`, and cannot be negative. `0` needs no unit.
- **`RESTIC_KEEP_*` counts** are whole numbers, so `30d` is an error. `RESTIC_KEEP_DAILY`, `_WEEKLY`, `_MONTHLY` and `_YEARLY` cannot be negative; for `RESTIC_KEEP_LAST` and `RESTIC_KEEP_HOURLY`, `0` or less means off.
- **Schedules** are 5-field cron expressions, optionally prefixed with `CRON_TZ=<zone>`, or shorthands such as `@daily`.

`RESTIC_KEEP_WITHIN`, the ping URLs and the repository settings are not checked at startup; a mistake there shows up when they are first used.

## Retention and maintenance

With the default `rdb run` deployment:

| What | When | Purpose |
|---|---|---|
| `restic backup` | `RDB_CRON_SCHEDULE` (default 02:00 daily) | Back up volumes and database dumps |
| `restic forget` | after each scheduled backup cycle, even if some containers failed | Apply the `RESTIC_KEEP_*` retention policy |
| `restic prune` + `restic check` | `RDB_MAINTENANCE_CRON` (default 04:00 Sunday) | Reclaim space from forgotten snapshots and verify repository integrity |

Backup and maintenance never run concurrently — restic maintenance takes exclusive repository locks, so if one job's tick fires while the other is still running, that tick is skipped and logged.

Set `RDB_MAINTENANCE_CRON` to an empty string or `off` to disable scheduled prune + check. `forget` alone only unlinks snapshots; without a periodic `prune` (scheduled or via manual `rdb maintenance`) the repository does not shrink.

Notes on how retention is applied:

- `forget` only considers snapshots tagged `rdb`, so foreign snapshots in a shared repository are never touched.
- Snapshots are grouped with `--group-by paths,tags` instead of restic's default `(hostname, paths)`. The container's hostname changes on every recreation, which would fragment retention groups and keep old groups' snapshots forever.
- Backups record a stable hostname (`RDB_RESTIC_HOSTNAME`, default `rdb`) so restic's parent-snapshot selection keeps volume backups incremental across container recreations.
- If some files of a volume cannot be read, the backup fails, and the snapshot of the remaining files is tagged `incomplete`. Retention treats these snapshots as a separate group, so they never push out complete ones. `rdb snapshots` shows them in the `State` column, and the error and the log name the files.

`rdb maintenance` runs forget + prune + check once, immediately, regardless of these schedules.

Retention also runs when some containers failed to back up, so one stopped container does not stop cleanup for the others; the run is still reported as failed. The policy counts existing snapshots, not calendar days, so a container that is not being backed up keeps the snapshots the policy already retains. Retention is skipped when the run was cancelled or timed out. A manual `rdb backup` never applies retention.

### Stale locks

A restic process that is killed leaves a lock in the repository. Before each backup, maintenance run and restore, rdb runs `restic unlock`, which removes only locks restic considers stale: older than 30 minutes, or left by a dead process on the same hostname. Recreating the container changes its hostname, so a lock left by the old container can block retention and maintenance for up to 30 minutes. If you are certain nothing else is using the repository, `docker exec rdb restic unlock --remove-all` clears it immediately. Commands that find the repository locked wait up to 2 minutes before failing.

If several machines or containers use the same repository, each needs its own container hostname: do not set the same `hostname:` for them, and do not run rdb with `network_mode: host`. Restic takes a lock from its own hostname as stale when it cannot see the process that holds it, so rdb could remove a lock that is still in use. `RDB_RESTIC_HOSTNAME` has no influence on locks.

## Time zone

Schedules are evaluated in the zone named by the standard `TZ` variable, so `0 2 * * *` with `TZ=Europe/London` runs at 02:00 London time and follows daylight-saving changes. Without `TZ` the container's zone applies, which is UTC in the published image.

```yaml
environment:
  TZ: Europe/London
  RDB_CRON_SCHEDULE: "0 2 * * *"
```

The time zone database is built into the binary, so any IANA name works without extra packages. An unknown name stops rdb at startup instead of silently falling back to UTC. `TZ` also applies to `rdb health`'s overdue check, the times shown by `rdb snapshots` and log timestamps, and is passed through to restic.

To run a single job in a different zone, prefix its schedule with `CRON_TZ=`, e.g. `RDB_MAINTENANCE_CRON="CRON_TZ=America/New_York 0 4 * * 0"`.

Avoid scheduling jobs inside the daylight-saving transition window (typically 01:00–03:00 local): a time skipped when clocks go forward does not run that day, and a time repeated when clocks go back runs twice.

## Scheduler lifecycle

Three guards keep the scheduler predictable under long or hung runs:

- **No overlap.** A run that outlasts its schedule interval (large volume, slow remote, restic waiting on a lock) never overlaps the next tick — the tick is skipped and logged instead. This applies both to a job overlapping itself and to backup vs. maintenance.
- **Run timeout.** Each scheduled backup run is bounded by `RDB_BACKUP_TIMEOUT` (default `2h`), and each maintenance run by `RDB_MAINTENANCE_TIMEOUT` (default `12h`). When it expires the run's context is cancelled: hung database dumps are unblocked by closing the Docker connection, restic receives SIGINT (so it releases its repository locks) and is killed if it ignores it. When a dump fails or is cut off, restic is stopped before it commits a snapshot. If a snapshot was committed all the same, it is deleted, or tagged `partial` if deletion fails. Without a timeout, a dump hung on a locked table plus overlap protection would silently stop all future backups.
- **Graceful shutdown.** On SIGTERM/SIGINT (e.g. `docker compose down` or an image upgrade) the scheduler stops firing new ticks and waits up to `RDB_SHUTDOWN_TIMEOUT` (default `5m`) for an in-flight run to finish, so restic is not killed mid-backup. If the run is still going after the grace period — or a second signal arrives — it is aborted as above and rdb exits. An aborted run gets up to 2½ minutes to clean up, which includes starting a container again that was stopped for its volume backup, and running its post-backup script. A script that takes longer than that is cut off. Give the container a `stop_grace_period` that covers both, about 3 minutes more than `RDB_SHUTDOWN_TIMEOUT`, otherwise Docker sends SIGKILL first and can leave that container down. Docker only waits this long when a run is in progress:

```yaml
services:
  rdb:
    image: ghcr.io/scootec/rdb:latest
    stop_grace_period: 8m
```

## Health monitoring

Backup systems fail silently: a crashed scheduler or a misconfigured credential produces no output at all. rdb offers two independent signals, and success is reported as explicitly as failure — "no news" is distinguishable from "notifier is broken".

A backup run also counts as failed when it would otherwise back up less than you expect: when no containers with rdb labels are found at all (wrong Docker socket, labels lost when a stack was recreated), or when a labelled container is not running (exited, restarting, paused) and so could not be backed up. Remove a retired container (`docker rm`) rather than leaving it stopped, or its labels keep failing the run. Containers created by `docker compose run` are ignored.

The error starts with the number of containers that failed, followed by each one's cause, shortened to about 3000 characters. The log has the full errors. A container that could not be started again after its volume backup also fails the run.

### Webhook pings (healthchecks.io compatible)

Set `RDB_HEALTHCHECK_URL` to a check's ping URL and rdb notifies it after every backup run — scheduled or manual:

- **Success**: HTTP `GET` to the URL.
- **Failure**: HTTP `POST` to the URL with `/fail` appended to its path (any query, such as `?create=1`, is kept) with the error summary as the request body, so the alert shows *what* failed.

This works with [healthchecks.io](https://healthchecks.io) hosted checks and with self-hosted Healthchecks instances alike — the URL is used as-is, so any scheme, host, port, and ping-path prefix works, including plain HTTP on a private network:

```yaml
environment:
  # hosted
  RDB_HEALTHCHECK_URL: https://hc-ping.com/<uuid>
  # or self-hosted
  RDB_HEALTHCHECK_URL: http://healthchecks.internal:8000/ping/<uuid>
```

On the check, set the expected period to match `RDB_CRON_SCHEDULE` (or paste the cron expression into the check's schedule) so a run that never reports is also caught. Because maintenance runs on its own schedule, it gets its own check: set `RDB_MAINTENANCE_HEALTHCHECK_URL` to a second check's URL. Using one URL for both would let a successful maintenance run mask a failing backup.

Pings use a 10-second timeout and never affect the run itself — an unreachable notifier is logged and the backup proceeds.

### Docker HEALTHCHECK and `rdb health`

After every run, rdb writes the outcome (timestamp, ok/fail, error) to a state file (`RDB_STATE_FILE`, default `/tmp/rdb-status`). `rdb health` reads it and exits non-zero when:

- the last backup or maintenance run failed, or
- a run is overdue — more than `RDB_HEALTH_GRACE` (default `1h`) past the next time its cron schedule said it should have run, including jobs that never ran at all after scheduler start.

The grace period must cover the run's own duration (state is written when a run finishes), so raise `RDB_HEALTH_GRACE` if your backups take longer than an hour.

The image declares `HEALTHCHECK` using `rdb health`, so `docker ps` shows the container as `unhealthy` when backups are failing or missing, with the reason in `docker inspect --format '{{json .State.Health}}'`. No configuration is needed; it works out of the box with the default schedule.

## Database credentials

rdb reads credentials from the target container's environment variables — no separate configuration needed.

| Database | Variables read |
|---|---|
| PostgreSQL | `POSTGRES_USER`, `POSTGRES_PASSWORD` |
| MySQL | `MYSQL_ROOT_PASSWORD` (preferred), or `MYSQL_USER` + `MYSQL_PASSWORD` |
| MariaDB | `MARIADB_ROOT_PASSWORD` (preferred), or `MARIADB_USER` + `MARIADB_PASSWORD` |

For MariaDB root, rdb tries the root password first and falls back to logging in without a password (unix-socket authentication, or a local root account without a password) if the server rejects it. Both the official image and the LinuxServer image therefore work.

Dumps are stored in restic as `/databases/<project>/<service>/<type>/all_databases.sql`, where `<type>` is `postgres`, `mysql` or `mariadb`.

## Volume backup

Named volumes are accessed via `/var/lib/docker/volumes` mounted read-only into the rdb container. The rdb container must have this mount:

```yaml
volumes:
  - /var/lib/docker/volumes:/var/lib/docker/volumes:ro
```

Volumes are stored in restic under their host path. Bind mounts are included by default; set `RDB_EXCLUDE_BIND_MOUNTS=true` to skip them.

## Pre- and post-backup scripts

Some applications provide their own backup command that produces a consistent, restorable
export — for example [BookStack's system CLI](https://www.bookstackapp.com/docs/admin/system-cli/).
The `rdb.pre-backup` label runs such a command inside the container before its volumes and
databases are backed up, so you can generate the export and then back up just the directory
it lands in:

```yaml
services:
  bookstack:
    image: lscr.io/linuxserver/bookstack:latest
    volumes:
      - bookstack-backups:/backups
    labels:
      rdb.volumes: "true"
      rdb.volumes.include: /backups
      rdb.pre-backup: "cd /app/www && ./bookstack-system-cli backup /backups/bookstack.zip"
      rdb.post-backup: "rm -f /backups/bookstack.zip"

volumes:
  bookstack-backups:
```

How the scripts behave:

- **Execution.** The command runs inside the labelled container via `sh -c`, as the
  container's default user (the image must have `sh`). To run as another user, wrap the
  command yourself, e.g. `su -s /bin/sh www-data -c '...'`.
- **Ordering.** The pre-backup script runs before everything else for that container —
  before database dumps and volume backups, and before `rdb.volumes.stop-during-backup`
  stops it. Database dumps run before the volume backup, so a container that is stopped
  for its volume backup is dumped while it is still up. A failed dump or volume does
  not keep the container's other backups from running. The post-backup script runs after
  all of the container's backups (and after a stopped container has been restarted).
- **Failure.** A pre-backup script that exits non-zero **fails the container's backup and
  skips it** — backing up a stale export would silently masquerade as a good backup. A
  failing post-backup script also marks the run failed. Failures are reported through the
  usual channels (exit status, health state, webhook pings) with the script's stderr in the
  error.
- **Cleanup semantics.** The post-backup script is a `finally` block: it runs even when the
  pre-backup script or the backups failed, and even when the run was cancelled or timed
  out, so export artifacts don't accumulate. Both scripts require a running container —
  they cannot run against a stopped one.
- **Timeouts.** Each script is bounded by its `.timeout` label (default `15m`), so a hung
  export cannot eat the whole run's `RDB_BACKUP_TIMEOUT` budget.

## CLI commands

```
rdb run          Start the cron scheduler: backups, retention, and maintenance (default container entrypoint)
rdb backup       Run a backup immediately
rdb status       Show discovered containers and their backup config
rdb snapshots    List restic snapshots
rdb restore      Restore a snapshot (see below)
rdb maintenance  Run forget + prune + check immediately
rdb health       Exit non-zero if the last run failed or is overdue (used by the image's HEALTHCHECK)
rdb help         Show usage
```

## Restoring from backup

### Requirements

For restore to work, the rdb container needs **write access** to the paths it will restore to. If you only need backups, read-only mounts are sufficient — but for restore you must mount the data directories read-write:

```yaml
services:
  rdb:
    image: ghcr.io/scootec/rdb:latest
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock:ro
      - /var/lib/docker/volumes:/var/lib/docker/volumes      # read-write for restore
      - /home/user/containers:/home/user/containers           # read-write for restore
```

Volume restore writes files back to their original absolute paths inside the rdb container, restricted to the paths recorded in the snapshot (`restic restore --include`), and verifies the restored files against the repository (`--verify`). Files inside those paths that are not in the snapshot — created after the backup was taken — are deleted (`--delete`), so each volume ends up exactly as it was backed up; nothing outside the snapshot's paths is touched. If the host path isn't mounted (or is mounted read-only), the restore will fail.

### Listing snapshots

Use `rdb snapshots` to list all snapshots with their IDs, types, and metadata:

```
ID      Time              Type      Project  Service  Path                                            State
abc123  2026-03-28 02:00  postgres  myapp    db       /databases/myapp/db/postgres/all_databases.sql
def456  2026-03-28 02:00  volume    myapp    app      /var/lib/docker/volumes/myapp_app-data/_data
0a1b2c  2026-03-28 02:00  volume    myapp    files    /var/lib/docker/volumes/myapp_files/_data       incomplete
```

### Recommended restore order

1. Start only the database containers and rdb:
   ```sh
   docker compose up -d rdb postgres
   ```

2. Restore the database (the DB container must be running to accept the import):
   ```sh
   docker exec rdb rdb restore <db-snapshot-id>
   ```
   Make sure no applications are connected to the database during the restore — PostgreSQL refuses to drop a database with active connections, which aborts the restore.

3. Restore volumes (with app containers stopped so nothing writes to the data directories):
   ```sh
   docker exec rdb rdb restore <volume-snapshot-id>
   ```

4. Start the rest of the stack:
   ```sh
   docker compose up -d
   ```

rdb automatically detects the snapshot type (volume, PostgreSQL, MySQL, MariaDB) from tags and locates the target container by its Compose project and service labels.

### What a database restore does

Database dumps are created with clean/drop statements (`pg_dumpall --clean --if-exists` for PostgreSQL, `--add-drop-table` for MySQL/MariaDB), so a restore does not require an empty server:

- Every database, role, and table **present in the backup** is dropped and recreated, so those objects end up exactly in the backup state — no "already exists" or duplicate-key errors.
- Objects created **after** the backup was taken (extra databases, roles, or tables that are not in the backup) are **not** removed. If you need a target that exactly matches the backup, restore into a fresh database container.
- For PostgreSQL, statements affecting the role the restore connects as (`POSTGRES_USER`) are skipped — that role always already exists in the target, and PostgreSQL would reject dropping it. Its attributes are still applied via `ALTER ROLE`.
- For MySQL and MariaDB, a restore as root ends with `FLUSH PRIVILEGES`, so restored accounts work straight away without restarting the server.

The import fails loudly on the first unexpected SQL error instead of continuing with partial data.

Snapshots taken with older rdb versions (before clean/drop statements were added) still restore into a **fresh** database container, but restoring them into a non-empty server will fail on the first "already exists" error.

### Volume restore safety

Restoring under a running application or database corrupts data. Before restoring a volume, rdb looks for every running, paused or restarting container that mounts it, or a path overlapping it, whatever its labels. If there are any, the restore is refused and names them, unless you pass one of:

```sh
# Stop all of those containers, restore, then start them again
docker exec rdb rdb restore <volume-snapshot-id> --stop

# Restore anyway while they keep running (dangerous)
docker exec rdb rdb restore <volume-snapshot-id> --force
```

If no running container uses the volume (the normal disaster-recovery case), the restore proceeds without any flags. With `--stop`:

- If one container cannot be stopped, those already stopped are started again and nothing is restored.
- A container that cannot be started again makes the command fail, even if the restore itself succeeded.
- A paused container is running, not paused, afterwards.
- Containers started with `--rm` are refused, because Docker deletes them when they stop.

Read-only mounts do not count, nor do mounts of the whole host or of all Docker volumes, as used by management tools. A volume backed by a host directory (`driver_opts` with `o: bind`) and a bind mount of that directory count as the same files. rdb does not count itself; if it shares a network with another container (`network_mode: service:...`) and cannot tell which of the two it is, `--stop` refuses to stop either. `--force` also proceeds when Docker cannot be asked which containers are running.

An `incomplete` snapshot can be restored, with a warning. Files that are not in it are left in place instead of being deleted, because they may only be missing from the snapshot.

### Dump to file

Extract a database SQL dump to a file instead of importing it:

```sh
docker exec rdb rdb restore <snapshot-id> --output /tmp/dump.sql
```

## Supported repositories

Any restic backend works: local path, SFTP, S3, Backblaze B2, Azure, Google Cloud Storage, rclone, and more. See the [restic documentation](https://restic.readthedocs.io/en/latest/030_preparing_a_new_repo.html) for backend-specific setup.

## Releasing

Releases are fully automated via [semantic-release](https://semantic-release.gitbook.io). Push commits to `main` using [Conventional Commits](https://www.conventionalcommits.org) and the pipeline handles everything else.

| Commit type | Version bump |
|-------------|--------------|
| `feat:` | minor — e.g. `1.2.0 → 1.3.0` |
| `fix:`, `perf:` | patch — e.g. `1.2.0 → 1.2.1` |
| `feat!:` or `BREAKING CHANGE:` footer | major — e.g. `1.2.0 → 2.0.0` |
| `docs:`, `chore:`, `refactor:`, `ci:`, `test:` | no release |

When a release is warranted, the pipeline automatically:

1. Determines the next version from commit history
2. Creates and pushes a `vX.Y.Z` git tag
3. Publishes a GitHub Release with auto-generated notes
4. Builds multi-platform Docker images (`linux/amd64`, `linux/arm64`) and pushes them to GHCR

The following GHCR image tags are produced on each release:

| Tag | Example |
|-----|---------|
| Full version | `ghcr.io/scootec/rdb:1.2.3` |
| Major.minor | `ghcr.io/scootec/rdb:1.2` |
| `latest` | `ghcr.io/scootec/rdb:latest` |

No manual tagging is needed. See [CLAUDE.md](CLAUDE.md) for commit message guidelines.

## Building from source

```sh
go build -o rdb ./cmd/rdb
```

Requires Go 1.27+ and a `restic` binary on `PATH`.
