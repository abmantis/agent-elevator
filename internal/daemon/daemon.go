// Package daemon implements the approval daemon that runs outside the sandbox.
package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/abmantis/agent-elevator/internal/proto"
)

type Config struct {
	SocketPath string
	// OutputStall kills a command whose client stops reading its output for
	// this long.
	OutputStall time.Duration
	// CodeTTL is how long a request stays redeemable, unless it asks for a TTL.
	CodeTTL time.Duration
	// MaxCodeTTL is the longest TTL a request may ask for.
	MaxCodeTTL time.Duration
	// MaxAttempts is the number of wrong codes after which a request is revoked.
	MaxAttempts int
	// MaxFailures is the total number of wrong codes after which exec is
	// disabled until the daemon restarts. Bounds brute force across requests.
	MaxFailures int
	// Notify sends a desktop notification per request.
	Notify bool
	// NotifyCode includes the code in the notification.
	NotifyCode     bool
	NotifySendPath string
	// NotifyIcon is the notification's icon: a file path or an icon name.
	NotifyIcon string
	// WlCopyPath is the wl-copy run by the notification's copy button.
	WlCopyPath string
	// Out is the user-facing terminal.
	Out io.Writer
}

func DefaultConfig() Config {
	return Config{
		OutputStall:    time.Minute,
		CodeTTL:        15 * time.Minute,
		MaxCodeTTL:     24 * time.Hour,
		MaxAttempts:    3,
		MaxFailures:    5,
		Notify:         true,
		NotifySendPath: "notify-send",
		NotifyIcon:     "agent-elevator",
		WlCopyPath:     "wl-copy",
		Out:            os.Stdout,
	}
}

type Server struct {
	cfg Config
	uid int
	ui  view

	mu       sync.Mutex
	reqs     map[string]*pending
	failures int

	wg sync.WaitGroup
}

func New(cfg Config) *Server {
	s := &Server{cfg: cfg, uid: os.Getuid(), reqs: map[string]*pending{}}
	s.ui = newView(cfg.Out, s)
	return s
}

// ListenAndServe listens on cfg.SocketPath and serves until ctx is done.
func ListenAndServe(ctx context.Context, cfg Config) error {
	ln, err := Listen(cfg.SocketPath)
	if err != nil {
		return err
	}
	return New(cfg).Serve(ctx, ln)
}

// Listen creates the socket with mode 0600 in a directory owned by the user
// with mode 0700, replacing a stale socket if no daemon is listening on it.
func Listen(path string) (*net.UnixListener, error) {
	if len(path) >= len(syscall.RawSockaddrUnix{}.Path) {
		return nil, fmt.Errorf("socket path %s is too long for a unix socket (max %d bytes)", path, len(syscall.RawSockaddrUnix{}.Path)-1)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok || int(st.Uid) != os.Getuid() {
		return nil, fmt.Errorf("%s must be a directory owned by you", dir)
	}
	if fi.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, err
		}
	}

	if _, err := os.Lstat(path); err == nil {
		if c, err := net.Dial("unix", path); err == nil {
			c.Close()
			return nil, fmt.Errorf("another daemon is already listening on %s", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}

	old := syscall.Umask(0o077)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	syscall.Umask(old)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// Serve accepts connections until ctx is done, then kills running commands.
func (s *Server) Serve(ctx context.Context, ln *net.UnixListener) error {
	defer ln.Close()
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()

	s.ui.start(ln.Addr().String())
	defer s.ui.stop()
	for {
		conn, err := ln.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			return err
		}
		s.wg.Go(func() { s.handle(ctx, conn) })
	}

	// Running commands derive their context from ctx and are being killed.
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	return nil
}

func (s *Server) handle(ctx context.Context, conn *net.UnixConn) {
	defer conn.Close()

	pr, err := peerInfo(conn)
	if err != nil {
		s.ui.event("-", "rejected connection: %v", err)
		return
	}
	if pr.UID != s.uid {
		s.ui.event("-", "rejected connection from uid %d (pid %d)", pr.UID, pr.PID)
		return
	}

	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var req proto.Request
	if err := json.NewDecoder(io.LimitReader(conn, proto.MaxRequestSize)).Decode(&req); err != nil {
		replyError(conn, "bad request: "+err.Error())
		return
	}
	conn.SetReadDeadline(time.Time{})

	// Ids are echoed to the terminal: refuse any not of our making.
	if (req.Op == proto.OpExec || req.Op == proto.OpCancel) && !validID(req.ID) {
		s.ui.event("-", "%s refused: malformed request id", req.Op)
		replyError(conn, "unknown or expired request")
		return
	}

	switch req.Op {
	case proto.OpRequest:
		s.handleRequest(ctx, conn, req, pr)
	case proto.OpExec:
		s.handleExec(ctx, conn, req)
	case proto.OpCancel:
		s.handleCancel(conn, req, pr)
	default:
		replyError(conn, fmt.Sprintf("unknown op %q", req.Op))
	}
}

// replyError sends an error both request and exec clients understand.
func replyError(conn net.Conn, msg string) {
	json.NewEncoder(conn).Encode(map[string]any{"ok": false, "t": proto.FrameError, "error": msg})
}

func (s *Server) handleRequest(ctx context.Context, conn net.Conn, req proto.Request, pr peer) {
	if req.Script != "" {
		if len(req.Argv) > 0 {
			replyError(conn, "a request has a command or a script, not both")
			return
		}
		argv, err := scriptArgv(req.Script)
		if err != nil {
			replyError(conn, err.Error())
			return
		}
		req.Argv = argv
	}
	if len(req.Argv) == 0 || req.Argv[0] == "" {
		replyError(conn, "empty command")
		return
	}
	if !filepath.IsAbs(req.Cwd) {
		replyError(conn, "cwd must be an absolute path")
		return
	}
	if fi, err := os.Stat(req.Cwd); err != nil || !fi.IsDir() {
		replyError(conn, fmt.Sprintf("cwd %q is not a directory outside the sandbox", req.Cwd))
		return
	}
	ttl := s.cfg.CodeTTL
	if req.TTL != 0 {
		// Compared in seconds, so a huge TTL can't overflow the Duration.
		if req.TTL < 0 || req.TTL > int64(s.cfg.MaxCodeTTL/time.Second) {
			replyError(conn, fmt.Sprintf("ttl must be between 1s and %s (the daemon's --max-ttl)", s.cfg.MaxCodeTTL))
			return
		}
		ttl = time.Duration(req.TTL) * time.Second
	}

	if req.Wait && !s.ui.canApprove() {
		replyError(conn, "the daemon has no dashboard to approve requests in; request without --wait and ask the user for the code")
		return
	}

	p := s.add(ctx, req, pr, ttl)
	s.ui.request(p)
	if s.cfg.Notify {
		s.wg.Go(func() { s.notify(p) })
	}
	json.NewEncoder(conn).Encode(proto.RequestResponse{OK: true, ID: p.id})
	if req.Wait {
		s.await(conn, p, watchClient(conn))
	}
}

// scriptArgv returns the interpreter command of script's "#!" line, split like
// the kernel does: the interpreter, then the rest of the line as one argument.
func scriptArgv(script string) ([]string, error) {
	line, _, _ := strings.Cut(script, "\n")
	rest, ok := strings.CutPrefix(line, "#!")
	if !ok {
		return nil, errors.New("the script must start with a #! line")
	}
	rest = strings.Trim(rest, " \t")
	interp, arg := rest, ""
	if i := strings.IndexAny(rest, " \t"); i >= 0 {
		interp, arg = rest[:i], strings.TrimLeft(rest[i:], " \t")
	}
	if !filepath.IsAbs(interp) {
		return nil, errors.New("the script's #! interpreter must be an absolute path")
	}
	if arg == "" {
		return []string{interp}, nil
	}
	return []string{interp, arg}, nil
}

func (s *Server) handleCancel(conn net.Conn, req proto.Request, pr peer) {
	if !s.cancel(req.ID) {
		s.ui.event(req.ID, "cancel refused: unknown or expired request")
		replyError(conn, "unknown or expired request")
		return
	}
	s.ui.finished(req.ID, outcomeDropped, "cancelled by pid %d", pr.PID)
	json.NewEncoder(conn).Encode(proto.RequestResponse{OK: true, ID: req.ID})
}
