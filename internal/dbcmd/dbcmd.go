// Package dbcmd builds database dump and import commands with credential
// selection shared between backup and restore, so the two sides cannot
// diverge in how they authenticate against the same container.
package dbcmd

import "fmt"

// credentials holds the user and password selected from a container's
// environment variables. An empty password means no password is passed to
// the client.
type credentials struct {
	user     string
	password string
}

// postgresCreds selects credentials for the official postgres image.
func postgresCreds(env map[string]string) credentials {
	user := env["POSTGRES_USER"]
	if user == "" {
		user = "postgres"
	}
	return credentials{user: user, password: env["POSTGRES_PASSWORD"]}
}

// mysqlCreds selects credentials for the official mysql image: root with
// MYSQL_ROOT_PASSWORD when set, otherwise MYSQL_USER/MYSQL_PASSWORD.
func mysqlCreds(env map[string]string) credentials {
	if password := env["MYSQL_ROOT_PASSWORD"]; password != "" {
		return credentials{user: "root", password: password}
	}
	return credentials{user: env["MYSQL_USER"], password: env["MYSQL_PASSWORD"]}
}

// mariadbCreds selects credentials for MariaDB images: root with
// MARIADB_ROOT_PASSWORD (or MYSQL_ROOT_PASSWORD) when set, otherwise the
// MARIADB_USER/MYSQL_USER account. The root password is only a candidate:
// some images give local root a passwordless login and refuse it, which
// withRootAuthProbe resolves inside the container.
func mariadbCreds(env map[string]string) credentials {
	password := env["MARIADB_ROOT_PASSWORD"]
	if password == "" {
		password = env["MYSQL_ROOT_PASSWORD"]
	}
	if password != "" {
		return credentials{user: "root", password: password}
	}
	user := env["MARIADB_USER"]
	if user == "" {
		user = env["MYSQL_USER"]
	}
	password = env["MARIADB_PASSWORD"]
	if password == "" {
		password = env["MYSQL_PASSWORD"]
	}
	return credentials{user: user, password: password}
}

// rootAuthProbeScript picks between password and passwordless login for
// MariaDB root, then runs the command given as its positional parameters.
//
// The password (MYSQL_PWD) is dropped only once a passwordless login is
// known to work. If neither login works, the command runs with the password
// so that its own error, about the configured credentials, reaches stderr.
//
// The probes read /dev/null because stdin is the SQL dump on import, and
// discard their output because stdout is the SQL dump on backup. exec
// preserves the command's exit code and stderr.
const rootAuthProbeScript = `probe() { mariadb --user=root --execute='SELECT 1' </dev/null >/dev/null 2>&1; }
if ! probe && (unset MYSQL_PWD; probe); then unset MYSQL_PWD; fi
exec "$@"`

// withRootAuthProbe wraps a mariadb client command so that root logs in with
// the password where the server accepts it (official images) and without one
// where it does not (LinuxServer images, whose local root has no password).
// Commands for other users, or without a password, are returned unchanged.
func withRootAuthProbe(c credentials, cmd []string) []string {
	if c.user != "root" || c.password == "" {
		return cmd
	}
	// The argument after the script is $0; the command starts at $1.
	return append([]string{"sh", "-c", rootAuthProbeScript, "sh"}, cmd...)
}

// pgExtraEnv returns the extra environment for postgres clients, or nil when
// no password is needed.
func pgExtraEnv(c credentials) []string {
	if c.password == "" {
		return nil
	}
	return []string{"PGPASSWORD=" + c.password}
}

// mysqlExtraEnv returns the extra environment for mysql/mariadb clients, or
// nil when no password is needed.
func mysqlExtraEnv(c credentials) []string {
	if c.password == "" {
		return nil
	}
	return []string{"MYSQL_PWD=" + c.password}
}

// DumpCmd returns the dump command and extra environment variables for the
// given database type, selecting credentials from the container's
// environment variables.
func DumpCmd(env map[string]string, dbType string) (cmd []string, extraEnv []string, err error) {
	switch dbType {
	case "postgres":
		c := postgresCreds(env)
		// --clean --if-exists emits guarded DROP statements before each
		// CREATE, so restoring into a non-empty cluster converges to the
		// backup state instead of failing with "already exists" and
		// duplicate-key errors.
		return []string{"pg_dumpall", "--clean", "--if-exists", "-U", c.user}, pgExtraEnv(c), nil

	case "mysql":
		c := mysqlCreds(env)
		cmd = []string{
			"mysqldump",
			"--user=" + c.user,
			"--all-databases",
			"--single-transaction",
			// --quick streams rows to the client one at a time instead of
			// buffering whole result sets in memory, keeping large tables
			// from blowing up the dump process.
			"--quick",
			// Stored procedures/functions and scheduled events are NOT
			// dumped by default — without these flags they are silently
			// lost. --triggers is default-on but explicit for clarity.
			"--routines",
			"--events",
			"--triggers",
			// No --compact: it strips the standard preamble including the
			// /*!40101 SET NAMES */ charset statements, so restoring
			// through a session with a different default charset can
			// corrupt non-ASCII data. The size saving is pointless given
			// restic's deduplication and compression.
			//
			// --add-drop-table (default-on, kept explicit) makes a restore
			// into a non-empty server converge to the backup state.
			// --add-drop-database is not an option: with --all-databases
			// it emits DROP DATABASE for the mysql system schema, which
			// MySQL 8.0+ refuses to drop, aborting the restore.
			//
			// No --force: it would continue past SQL errors and produce a
			// silently incomplete dump that exits 0. A backup must fail
			// loudly instead of archiving whatever subset survived.
			"--add-drop-table",
			// On a server with GTIDs enabled (the default in recent MySQL)
			// the dump would otherwise set GTID_PURGED, which the server
			// it was taken from rejects because it already executed those
			// transactions, aborting an in-place restore. The value only
			// matters for seeding replicas. loose- turns the option into a
			// warning for MariaDB's mysqldump, which does not know it.
			"--loose-set-gtid-purged=OFF",
		}
		return cmd, mysqlExtraEnv(c), nil

	case "mariadb":
		c := mariadbCreds(env)
		cmd = []string{
			"mariadb-dump",
			"--user=" + c.user,
			"--all-databases",
			"--single-transaction",
			// See the mysql case: --quick streams large tables,
			// --routines/--events are not dumped by default, no --compact
			// because it strips the charset preamble, --add-drop-database
			// would drop the mysql system schema (the grant tables)
			// mid-restore, and --force would hide dump errors behind an
			// exit code of 0.
			"--quick",
			"--routines",
			"--events",
			"--triggers",
			"--add-drop-table",
		}
		return withRootAuthProbe(c, cmd), mysqlExtraEnv(c), nil

	default:
		return nil, nil, fmt.Errorf("unknown database type: %s", dbType)
	}
}

// ImportCmd returns the command and extra environment variables for importing
// a SQL dump into a container, using the same credential selection as
// DumpCmd so restore succeeds wherever backup does.
func ImportCmd(env map[string]string, dbType string) (cmd []string, extraEnv []string, err error) {
	switch dbType {
	case "postgres":
		c := postgresCreds(env)
		// ON_ERROR_STOP makes psql exit non-zero on the first SQL error
		// instead of logging and continuing with exit 0. pg_dumpall output
		// cannot run inside --single-transaction, so this is the only
		// reliable failure signal for restores.
		//
		// Connect to the postgres maintenance database explicitly: without
		// -d, psql connects to the database named after the user, which a
		// --clean dump drops — and dropping the currently open database is
		// an error. pg_dumpall never emits a top-level DROP for "postgres"
		// (it drops/recreates it only while connected elsewhere).
		return []string{"psql", "--set", "ON_ERROR_STOP=on", "-U", c.user, "-d", "postgres"}, pgExtraEnv(c), nil

	case "mysql":
		c := mysqlCreds(env)
		return []string{"mysql", "--user=" + c.user}, mysqlExtraEnv(c), nil

	case "mariadb":
		c := mariadbCreds(env)
		return withRootAuthProbe(c, []string{"mariadb", "--user=" + c.user}), mysqlExtraEnv(c), nil

	default:
		return nil, nil, fmt.Errorf("unknown database type: %s", dbType)
	}
}
