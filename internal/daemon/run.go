package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/abmantis/agent-elevator/internal/proto"
)

var (
	errClientGone    = errors.New("client disconnected")
	errClientStalled = errors.New("client stopped reading")
)

func (s *Server) handleExec(ctx context.Context, conn *net.UnixConn, req proto.Request) {
	p, err := s.redeem(req.ID, req.Code)
	if err != nil {
		json.NewEncoder(conn).Encode(proto.Frame{T: proto.FrameError, Error: err.Error()})
		return
	}
	s.run(ctx, conn, p, watchClient(conn))
}

// await waits, on the connection of a `request --wait` client, for the user to
// approve the request in the dashboard, then sends the client the code to run
// it with exec, or tells it the request was run with its code. If the client
// goes away first, the request stays pending: its code still works. gone is
// closed once the client goes away.
func (s *Server) await(conn net.Conn, p *pending, gone <-chan struct{}) {
	select {
	case <-p.approval:
		json.NewEncoder(conn).Encode(proto.RequestResponse{OK: true, ID: p.id, Code: p.code})
	case <-p.ctx.Done():
		s.mu.Lock()
		why, ran := p.why, p.ran
		s.mu.Unlock()
		if ran {
			json.NewEncoder(conn).Encode(proto.RequestResponse{OK: true, ID: p.id, Ran: true})
		} else if why == "" {
			replyError(conn, "daemon shutting down")
		} else {
			replyError(conn, "request "+why)
		}
	case <-gone:
		s.mu.Lock()
		still := s.reqs[p.id] == p && p.waiting
		p.waiting = false
		s.mu.Unlock()
		if still {
			s.ui.detached(p.id)
		}
	}
}

// watchClient returns a channel closed once the client goes away. Clients send
// nothing after their request, so EOF means it disconnected.
func watchClient(conn net.Conn) <-chan struct{} {
	gone := make(chan struct{})
	go func() {
		io.Copy(io.Discard, conn)
		close(gone)
	}()
	return gone
}

// run runs an approved request's command, streaming its output to conn.
func (s *Server) run(ctx context.Context, conn net.Conn, p *pending, gone <-chan struct{}) {
	enc := &frameEncoder{conn: conn, enc: json.NewEncoder(conn)}
	s.ui.running(p.id)

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		select {
		case <-gone:
			cancel(errClientGone)
		case <-ctx.Done():
		}
	}()

	cmd := exec.CommandContext(ctx, p.argv[0], p.argv[1:]...)
	cmd.Dir = p.cwd
	// New session: own process group and no controlling terminal, so prompts
	// that open /dev/tty (git, ssh, sudo) fail instead of reaching the daemon.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdout = frameWriter{enc, proto.FrameStdout, s.cfg.OutputStall, ctx.Done(), cancel}
	cmd.Stderr = frameWriter{enc, proto.FrameStderr, s.cfg.OutputStall, ctx.Done(), cancel}

	start := time.Now()
	err := func() error {
		if p.script == "" {
			return cmd.Start()
		}
		f, err := scriptFile(p.script)
		if err != nil {
			return err
		}
		defer f.Close()
		cmd.Args = append(cmd.Args, "/dev/fd/3")
		cmd.ExtraFiles = []*os.File{f}
		return cmd.Start()
	}()
	if err != nil {
		s.ui.finished(p.id, outcomeFailed, "failed to start: %v", err)
		enc.send(proto.Frame{T: proto.FrameError, Error: "failed to start: " + err.Error()})
		return
	}

	// Once the command is being killed, unblock writes to a client that
	// stopped reading, so Wait can return.
	waited := make(chan struct{})
	writesUnblocked := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			conn.SetWriteDeadline(time.Now())
		case <-waited:
		}
		close(writesUnblocked)
	}()
	cmd.Wait()
	close(waited)
	<-writesUnblocked
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))

	elapsed := time.Since(start).Round(time.Millisecond)
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errClientGone):
		s.ui.finished(p.id, outcomeKilled, "client disconnected after %s, process group killed", elapsed)
	case errors.Is(cause, errClientStalled):
		s.ui.finished(p.id, outcomeKilled, "client stopped reading output for %s, process group killed", s.cfg.OutputStall)
	case cause != nil:
		msg := "daemon shutting down, process group killed"
		s.ui.finished(p.id, outcomeKilled, "%s", msg)
		enc.send(proto.Frame{T: proto.FrameExit, Code: 125, Error: msg})
	default:
		code := exitCode(cmd.ProcessState)
		o := outcomeOK
		if code != 0 {
			o = outcomeFailed
		}
		s.ui.finished(p.id, o, "exited with %d after %s", code, elapsed)
		enc.send(proto.Frame{T: proto.FrameExit, Code: code})
	}
}

// oTmpfile is O_TMPFILE, which syscall lacks on some architectures (amd64).
// __O_TMPFILE is the same on every architecture Go supports on Linux.
const oTmpfile = 0o20000000 | syscall.O_DIRECTORY

// scriptFile returns a file holding script, for the command to read as
// /dev/fd/3. The file has no name, so nothing else can open it to change it.
func scriptFile(script string) (*os.File, error) {
	f, err := os.OpenFile(os.TempDir(), os.O_RDWR|oTmpfile, 0o400)
	if err != nil {
		return nil, fmt.Errorf("creating the script file: %w", err)
	}
	if _, err := f.WriteString(script); err != nil {
		f.Close()
		return nil, fmt.Errorf("writing the script file: %w", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil, fmt.Errorf("writing the script file: %w", err)
	}
	return f, nil
}

func exitCode(ps *os.ProcessState) int {
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ps.ExitCode()
}

// frameEncoder serializes frames from the stdout and stderr copiers. After a
// failed write the stream may be corrupt, so it refuses further frames with
// the same error.
type frameEncoder struct {
	mu   sync.Mutex
	conn net.Conn
	enc  *json.Encoder
	err  error
}

func (e *frameEncoder) send(f proto.Frame) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.encodeLocked(f)
}

// sendOutput is send for command output. The write fails if the client doesn't
// take the frame within stall, or at once if done is closed, so a client that
// stopped reading can't keep the command blocked forever.
func (e *frameEncoder) sendOutput(f proto.Frame, stall time.Duration, done <-chan struct{}) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.conn.SetWriteDeadline(time.Now().Add(stall))
	// Checked after setting the deadline, so it can't undo the one set once
	// done closed.
	select {
	case <-done:
		e.conn.SetWriteDeadline(time.Now())
	default:
	}
	return e.encodeLocked(f)
}

func (e *frameEncoder) encodeLocked(f proto.Frame) error {
	if e.err == nil {
		e.err = e.enc.Encode(f)
	}
	return e.err
}

type frameWriter struct {
	enc    *frameEncoder
	t      string
	stall  time.Duration
	done   <-chan struct{}
	cancel context.CancelCauseFunc
}

func (w frameWriter) Write(b []byte) (int, error) {
	if err := w.enc.sendOutput(proto.Frame{T: w.t, D: b}, w.stall, w.done); err != nil {
		cause := errClientGone
		if errors.Is(err, os.ErrDeadlineExceeded) {
			cause = errClientStalled
		}
		w.cancel(cause)
		return 0, err
	}
	return len(b), nil
}
