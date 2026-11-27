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
	errTimeout    = errors.New("timed out")
	errClientGone = errors.New("client disconnected")
)

func (s *Server) handleExec(ctx context.Context, conn *net.UnixConn, req proto.Request) {
	enc := &frameEncoder{enc: json.NewEncoder(conn)}

	p, err := s.redeem(req.ID, req.Code)
	if err != nil {
		enc.send(proto.Frame{T: proto.FrameError, Error: err.Error()})
		return
	}
	s.ui.event(p.id, "approved, running")

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	ctx, cancelTimeout := context.WithTimeoutCause(ctx, s.cfg.Timeout, errTimeout)
	defer cancelTimeout()

	// The client sends nothing after the exec request, so EOF means it went away.
	go func() {
		io.Copy(io.Discard, conn)
		cancel(errClientGone)
	}()

	cmd := exec.CommandContext(ctx, p.argv[0], p.argv[1:]...)
	cmd.Dir = p.cwd
	// New session: own process group and no controlling terminal, so prompts
	// that open /dev/tty (git, ssh, sudo) fail instead of reaching the daemon.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdout = frameWriter{enc, proto.FrameStdout, cancel}
	cmd.Stderr = frameWriter{enc, proto.FrameStderr, cancel}

	start := time.Now()
	if err := cmd.Start(); err != nil {
		s.ui.event(p.id, "failed to start: %v", err)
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
		s.ui.event(p.id, "client disconnected after %s, process group killed", elapsed)
	case errors.Is(cause, errTimeout):
		msg := fmt.Sprintf("timed out after %s, process group killed", s.cfg.Timeout)
		s.ui.event(p.id, "%s", msg)
		enc.send(proto.Frame{T: proto.FrameExit, Code: 124, Error: msg})
	case cause != nil:
		msg := "daemon shutting down, process group killed"
		s.ui.event(p.id, "%s", msg)
		enc.send(proto.Frame{T: proto.FrameExit, Code: 125, Error: msg})
	default:
		code := exitCode(cmd.ProcessState)
		s.ui.event(p.id, "exited with %d after %s", code, elapsed)
		enc.send(proto.Frame{T: proto.FrameExit, Code: code})
	}
}

func exitCode(ps *os.ProcessState) int {
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ps.ExitCode()
}

// frameEncoder serializes frames from the stdout and stderr copiers. After a
// failed write the stream may be corrupt, so it refuses further frames.
type frameEncoder struct {
	mu     sync.Mutex
	enc    *json.Encoder
	broken bool
}

func (e *frameEncoder) send(f proto.Frame) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.broken {
		return errClientGone
	}
	if err := e.enc.Encode(f); err != nil {
		e.broken = true
		return err
	}
	return nil
}

type frameWriter struct {
	enc    *frameEncoder
	t      string
	cancel context.CancelCauseFunc
}

func (w frameWriter) Write(b []byte) (int, error) {
	if err := w.enc.send(proto.Frame{T: w.t, D: b}); err != nil {
		w.cancel(errClientGone)
		return 0, err
	}
	return len(b), nil
}
