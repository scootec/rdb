package docker

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

func TestBoundedBuffer(t *testing.T) {
	tests := []struct {
		name   string
		limit  int
		writes []string
		want   string
	}{
		{"empty buffer", 8, nil, ""},
		{"under limit", 8, []string{"abc"}, "abc"},
		{"exactly at limit", 3, []string{"abc"}, "abc"},
		{"single write over limit", 3, []string{"abcdef"}, "abc [output truncated]"},
		{"second write crosses limit", 5, []string{"abc", "def"}, "abcde [output truncated]"},
		{"writes after limit are dropped", 3, []string{"abc", "def", "ghi"}, "abc [output truncated]"},
		{"zero limit keeps nothing", 0, []string{"abc"}, " [output truncated]"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newBoundedBuffer(tt.limit)
			for _, w := range tt.writes {
				n, err := b.Write([]byte(w))
				if err != nil {
					t.Fatalf("Write(%q) returned error: %v", w, err)
				}
				if n != len(w) {
					t.Errorf("Write(%q) = %d, want %d (short writes break io.Writer contract)", w, n, len(w))
				}
			}
			if got := b.String(); got != tt.want {
				t.Errorf("String() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestBoundedBufferLen(t *testing.T) {
	b := newBoundedBuffer(4)
	if _, err := b.Write([]byte("abcdef")); err != nil {
		t.Fatalf("Write returned error: %v", err)
	}
	if got := b.Len(); got != 4 {
		t.Errorf("Len() = %d, want 4 (retained bytes, not written bytes)", got)
	}
	if !strings.HasPrefix(b.String(), "abcd") {
		t.Errorf("String() = %q, want prefix %q", b.String(), "abcd")
	}
}

// fakeExec is a Docker daemon that runs a single exec. run plays the command:
// it gets the hijacked connection and returns the exit code, at which point
// the daemon closes the connection. Afterwards inspect, if set, can delay or
// fail the exit code lookup.
type fakeExec struct {
	run     func(p *fakeProcess) int
	inspect func(w http.ResponseWriter, r *http.Request) (handled bool)
	// neverStarted makes inspect report an exec that Docker did not start.
	neverStarted bool

	exitCode atomic.Int64
	exited   atomic.Bool
}

// fakeProcess is the container side of an attached exec.
type fakeProcess struct {
	conn  net.Conn
	stdin io.Reader
}

func (p *fakeProcess) write(stream stdcopy.StdType, data string) {
	frame := make([]byte, 8, 8+len(data))
	frame[0] = byte(stream)
	binary.BigEndian.PutUint32(frame[4:], uint32(len(data)))
	_, _ = p.conn.Write(append(frame, data...))
}

func (p *fakeProcess) stdout(data string) { p.write(stdcopy.Stdout, data) }
func (p *fakeProcess) stderr(data string) { p.write(stdcopy.Stderr, data) }

// hang blocks until the client closes the connection.
func (p *fakeProcess) hang() { _, _ = io.Copy(io.Discard, p.stdin) }

func (f *fakeExec) client(t *testing.T) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1.47/containers/{id}/exec", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"Id":"exec1"}`)
	})
	mux.HandleFunc("POST /v1.47/exec/exec1/start", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer conn.Close()
		fmt.Fprint(conn, "HTTP/1.1 101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		f.exitCode.Store(int64(f.run(&fakeProcess{conn: conn, stdin: rw})))
		f.exited.Store(true)
	})
	mux.HandleFunc("GET /v1.47/exec/exec1/json", func(w http.ResponseWriter, r *http.Request) {
		if f.inspect != nil && f.inspect(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if f.neverStarted {
			fmt.Fprint(w, `{"ID":"exec1","Running":false,"ExitCode":null,"Pid":0}`)
			return
		}
		fmt.Fprintf(w, `{"ID":"exec1","Running":%t,"ExitCode":%d,"Pid":42}`, !f.exited.Load(), f.exitCode.Load())
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cli, err := client.New(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithAPIVersion("1.47"))
	if err != nil {
		t.Fatalf("creating client: %v", err)
	}
	t.Cleanup(func() { cli.Close() })
	return &Client{cli: cli}
}

// within fails the test if fn has not returned after 5s.
func within(t *testing.T, what string, fn func() error) error {
	t.Helper()
	errCh := make(chan error, 1)
	go func() { errCh <- fn() }()
	select {
	case err := <-errCh:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%s still blocked after 5s", what)
		return nil
	}
}

func openDump(t *testing.T, ctx context.Context, f *fakeExec) io.ReadCloser {
	t.Helper()
	r, err := f.client(t).ExecDump(ctx, "ctr", []string{"dump"}, nil)
	if err != nil {
		t.Fatalf("ExecDump() error = %v", err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func wantErr(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want one containing %q", parts)
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("error %q does not contain %q", err, p)
		}
	}
}

func TestExecDumpSuccess(t *testing.T) {
	r := openDump(t, context.Background(), &fakeExec{run: func(p *fakeProcess) int {
		p.stdout("CREATE ")
		p.stderr("a warning")
		p.stdout("TABLE t;")
		return 0
	}})
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("Read error = %v, want a clean end", err)
	}
	if string(out) != "CREATE TABLE t;" {
		t.Errorf("stdout = %q", out)
	}
}

func TestExecDumpNonZeroExitReplacesEOF(t *testing.T) {
	r := openDump(t, context.Background(), &fakeExec{run: func(p *fakeProcess) int {
		p.stdout("CREATE TABLE t;")
		p.stderr("table is gone\n")
		return 2
	}})
	out, err := io.ReadAll(r)
	if string(out) != "CREATE TABLE t;" {
		t.Errorf("stdout = %q, want the output before the failure", out)
	}
	wantErr(t, err, "exited with code 2: table is gone")

	// The result is sticky: a retried Read must not turn into io.EOF.
	if _, again := r.Read(make([]byte, 1)); again == nil || again == io.EOF {
		t.Errorf("second Read error = %v, want the failure again", again)
	}
}

func TestExecDumpBoundsStderr(t *testing.T) {
	r := openDump(t, context.Background(), &fakeExec{run: func(p *fakeProcess) int {
		for range 10 {
			p.stderr(strings.Repeat("x", execOutputLimit/4))
		}
		return 1
	}})
	_, err := io.ReadAll(r)
	wantErr(t, err, "[output truncated]")
	if len(err.Error()) > execOutputLimit+200 {
		t.Errorf("error is %d bytes long, want stderr capped at %d", len(err.Error()), execOutputLimit)
	}
}

func TestExecDumpUnknownExitCodeReplacesEOF(t *testing.T) {
	shrinkExecExitWait(t, 50*time.Millisecond)
	tests := []struct {
		name    string
		inspect func(http.ResponseWriter, *http.Request) bool
		want    string
	}{
		{"inspect fails", func(w http.ResponseWriter, _ *http.Request) bool {
			http.Error(w, `{"message":"no such exec"}`, http.StatusNotFound)
			return true
		}, "no such exec"},
		{"exec never reported as exited", func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"ID":"exec1","Running":true}`)
			return true
		}, "exec"},
		{"inspect hangs", func(_ http.ResponseWriter, r *http.Request) bool {
			<-r.Context().Done()
			return true
		}, "exec inspect"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := openDump(t, context.Background(), &fakeExec{
				run:     func(p *fakeProcess) int { p.stdout("data"); return 0 },
				inspect: tt.inspect,
			})
			err := within(t, "Read", func() error { _, err := io.ReadAll(r); return err })
			wantErr(t, err, tt.want)
			r.Close()
		})
	}
}

func TestExecDumpUnblocksOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := openDump(t, ctx, &fakeExec{run: func(p *fakeProcess) int {
		p.stderr("waiting for lock")
		p.stdout("partial")
		p.hang()
		return 0
	}})
	if _, err := io.ReadFull(r, make([]byte, len("partial"))); err != nil {
		t.Fatalf("reading partial output: %v", err)
	}

	time.AfterFunc(50*time.Millisecond, cancel)
	err := within(t, "Read", func() error { _, err := io.ReadAll(r); return err })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Read error = %v, want context.Canceled", err)
	}
	wantErr(t, err, "waiting for lock")
}

// A timeout firing once the output is complete must not fail the dump: the
// exit code is looked up regardless.
func TestExecDumpCancelDuringExitCodeLookup(t *testing.T) {
	for _, code := range []int{0, 3} {
		t.Run(fmt.Sprintf("exit %d", code), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := openDump(t, ctx, &fakeExec{
				run: func(p *fakeProcess) int { p.stdout("data"); return code },
				inspect: func(http.ResponseWriter, *http.Request) bool {
					cancel()
					time.Sleep(50 * time.Millisecond)
					return false
				},
			})
			_, err := io.ReadAll(r)
			if code == 0 && err != nil {
				t.Fatalf("Read error = %v, want a clean end", err)
			}
			if code != 0 {
				wantErr(t, err, "exited with code 3")
			}
		})
	}
}

// Closing early, as when restic fails first, must not block or race with the
// stderr still arriving.
func TestExecDumpCloseEarly(t *testing.T) {
	tests := []struct {
		name string
		exec *fakeExec
	}{
		{"silent command", &fakeExec{run: func(p *fakeProcess) int { p.hang(); return 0 }}},
		{"busy command", &fakeExec{run: func(p *fakeProcess) int {
			for range 1000 {
				p.stderr("noise")
				p.stdout("data")
			}
			return 0
		}}},
		{"during the exit code lookup", &fakeExec{
			run: func(*fakeProcess) int { return 0 },
			inspect: func(_ http.ResponseWriter, r *http.Request) bool {
				<-r.Context().Done()
				return true
			},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := openDump(t, context.Background(), tt.exec)
			readDone := make(chan struct{})
			go func() {
				defer close(readDone)
				_, _ = r.Read(make([]byte, 1))
			}()
			time.Sleep(20 * time.Millisecond)
			_ = within(t, "Close", r.Close)
			_ = within(t, "Read", func() error { <-readDone; return nil })
		})
	}
}

func TestExecNeverStarted(t *testing.T) {
	const reason = "Container ctr is not running"
	uses := map[string]func(c *Client) error{
		"dump": func(c *Client) error {
			r, err := c.ExecDump(context.Background(), "ctr", []string{"dump"}, nil)
			if err != nil {
				return err
			}
			defer r.Close()
			_, err = io.ReadAll(r)
			return err
		},
		"import": func(c *Client) error {
			return c.ExecImport(context.Background(), "ctr", []string{"psql"}, nil, strings.NewReader(""))
		},
		"command": func(c *Client) error {
			return c.ExecCommand(context.Background(), "ctr", []string{"sh"})
		},
	}
	for name, use := range uses {
		t.Run(name, func(t *testing.T) {
			f := &fakeExec{neverStarted: true, run: func(p *fakeProcess) int { p.stderr(reason); return 0 }}
			err := within(t, name, func() error { return use(f.client(t)) })
			wantErr(t, err, "never started", reason)
		})
	}
}

func TestExecDumpEmptyFails(t *testing.T) {
	r := openDump(t, context.Background(), &fakeExec{run: func(p *fakeProcess) int {
		p.stderr("nothing to dump")
		return 0
	}})
	_, err := io.ReadAll(r)
	wantErr(t, err, "wrote no output", "nothing to dump")
}

// A stream cut off inside a frame is truncated even if the command, unaware,
// goes on to exit 0.
func TestExecStreamCutInsideFrame(t *testing.T) {
	for name, partial := range map[string][]byte{
		"header":       {1, 0, 0},
		"whole header": {1, 0, 0, 0, 0, 0, 0, 5},
		"payload":      {1, 0, 0, 0, 0, 0, 0, 5, 'a', 'b'},
	} {
		run := func(code int) func(p *fakeProcess) int {
			return func(p *fakeProcess) int {
				p.stdout("data")
				p.stderr("oops")
				_, _ = p.conn.Write(partial)
				return code
			}
		}
		t.Run(name, func(t *testing.T) {
			r := openDump(t, context.Background(), &fakeExec{run: run(0)})
			_, err := io.ReadAll(r)
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("dump error = %v, want io.ErrUnexpectedEOF", err)
			}

			// For a command only its exit code counts, not its output.
			c := (&fakeExec{run: run(0)}).client(t)
			if err := c.ExecCommand(context.Background(), "ctr", []string{"sh"}); err != nil {
				t.Errorf("ExecCommand() error = %v, want nil for exit code 0", err)
			}
			c = (&fakeExec{run: run(3)}).client(t)
			wantErr(t, c.ExecCommand(context.Background(), "ctr", []string{"sh"}), "exited with code 3: oops")
		})
	}
}

func TestFrameReaderAnyReadSize(t *testing.T) {
	stream := "\x01\x00\x00\x00\x00\x00\x00\x03abc" + "\x02\x00\x00\x00\x00\x00\x00\x00" + "\x01\x00\x00\x00\x00\x00\x00\x01d"
	complete := map[int]bool{0: true, 11: true, 19: true, 28: true}
	for end := range len(stream) + 1 {
		for name, r := range map[string]io.Reader{
			"whole":         strings.NewReader(stream[:end]),
			"byte by byte":  iotest.OneByteReader(strings.NewReader(stream[:end])),
			"EOF with data": iotest.DataErrReader(strings.NewReader(stream[:end])),
		} {
			_, err := io.ReadAll(&frameReader{r: r})
			if complete[end] != (err == nil) {
				t.Errorf("%s: first %d bytes: error = %v, want complete: %t", name, end, err, complete[end])
			}
		}
	}
}

func execImport(t *testing.T, ctx context.Context, f *fakeExec, stdin io.Reader) error {
	t.Helper()
	c := f.client(t)
	return within(t, "ExecImport", func() error { return c.ExecImport(ctx, "ctr", []string{"psql"}, nil, stdin) })
}

// endless is an input the command can never finish reading.
type endless struct{}

func (endless) Read(p []byte) (int, error) { return len(p), nil }

func TestExecImportSuccess(t *testing.T) {
	want := strings.Repeat("INSERT;", 100_000)
	var got []byte
	err := execImport(t, context.Background(), &fakeExec{run: func(p *fakeProcess) int {
		got, _ = io.ReadAll(p.stdin)
		return 0
	}}, strings.NewReader(want))
	if err != nil {
		t.Fatalf("ExecImport() error = %v", err)
	}
	if string(got) != want {
		t.Errorf("command read %d bytes, want %d", len(got), len(want))
	}
}

func TestExecImportCommandDiesEarly(t *testing.T) {
	err := execImport(t, context.Background(), &fakeExec{run: func(p *fakeProcess) int {
		_, _ = io.ReadFull(p.stdin, make([]byte, 1024))
		p.stderr("ERROR: syntax error")
		return 3
	}}, endless{})
	wantErr(t, err, "exited with code 3")
	if strings.Contains(err.Error(), "stdin") {
		t.Errorf("error %q blames stdin for the command's own failure", err)
	}
}

func TestExecImportExitZeroWithUnwrittenStdin(t *testing.T) {
	err := execImport(t, context.Background(), &fakeExec{run: func(*fakeProcess) int { return 0 }}, endless{})
	wantErr(t, err, "before all of its stdin was written")
}

func TestExecImportSourceFails(t *testing.T) {
	broken := errors.New("restic dump: exit status 1")
	for _, code := range []int{0, 3} {
		t.Run(fmt.Sprintf("exit %d", code), func(t *testing.T) {
			err := execImport(t, context.Background(), &fakeExec{run: func(p *fakeProcess) int {
				_, _ = io.Copy(io.Discard, p.stdin)
				if code != 0 {
					p.stderr("unexpected end of input")
				}
				return code
			}}, io.MultiReader(strings.NewReader("INSERT;"), iotest.ErrReader(broken)))
			if !errors.Is(err, broken) {
				t.Fatalf("ExecImport() error = %v, want the source's error", err)
			}
			if code != 0 && !strings.HasPrefix(err.Error(), "exec command exited with code 3: unexpected end of input") {
				t.Errorf("error %q does not lead with the command's failure", err)
			}
		})
	}
}

func TestExecImportCommandExitsWhileSourceBlocked(t *testing.T) {
	orig := stdinSettleWait
	stdinSettleWait = 20 * time.Millisecond
	t.Cleanup(func() { stdinSettleWait = orig })

	for code, want := range map[int]string{0: "before all of its stdin was written", 3: "exited with code 3: FATAL"} {
		t.Run(fmt.Sprintf("exit %d", code), func(t *testing.T) {
			source, w := io.Pipe()
			defer w.Close()
			err := execImport(t, context.Background(), &fakeExec{run: func(p *fakeProcess) int {
				if code != 0 {
					p.stderr("FATAL")
				}
				return code
			}}, source)
			wantErr(t, err, want)
		})
	}
}

func TestExecImportCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	source, w := io.Pipe()
	defer w.Close()
	time.AfterFunc(20*time.Millisecond, cancel)
	err := execImport(t, ctx, &fakeExec{run: func(p *fakeProcess) int { p.hang(); return 0 }}, source)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ExecImport() error = %v, want context.Canceled", err)
	}
	wantErr(t, err, "exec import cancelled")
}

func TestExecCommand(t *testing.T) {
	tests := []struct {
		name string
		run  func(p *fakeProcess) int
		want string // empty for success
	}{
		{"success", func(p *fakeProcess) int { p.stdout("done"); p.stderr("warning"); return 0 }, ""},
		{"failure with stderr", func(p *fakeProcess) int { p.stderr("no space\n"); return 4 }, "exec command exited with code 4: no space"},
		{"failure without stderr", func(p *fakeProcess) int { p.stdout("out"); return 5 }, "exec command exited with code 5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := (&fakeExec{run: tt.run}).client(t)
			got := ""
			if err := c.ExecCommand(context.Background(), "ctr", []string{"sh"}); err != nil {
				got = err.Error()
			}
			if got != tt.want {
				t.Errorf("ExecCommand() error = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestExecCommandCancelled(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	c := (&fakeExec{run: func(p *fakeProcess) int { p.hang(); return 0 }}).client(t)
	err := within(t, "ExecCommand", func() error { return c.ExecCommand(ctx, "ctr", []string{"sh"}) })
	if err == nil || err.Error() != "exec command cancelled: context deadline exceeded" {
		t.Fatalf("ExecCommand() error = %v", err)
	}
}

// shrinkExecExitWait makes waitExecExit poll fast and give up quickly.
func shrinkExecExitWait(t *testing.T, wait time.Duration) {
	t.Helper()
	origInterval, origWait := execExitPollInterval, execExitWait
	execExitPollInterval, execExitWait = time.Millisecond, wait
	t.Cleanup(func() { execExitPollInterval, execExitWait = origInterval, origWait })
}

func TestWaitExecExitPollsUntilExitRecorded(t *testing.T) {
	shrinkExecExitWait(t, 5*time.Second)

	// Docker reports the exec as running for a few inspects after the
	// output stream closed, then records exit code 2.
	calls := 0
	inspect := func(context.Context) (bool, int, error) {
		calls++
		if calls < 3 {
			return true, 0, nil
		}
		return false, 2, nil
	}

	code, err := waitExecExit(context.Background(), inspect)
	if err != nil {
		t.Fatalf("waitExecExit() error = %v", err)
	}
	if code != 2 {
		t.Errorf("waitExecExit() = %d, want 2 (the recorded exit code, not the zero reported while running)", code)
	}
}

func TestWaitExecExitGivesUpOnStuckExec(t *testing.T) {
	shrinkExecExitWait(t, 20*time.Millisecond)

	inspect := func(context.Context) (bool, int, error) { return true, 0, nil }
	if _, err := waitExecExit(context.Background(), inspect); err == nil {
		t.Fatal("waitExecExit() error = nil, want error for an exec that never exits")
	}
}

func TestWaitExecExitReturnsInspectError(t *testing.T) {
	shrinkExecExitWait(t, 5*time.Second)

	inspect := func(context.Context) (bool, int, error) { return false, 0, errors.New("no such exec") }
	if _, err := waitExecExit(context.Background(), inspect); err == nil {
		t.Fatal("waitExecExit() error = nil, want the inspect error")
	}
}
