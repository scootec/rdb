package dbcmd

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
)

func TestImportFilterPostgres(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		in   string
		want string
	}{
		{
			name: "strips connecting role's DROP and CREATE from preamble",
			env:  map[string]string{},
			in: "--\n" +
				"DROP DATABASE IF EXISTS appdb;\n" +
				"DROP ROLE IF EXISTS app;\n" +
				"DROP ROLE IF EXISTS postgres;\n" +
				"CREATE ROLE app;\n" +
				"CREATE ROLE postgres;\n" +
				"ALTER ROLE postgres WITH SUPERUSER;\n",
			want: "--\n" +
				"DROP DATABASE IF EXISTS appdb;\n" +
				"DROP ROLE IF EXISTS app;\n" +
				"CREATE ROLE app;\n" +
				"ALTER ROLE postgres WITH SUPERUSER;\n",
		},
		{
			name: "uses POSTGRES_USER for the role to strip",
			env:  map[string]string{"POSTGRES_USER": "app"},
			in: "DROP ROLE IF EXISTS app;\n" +
				"DROP ROLE IF EXISTS other;\n" +
				"CREATE ROLE app;\n" +
				"CREATE ROLE other;\n",
			want: "DROP ROLE IF EXISTS other;\n" +
				"CREATE ROLE other;\n",
		},
		{
			name: "matches the quoted identifier form",
			env:  map[string]string{"POSTGRES_USER": "my-user"},
			in: "DROP ROLE IF EXISTS \"my-user\";\n" +
				"CREATE ROLE \"my-user\";\n" +
				"CREATE ROLE keeper;\n",
			want: "CREATE ROLE keeper;\n",
		},
		{
			name: "strips unguarded DROP ROLE from --clean without --if-exists",
			env:  map[string]string{},
			in: "DROP ROLE postgres;\n" +
				"DROP ROLE app;\n",
			want: "DROP ROLE app;\n",
		},
		{
			name: "passes matching lines through untouched after first connect",
			env:  map[string]string{},
			in: "CREATE ROLE postgres;\n" +
				"\\connect appdb\n" +
				"COPY t (v) FROM stdin;\n" +
				"CREATE ROLE postgres;\n" +
				"\\.\n",
			want: "\\connect appdb\n" +
				"COPY t (v) FROM stdin;\n" +
				"CREATE ROLE postgres;\n" +
				"\\.\n",
		},
		{
			name: "handles missing trailing newline",
			env:  map[string]string{},
			in:   "ALTER ROLE postgres WITH SUPERUSER;\nCREATE ROLE postgres;",
			want: "ALTER ROLE postgres WITH SUPERUSER;\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := io.ReadAll(ImportFilter(strings.NewReader(tt.in), tt.env, "postgres"))
			if err != nil {
				t.Fatalf("reading filtered stream: %v", err)
			}
			if string(out) != tt.want {
				t.Errorf("filtered output:\n%q\nwant:\n%q", out, tt.want)
			}
		})
	}
}

func TestImportFilterFlushesPrivilegesForRoot(t *testing.T) {
	tests := []struct {
		name   string
		env    map[string]string
		dbType string
		flush  bool
	}{
		{"mysql root", map[string]string{"MYSQL_ROOT_PASSWORD": "pw"}, "mysql", true},
		{"mysql user", map[string]string{"MYSQL_USER": "app", "MYSQL_PASSWORD": "pw"}, "mysql", false},
		{"mysql without credentials", map[string]string{}, "mysql", true},
		{"mariadb without credentials", map[string]string{}, "mariadb", true},
		{"mariadb root", map[string]string{"MARIADB_ROOT_PASSWORD": "pw"}, "mariadb", true},
		{"mariadb root via MYSQL_ROOT_PASSWORD", map[string]string{"MYSQL_ROOT_PASSWORD": "pw"}, "mariadb", true},
		{"mariadb user", map[string]string{"MARIADB_USER": "app", "MARIADB_PASSWORD": "pw"}, "mariadb", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// No trailing newline: the flush must still start its own line.
			const in = "DROP ROLE IF EXISTS postgres;\n-- Dump completed"
			want := in
			if tt.flush {
				want += "\nFLUSH PRIVILEGES;\n"
			}
			out, err := io.ReadAll(ImportFilter(strings.NewReader(in), tt.env, tt.dbType))
			if err != nil {
				t.Fatalf("reading filtered stream: %v", err)
			}
			if string(out) != want {
				t.Errorf("filtered output = %q, want %q", out, want)
			}
		})
	}
}

// A dump stream that dies partway must surface its error and must not be
// followed by the flush, which would make a partial import look finished.
func TestImportFilterDoesNotFlushAfterReadError(t *testing.T) {
	errDump := errors.New("restic dump died")
	for dbType, env := range map[string]map[string]string{
		"mysql":   {"MYSQL_ROOT_PASSWORD": "pw"},
		"mariadb": {"MARIADB_ROOT_PASSWORD": "pw"},
	} {
		t.Run(dbType, func(t *testing.T) {
			const in = "INSERT INTO t VALUES (1);\n"
			r := ImportFilter(io.MultiReader(strings.NewReader(in), iotest.ErrReader(errDump)), env, dbType)
			out, err := io.ReadAll(r)
			if !errors.Is(err, errDump) {
				t.Errorf("error = %v, want %v", err, errDump)
			}
			if string(out) != in {
				t.Errorf("output = %q, want %q", out, in)
			}
			if n, err := r.Read(make([]byte, 64)); n != 0 || !errors.Is(err, errDump) {
				t.Errorf("read after failure = %d, %v; want 0, %v", n, err, errDump)
			}
		})
	}
}

func TestImportFilterDropsGTIDPurged(t *testing.T) {
	const (
		head  = "SET @@SESSION.SQL_LOG_BIN= 0;\n\n"
		body  = "\n--\n-- Current Database: `app`\n--\n\nCREATE DATABASE `app`;\n"
		flush = "\nFLUSH PRIVILEGES;\n"
	)
	root := map[string]string{"MYSQL_ROOT_PASSWORD": "pw"}
	app := map[string]string{"MYSQL_USER": "app", "MYSQL_PASSWORD": "pw"}
	// Not mysqldump output for a row, but a stored routine body can start a
	// line with anything.
	const lookalike = "SET @@GLOBAL.GTID_PURGED='x';\n"

	tests := []struct {
		name     string
		env      map[string]string
		in, want string
	}{
		{"single line", root, head + "SET @@GLOBAL.GTID_PURGED=/*!80000 '+'*/ 'aaaa:1-10';\n" + body, head + body + flush},
		{"several lines", root, head + "SET @@GLOBAL.GTID_PURGED=/*!80000 '+'*/ 'aaaa:1-10,\nbbbb:1-5,\ncccc:1-2:4-9';\n" + body, head + body + flush},
		{"without version comment", root, head + "SET @@GLOBAL.GTID_PURGED='aaaa:1-10';\r\n" + body, head + body + flush},
		{"non-root user", app, head + "SET @@GLOBAL.GTID_PURGED='aaaa:1';\n" + body, head + body},
		{"no statement", root, head + body, head + body + flush},
		{"kept after first database", root, head + body + lookalike, head + body + lookalike + flush},
		{"kept after CREATE DATABASE without comments", root, "CREATE DATABASE `app`;\n" + lookalike, "CREATE DATABASE `app`;\n" + lookalike + flush},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := io.ReadAll(ImportFilter(strings.NewReader(tt.in), tt.env, "mysql"))
			if err != nil {
				t.Fatalf("reading filtered stream: %v", err)
			}
			if string(out) != tt.want {
				t.Errorf("filtered output:\n%q\nwant:\n%q", out, tt.want)
			}
		})
	}
}

// The stream may die at any point: in the preamble, inside the dropped
// statement, or while the rest is copied verbatim.
func TestImportFilterMySQLReadErrors(t *testing.T) {
	errDump := errors.New("restic dump died")
	env := map[string]string{"MYSQL_ROOT_PASSWORD": "pw"}
	for name, tt := range map[string]struct{ in, want string }{
		"preamble":  {"SET NAMES utf8mb4;\n", "SET NAMES utf8mb4;\n"},
		"statement": {"SET @@GLOBAL.GTID_PURGED='aaaa:1,\n", ""},
		"data":      {"-- Current Database: `app`\nINSERT INTO", "-- Current Database: `app`\nINSERT INTO"},
	} {
		t.Run(name, func(t *testing.T) {
			r := io.MultiReader(strings.NewReader(tt.in), iotest.ErrReader(errDump))
			out, err := io.ReadAll(ImportFilter(r, env, "mysql"))
			if !errors.Is(err, errDump) {
				t.Errorf("error = %v, want %v", err, errDump)
			}
			if string(out) != tt.want {
				t.Errorf("output = %q, want %q", out, tt.want)
			}
		})
	}
}

// endless is a dump that never ends.
type endless struct{}

func (endless) Read(p []byte) (int, error) {
	return copy(p, "SELECT 1;\n"), nil
}

func TestImportFilterCloseReleasesGoroutine(t *testing.T) {
	for _, dbType := range []string{"postgres", "mysql"} {
		for _, start := range []string{"", "-- Current Database: `app`\n", "\\connect app\n"} {
			synctest.Test(t, func(t *testing.T) {
				r := ImportFilter(io.MultiReader(strings.NewReader(start), endless{}), map[string]string{}, dbType)
				if _, err := io.ReadFull(r, make([]byte, 64)); err != nil {
					t.Fatal(err)
				}
				closer, ok := r.(io.Closer)
				if !ok {
					t.Fatalf("ImportFilter(%s) is not an io.Closer", dbType)
				}
				if err := closer.Close(); err != nil {
					t.Fatal(err)
				}
				// synctest.Test fails if the filter goroutine is still
				// blocked when this function returns.
			})
		}
	}
}
