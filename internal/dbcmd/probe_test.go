package dbcmd

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeClient stands in for both mariadb and mariadb-dump. ACCEPT lists the
// logins the fake server allows. Like the real client it consumes stdin, so a
// probe that inherited the dump would be caught.
const fakeClient = `#!/bin/sh
in=$(cat)
if [ -n "${MYSQL_PWD+set}" ]; then auth=password; else auth=none; fi
case " $ACCEPT " in
*" $auth "*) ;;
*) echo "Access denied using $auth" >&2; exit 1 ;;
esac
echo "$(basename "$0") auth=$auth stdin=$in args=$*"
echo "warning on stderr" >&2
exit 0
`

// TestRootAuthProbe runs the generated commands against a fake client.
func TestRootAuthProbe(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	bin := t.TempDir()
	for _, name := range []string{"mariadb", "mariadb-dump"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(fakeClient), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{"MARIADB_ROOT_PASSWORD": `p'w "$x`}

	tests := []struct {
		name       string
		accept     string
		wantAuth   string // empty when the command must fail to log in
		wantStderr string
		wantCode   int
	}{
		{name: "password accepted", accept: "password", wantAuth: "password", wantStderr: "warning on stderr\n"},
		{name: "passwordless only", accept: "none", wantAuth: "none", wantStderr: "warning on stderr\n"},
		{name: "both accepted", accept: "password none", wantAuth: "password", wantStderr: "warning on stderr\n"},
		{name: "neither accepted", wantStderr: "Access denied using password\n", wantCode: 1},
	}
	for _, tt := range tests {
		for _, op := range []struct {
			name  string
			build func(map[string]string, string) ([]string, []string, error)
			stdin string
		}{
			{"mariadb-dump", DumpCmd, ""},
			{"mariadb", ImportCmd, "SELECT 'dump';"},
		} {
			t.Run(tt.name+"/"+op.name, func(t *testing.T) {
				args, extraEnv, err := op.build(env, "mariadb")
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(strings.Join(args, " "), env["MARIADB_ROOT_PASSWORD"]) {
					t.Errorf("password in arguments: %q", args)
				}
				cmd := exec.Command(args[0], args[1:]...)
				cmd.Env = append([]string{"PATH=" + bin + ":" + os.Getenv("PATH"), "ACCEPT=" + tt.accept}, extraEnv...)
				cmd.Stdin = strings.NewReader(op.stdin)
				var stdout, stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = &stdout, &stderr
				code := 0
				if err := cmd.Run(); err != nil {
					var exitErr *exec.ExitError
					if !errors.As(err, &exitErr) {
						t.Fatal(err)
					}
					code = exitErr.ExitCode()
				}

				wantStdout := ""
				if tt.wantAuth != "" {
					// args is sh -c <script> sh <client> <client args...>.
					wantStdout = op.name + " auth=" + tt.wantAuth + " stdin=" + op.stdin +
						" args=" + strings.Join(args[5:], " ") + "\n"
				}
				if stdout.String() != wantStdout {
					t.Errorf("stdout = %q, want %q", stdout.String(), wantStdout)
				}
				if stderr.String() != tt.wantStderr {
					t.Errorf("stderr = %q, want %q", stderr.String(), tt.wantStderr)
				}
				if code != tt.wantCode {
					t.Errorf("exit code = %d, want %d", code, tt.wantCode)
				}
			})
		}
	}
}
