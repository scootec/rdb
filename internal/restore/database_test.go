package restore

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scootec/rdb/internal/docker"
)

const dumpPath = "/databases/app/db/mysql/all_databases.sql"

func databaseHost() (*fakeDocker, *fakeRestic) {
	dc, rc := newHost(nil, snap([]string{dumpPath}, "rdb", "mysql", "project:app", "service:db"))
	dc.target = &docker.ContainerInfo{ID: "db", Name: "app-db-1", Env: map[string]string{"MYSQL_ROOT_PASSWORD": "secret"}}
	rc.dump = "SELECT 1;\n"
	return dc, rc
}

func TestRestoreDatabaseImportsDump(t *testing.T) {
	dc, rc := databaseHost()
	checkError(t, restoreWith(dc, rc, Options{}))
	checkEvents(t, dc, "dump "+dumpPath+" from abcd1234full", "import into db")
	if !strings.Contains(dc.imported, "SELECT 1;") {
		t.Errorf("imported %q, want the dump", dc.imported)
	}
}

func TestRestoreDatabaseFailures(t *testing.T) {
	t.Run("target not running", func(t *testing.T) {
		dc, rc := databaseHost()
		dc.target = nil
		err := restoreWith(dc, rc, Options{})
		checkError(t, err, "finding target container", "--output")
		if !errors.Is(err, docker.ErrContainerNotFound) {
			t.Errorf("error %q does not wrap ErrContainerNotFound", err)
		}
	})
	t.Run("import fails", func(t *testing.T) {
		dc, rc := databaseHost()
		dc.importErr = errors.New("exec command exited with code 1")
		checkError(t, restoreWith(dc, rc, Options{}), "app-db-1", "partially restored", "exited with code 1")
	})
	t.Run("dump cannot be read", func(t *testing.T) {
		dc, rc := databaseHost()
		rc.err = errors.New("exit status 1")
		checkError(t, restoreWith(dc, rc, Options{}), "restic dump")
		checkEvents(t, dc)
	})
}

func TestRestoreDatabaseToFile(t *testing.T) {
	dc, rc := databaseHost()
	path := filepath.Join(t.TempDir(), "dump.sql")
	checkError(t, restoreWith(dc, rc, Options{OutputPath: path}))

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != rc.dump {
		t.Errorf("file contents = %q, want %q", got, rc.dump)
	}
	checkEvents(t, dc, "dump "+dumpPath+" from abcd1234full")
}

func TestDumpToFileReadErrorRemovesPartialFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dump.sql")
	reader := io.MultiReader(strings.NewReader("SELECT 1;"), failingReader{errors.New("restic dump: exit status 1")})

	if err := dumpToFile(reader, path); err == nil {
		t.Fatal("dumpToFile() error = nil, want the read error")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("Stat(%s) error = %v, want the partial file removed", path, err)
	}
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }
