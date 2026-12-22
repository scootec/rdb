package docker

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
	"github.com/rs/zerolog/log"
)

// execSession is one command running inside a container, attached to over a
// hijacked connection. ExecDump, ExecImport and ExecCommand are all built on
// it: start the session, demux until the output ends, look up the exit code.
type execSession struct {
	cli  *client.Client
	ctx  context.Context
	id   string
	conn client.HijackedResponse

	// stderr is written by demux and must only be read after it returned.
	stderr    *boundedBuffer
	stopWatch func() bool
}

// startExec creates an exec with the given options and attaches to it. The
// caller must close the returned session.
func (c *Client) startExec(ctx context.Context, containerID string, opts client.ExecCreateOptions) (*execSession, error) {
	opts.AttachStdout = true
	opts.AttachStderr = true

	created, err := c.cli.ExecCreate(ctx, containerID, opts)
	if err != nil {
		return nil, fmt.Errorf("exec create: %w", err)
	}

	resp, err := c.cli.ExecAttach(ctx, created.ID, client.ExecAttachOptions{})
	if err != nil {
		return nil, fmt.Errorf("exec attach: %w", err)
	}

	s := &execSession{
		cli:    c.cli,
		ctx:    ctx,
		id:     created.ID,
		conn:   resp.HijackedResponse,
		stderr: newBoundedBuffer(execOutputLimit),
	}
	// I/O on the hijacked connection does not honour context on its own:
	// closing the connection is the only way to unblock it.
	s.stopWatch = context.AfterFunc(ctx, s.conn.Close)
	return s, nil
}

func (s *execSession) close() {
	s.stopWatch()
	s.conn.Close()
}

// demux copies the command's stdout to w and captures its stderr until the
// output stream ends. A nil error means the stream ended by itself, at the end
// of a frame, rather than being cut off by an I/O error or by cancellation.
func (s *execSession) demux(w io.Writer) error {
	_, err := stdcopy.StdCopy(w, s.stderr, &frameReader{r: s.conn.Reader})
	return err
}

// frameHeaderLen is the length of the header before each frame of Docker's
// multiplexed stream; its last 4 bytes are the big-endian payload size.
const frameHeaderLen = 8

// frameReader passes a multiplexed stream through and turns an io.EOF inside
// a frame into io.ErrUnexpectedEOF. stdcopy.StdCopy drops such a partial frame
// without an error, which would hide a connection that was cut off.
type frameReader struct {
	r io.Reader

	header    [frameHeaderLen]byte
	headerLen int    // header bytes seen of the current frame
	payload   uint32 // payload bytes left of the current frame
}

func (f *frameReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	f.advance(p[:n])
	if err == io.EOF && (f.headerLen > 0 || f.payload > 0) {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func (f *frameReader) advance(p []byte) {
	for len(p) > 0 {
		if f.payload > 0 {
			skip := min(uint64(f.payload), uint64(len(p)))
			f.payload -= uint32(skip)
			p = p[skip:]
			continue
		}
		n := copy(f.header[f.headerLen:], p)
		f.headerLen += n
		p = p[n:]
		if f.headerLen == frameHeaderLen {
			f.payload = binary.BigEndian.Uint32(f.header[4:])
			f.headerLen = 0
		}
	}
}

// errExecNeverStarted reports an exec whose command was never run.
var errExecNeverStarted = errors.New("exec command was never started (the container may have stopped or been paused)")

// exitError returns nil if the command exited 0, and otherwise an error with
// its exit code and stderr, or saying why the exit code is unknown. Only
// valid after demux.
func (s *execSession) exitError(ctx context.Context) error {
	exitCode, err := waitExecExit(ctx, func(ctx context.Context) (bool, int, error) {
		inspect, err := s.cli.ExecInspect(ctx, s.id, client.ExecInspectOptions{})
		if err != nil {
			return false, -1, fmt.Errorf("exec inspect: %w", err)
		}
		// If the container stops between create and attach, Docker accepts
		// the attach but never starts the command and records no exit code,
		// which the client reports as 0. Only the PID tells: Docker keeps
		// the PID of a command that did start after it has exited.
		if !inspect.Running && inspect.ExitCode == 0 && inspect.PID == 0 {
			return false, -1, errExecNeverStarted
		}
		return inspect.Running, inspect.ExitCode, nil
	})
	if errors.Is(err, errExecNeverStarted) {
		return s.withStderr(err)
	}
	if err != nil {
		return err
	}
	if exitCode != 0 {
		return s.withStderr(fmt.Errorf("exec command exited with code %d", exitCode))
	}
	return nil
}

// withStderr appends the captured stderr, if any, to err. Only valid after
// demux.
func (s *execSession) withStderr(err error) error {
	if msg := strings.TrimSpace(s.stderr.String()); msg != "" {
		return fmt.Errorf("%w: %s", err, msg)
	}
	return err
}

// finish waits for the command to end, logs its stdout at debug level and
// returns an error if it failed or was cancelled. name describes the exec in
// messages.
func (s *execSession) finish(name string) error {
	stdout := newBoundedBuffer(execOutputLimit)
	// A broken stream is not a verdict on the command: its exit code is.
	if err := s.demux(stdout); err != nil {
		log.Debug().Err(err).Msg("demuxing exec output")
	}
	if ctxErr := s.ctx.Err(); ctxErr != nil {
		return fmt.Errorf("%s cancelled: %w", name, ctxErr)
	}
	if stdout.Len() > 0 {
		log.Debug().Str("stdout", stdout.String()).Msg(name + " output")
	}
	return s.exitError(s.ctx)
}

// dumpReader streams the stdout of a session. A goroutine demuxes into the
// pipe and ends it with the command's result, so stderr and the exit code
// never leave that goroutine except as the error Read returns.
type dumpReader struct {
	session      *execSession
	stdout       *io.PipeReader
	cancelLookup context.CancelFunc
	done         chan struct{}
}

// ExecDump runs a command inside the target container and returns a reader for
// its stdout. If the command exits non-zero, writes nothing at all, or its exit
// code cannot be determined, the reader returns an error (including the
// command's stderr) in place of io.EOF: a stream that ends in io.EOF is
// complete.
//
// Cancelling ctx while output is still streaming unblocks pending reads,
// which fail with the context's error. Once the output has ended by itself
// cancellation no longer matters: the exit code is still looked up, for at
// most execExitWait, so a complete dump is not failed by a late timeout.
//
// The caller must close the returned reader. Closing it early abandons the
// command's output and the exit code lookup.
func (c *Client) ExecDump(ctx context.Context, containerID string, cmd []string, extraEnv []string) (io.ReadCloser, error) {
	session, err := c.startExec(ctx, containerID, client.ExecCreateOptions{Cmd: cmd, Env: extraEnv})
	if err != nil {
		return nil, err
	}

	// Detached from ctx, but still cancelled by Close.
	lookupCtx, cancelLookup := context.WithCancel(context.WithoutCancel(ctx))
	pr, pw := io.Pipe()
	r := &dumpReader{session: session, stdout: pr, cancelLookup: cancelLookup, done: make(chan struct{})}
	go func() {
		defer close(r.done)
		pw.CloseWithError(session.dump(lookupCtx, pw)) // nil becomes io.EOF
	}()
	return r, nil
}

// countingWriter counts the bytes written to w.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// dump copies the command's stdout to w and returns nil only if there was
// some, all of it was copied and the command exited 0.
func (s *execSession) dump(lookupCtx context.Context, w io.Writer) error {
	out := &countingWriter{w: w}
	if err := s.demux(out); err != nil {
		if ctxErr := s.ctx.Err(); ctxErr != nil {
			err = fmt.Errorf("exec dump cancelled: %w", ctxErr)
		} else {
			err = fmt.Errorf("reading exec output: %w", err)
		}
		return s.withStderr(err)
	}
	if err := s.exitError(lookupCtx); err != nil {
		return err
	}
	// Even the dump of an empty server has a header.
	if out.n == 0 {
		return s.withStderr(errors.New("exec command exited with code 0 but wrote no output"))
	}
	return nil
}

func (r *dumpReader) Read(p []byte) (int, error) {
	return r.stdout.Read(p)
}

func (r *dumpReader) Close() error {
	r.stdout.Close()
	r.cancelLookup()
	r.session.close()
	<-r.done
	return nil
}

// stdinSettleWait is how long ExecImport waits, once the command is gone, for
// the stdin copy to notice; a variable so tests can shrink it.
var stdinSettleWait = time.Second

// stdinCopy is the outcome of copying stdin into an exec. The two sides are
// kept apart because they mean different things: a write fails when the
// command has gone, a read fails when the input itself is incomplete.
type stdinCopy struct {
	readErr  error
	writeErr error
}

// readErrRecorder remembers the error, other than io.EOF, that ended r.
type readErrRecorder struct {
	r   io.Reader
	err error
}

func (r *readErrRecorder) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

// ExecImport runs a command inside the target container and streams stdin into it.
// This is the inverse of ExecDump — used to pipe data (e.g. SQL dumps) into a container.
//
// It fails if the command exits non-zero, if stdin returns an error (the
// command may well have exited 0 on the truncated input), or if the command
// exits before stdin was fully written. It does not wait for a stdin that
// stays blocked after the command has exited, so a Read may still be pending
// when it returns; closing the source releases it.
func (c *Client) ExecImport(ctx context.Context, containerID string, cmd []string, extraEnv []string, stdin io.Reader) error {
	session, err := c.startExec(ctx, containerID, client.ExecCreateOptions{Cmd: cmd, Env: extraEnv, AttachStdin: true})
	if err != nil {
		return err
	}
	defer session.close()

	copied := make(chan stdinCopy, 1)
	go func() {
		src := &readErrRecorder{r: stdin}
		_, err := io.Copy(session.conn.Conn, src)
		if src.err != nil {
			copied <- stdinCopy{readErr: src.err}
		} else {
			copied <- stdinCopy{writeErr: err}
		}
		// The result is recorded before the command can see the end of its
		// input, so it is always there for a command that read to the end.
		_ = session.conn.CloseWrite()
	}()

	// The output stream ends when the command exits, whatever the stdin copy
	// is doing. Closing the connection then fails a write still in progress,
	// but nothing here can interrupt a blocked stdin.Read, hence the limit.
	cmdErr := session.finish("exec import")
	session.close()
	var in stdinCopy
	select {
	case in = <-copied:
	case <-time.After(stdinSettleWait):
		in.writeErr = errors.New("still waiting for input")
	}

	switch {
	case cmdErr != nil && in.readErr != nil && ctx.Err() == nil:
		return fmt.Errorf("%w (reading its stdin also failed: %w)", cmdErr, in.readErr)
	case cmdErr != nil:
		// A failed write is only the consequence of the command's exit.
		return cmdErr
	case in.readErr != nil:
		return fmt.Errorf("reading stdin for exec: %w", in.readErr)
	case in.writeErr != nil:
		return fmt.Errorf("exec command exited with code 0 before all of its stdin was written: %w", in.writeErr)
	}
	return nil
}

// ExecCommand runs a command inside the target container, waits for it to
// finish, and returns an error when it exits non-zero (with captured stderr)
// or when ctx is cancelled. Used for pre/post-backup scripts.
func (c *Client) ExecCommand(ctx context.Context, containerID string, cmd []string) error {
	session, err := c.startExec(ctx, containerID, client.ExecCreateOptions{Cmd: cmd})
	if err != nil {
		return err
	}
	defer session.close()
	return session.finish("exec command")
}

// execOutputLimit caps how much exec stdout/stderr is retained in memory.
const execOutputLimit = 32 * 1024

// boundedBuffer keeps the first limit bytes written to it and silently
// discards the rest, so a chatty exec command cannot grow memory unbounded.
type boundedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newBoundedBuffer(limit int) *boundedBuffer {
	return &boundedBuffer{limit: limit}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if remaining := b.limit - b.buf.Len(); remaining < n {
		p = p[:remaining]
		b.truncated = true
	}
	b.buf.Write(p)
	return n, nil
}

func (b *boundedBuffer) Len() int { return b.buf.Len() }

func (b *boundedBuffer) String() string {
	if b.truncated {
		return b.buf.String() + " [output truncated]"
	}
	return b.buf.String()
}

// execExitPollInterval and execExitWait bound how long waitExecExit waits for
// Docker to record an exec's exit; variables so tests can shrink them.
var (
	execExitPollInterval = 100 * time.Millisecond
	execExitWait         = 10 * time.Second
)

// waitExecExit polls inspect until the exec is no longer running and returns
// its exit code. Docker closes an exec's output stream when the process
// exits but records the exit code asynchronously, so an inspect made right
// after EOF can still report the exec as running.
func waitExecExit(ctx context.Context, inspect func(context.Context) (running bool, exitCode int, err error)) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, execExitWait)
	defer cancel()
	for {
		running, exitCode, err := inspect(ctx)
		if err != nil {
			return -1, err
		}
		if !running {
			return exitCode, nil
		}
		select {
		case <-ctx.Done():
			return -1, fmt.Errorf("exec still running: %w", ctx.Err())
		case <-time.After(execExitPollInterval):
		}
	}
}
