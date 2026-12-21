package dbcmd

import (
	"bufio"
	"io"
	"slices"
	"strings"
)

// flushPrivileges makes the server reload the grant tables. The leading
// newline guards against a dump whose last line is unterminated.
const flushPrivileges = "\nFLUSH PRIVILEGES;\n"

// ImportFilter prepares a SQL dump stream for import.
//
// For postgres it removes the statements pg_dumpall emits for the role the
// restore connects as: DROP ROLE fails with "current user cannot be dropped"
// and the subsequent CREATE ROLE with "role already exists" — pg_dumpall
// documents both as expected-to-fail, but with ON_ERROR_STOP=on they would
// abort the restore. Only the globals preamble (everything before the first
// \connect) is scanned; the rest of the stream, including COPY data, passes
// through untouched.
//
// For mysql it removes the SET @@GLOBAL.GTID_PURGED statement, which older
// rdb versions let into the dump and which the server the dump was taken from
// rejects. Only the preamble (everything before the first database section) is
// scanned. MySQL 5.7 writes the statement at the end of the dump instead,
// where it is not removed.
//
// For mysql and mariadb it appends FLUSH PRIVILEGES when the import connects
// as root. An --all-databases dump writes the grant tables directly, so the
// server does not recognise the restored accounts until they are reloaded.
// Other users lack the privilege to flush, so their stream is unchanged. The
// statement is sent only after r ends cleanly: a read error is returned as is
// and nothing follows it.
//
// The returned reader should be closed by the caller when it implements
// io.Closer, so the filter goroutine is released if the import stops early.
func ImportFilter(r io.Reader, env map[string]string, dbType string) io.Reader {
	switch dbType {
	case "postgres":
		return filterOwnRoleStatements(r, postgresCreds(env).user)
	case "mysql":
		// The flush is added upstream of the filter so that the returned
		// reader is still the filter's io.Closer.
		return filterGTIDPurged(appendFlushPrivileges(r, mysqlCreds(env)))
	case "mariadb":
		return appendFlushPrivileges(r, mariadbCreds(env))
	default:
		return r
	}
}

// appendFlushPrivileges appends FLUSH PRIVILEGES to r if c connects as root.
// That includes an empty user, for which the client falls back to the OS user
// of the exec: root in the mysql and mariadb images.
func appendFlushPrivileges(r io.Reader, c credentials) io.Reader {
	if c.user != "root" && c.user != "" {
		return r
	}
	return io.MultiReader(r, strings.NewReader(flushPrivileges))
}

// ownRoleStatements returns the exact statement lines pg_dumpall emits for
// the given role, in both plain and quoted identifier form (pg_dumpall
// quotes the identifier only when it needs quoting).
func ownRoleStatements(role string) map[string]bool {
	quoted := `"` + strings.ReplaceAll(role, `"`, `""`) + `"`
	skip := make(map[string]bool)
	for _, id := range []string{role, quoted} {
		skip["DROP ROLE IF EXISTS "+id+";"] = true
		skip["DROP ROLE "+id+";"] = true
		skip["CREATE ROLE "+id+";"] = true
	}
	return skip
}

// filterOwnRoleStatements streams r, dropping the connecting role's own
// DROP/CREATE ROLE lines from the preamble. Role statements only appear
// before the per-database sections, which start with \connect.
func filterOwnRoleStatements(r io.Reader, role string) io.ReadCloser {
	skip := ownRoleStatements(role)
	return filterPreamble(r, []string{`\connect`}, func(line string) bool {
		return skip[strings.TrimRight(line, "\r\n")]
	})
}

// filterGTIDPurged streams r, dropping the SET @@GLOBAL.GTID_PURGED statement
// from the preamble. It holds one GTID set per line and ends at the first
// semicolon, which a GTID set cannot contain.
func filterGTIDPurged(r io.Reader) io.ReadCloser {
	// mysqldump omits the comment when comments are disabled.
	sections := []string{"-- Current Database: ", "CREATE DATABASE "}
	inStatement := false
	return filterPreamble(r, sections, func(line string) bool {
		if !inStatement && !strings.HasPrefix(line, "SET @@GLOBAL.GTID_PURGED") {
			return false
		}
		inStatement = !strings.Contains(line, ";")
		return true
	})
}

// filterPreamble streams r, dropping the lines for which drop returns true.
// From the first line starting with one of sections on, it copies verbatim,
// so dump data can never be mistaken for a preamble statement.
func filterPreamble(r io.Reader, sections []string, drop func(line string) bool) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(copyFiltered(pw, bufio.NewReader(r), sections, drop))
	}()
	return pr
}

// copyFiltered does the work of filterPreamble, returning nil at a clean end
// of br.
func copyFiltered(w io.Writer, br *bufio.Reader, sections []string, drop func(line string) bool) error {
	for {
		line, err := br.ReadString('\n')
		inSection := slices.ContainsFunc(sections, func(prefix string) bool {
			return strings.HasPrefix(line, prefix)
		})
		if line != "" && (inSection || !drop(line)) {
			if _, werr := io.WriteString(w, line); werr != nil {
				return werr
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if inSection {
			_, err := io.Copy(w, br)
			return err
		}
	}
}
