package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abmantis/agent-elevator/internal/client"
	"github.com/abmantis/agent-elevator/internal/proto"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	// Unix socket paths are limited to ~108 bytes, t.TempDir() can exceed that.
	dir, err := os.MkdirTemp("", "ae")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func startServer(t *testing.T, mod func(*Config)) (*Server, *syncBuffer) {
	t.Helper()
	s, out, _ := startStoppableServer(t, mod)
	return s, out
}

// startStoppableServer is startServer that also returns a func that shuts the
// server down, like SIGTERM does.
func startStoppableServer(t *testing.T, mod func(*Config)) (*Server, *syncBuffer, func()) {
	t.Helper()
	sock := filepath.Join(shortTempDir(t), "run", "sock")
	t.Setenv("AGENT_ELEVATOR_SOCKET", sock)

	out := &syncBuffer{}
	cfg := DefaultConfig()
	cfg.SocketPath = sock
	cfg.Notify = false
	cfg.Out = out
	if mod != nil {
		mod(&cfg)
	}

	ln, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	s := New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Serve(ctx, ln); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return s, out, cancel
}

func (s *Server) codeFor(t *testing.T, id string) string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.reqs[id]
	if !ok {
		t.Fatalf("request %s not pending", id)
	}
	return p.code
}

func wrongCode(code string) string {
	if code == "0000" {
		return "1111"
	}
	return "0000"
}

func waitFor(t *testing.T, out *syncBuffer, substr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), substr) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %q in output:\n%s", substr, out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSocketPermissions(t *testing.T) {
	startServer(t, nil)
	sock := os.Getenv("AGENT_ELEVATOR_SOCKET")
	for path, want := range map[string]os.FileMode{sock: 0o600, filepath.Dir(sock): 0o700} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != want {
			t.Errorf("%s: mode %o, want %o", path, got, want)
		}
	}
	if _, err := Listen(sock); err == nil || !strings.Contains(err.Error(), "already listening") {
		t.Errorf("second Listen: got %v, want already listening", err)
	}
}

func TestRequestAndExec(t *testing.T) {
	s, out := startServer(t, nil)
	cwd := shortTempDir(t)

	argv := []string{"sh", "-c", "echo out; echo err >&2; pwd; exit 3"}
	id, err := client.Request(argv, cwd, "testing")
	if err != nil {
		t.Fatal(err)
	}
	code := s.codeFor(t, id)
	for _, want := range []string{"reason:  testing", "command: sh -c 'echo out; echo err >&2; pwd; exit 3'", "code:    " + code} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("terminal output missing %q:\n%s", want, out.String())
		}
	}

	var stdout, stderr bytes.Buffer
	exit, err := client.Exec(id, code, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if exit != 3 {
		t.Errorf("exit code %d, want 3", exit)
	}
	wantCwd, _ := filepath.EvalSymlinks(cwd)
	if got := stdout.String(); got != "out\n"+wantCwd+"\n" {
		t.Errorf("stdout %q", got)
	}
	if got := stderr.String(); got != "err\n" {
		t.Errorf("stderr %q", got)
	}

	if _, err := client.Exec(id, code, &stdout, &stderr); err == nil || !strings.Contains(err.Error(), "unknown or expired") {
		t.Errorf("reusing code: got %v, want unknown or expired", err)
	}
}

func TestCancel(t *testing.T) {
	s, out := startServer(t, func(c *Config) { c.MaxFailures = 1 })
	id, err := client.Request([]string{"true"}, "/", "")
	if err != nil {
		t.Fatal(err)
	}
	code := s.codeFor(t, id)

	if err := client.Cancel(id); err != nil {
		t.Fatal(err)
	}
	waitFor(t, out, id+": cancelled by pid")
	if _, err := client.Exec(id, code, &bytes.Buffer{}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "unknown or expired") {
		t.Errorf("exec after cancel: got %v, want unknown or expired", err)
	}
	if err := client.Cancel(id); err == nil || !strings.Contains(err.Error(), "unknown or expired") {
		t.Errorf("second cancel: got %v, want unknown or expired", err)
	}

	// Cancelling doesn't use up the wrong-code budget (MaxFailures is 1).
	id, err = client.Request([]string{"true"}, "/", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Exec(id, s.codeFor(t, id), &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Errorf("exec after cancels: %v", err)
	}
}

func TestRequestValidation(t *testing.T) {
	startServer(t, nil)
	if _, err := client.Request([]string{"true"}, "/nonexistent-dir", ""); err == nil {
		t.Error("nonexistent cwd accepted")
	}
	if _, err := client.Request([]string{"true"}, "relative", ""); err == nil {
		t.Error("relative cwd accepted")
	}
	if _, err := client.Request(nil, "/", ""); err == nil {
		t.Error("empty command accepted")
	}
}

func TestStartFailure(t *testing.T) {
	s, _ := startServer(t, nil)
	id, err := client.Request([]string{"definitely-not-a-command-xyz"}, "/", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Exec(id, s.codeFor(t, id), &bytes.Buffer{}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "failed to start") {
		t.Errorf("got %v, want failed to start", err)
	}
}

func TestWrongCodeRevokesRequest(t *testing.T) {
	s, out := startServer(t, nil)
	id, err := client.Request([]string{"true"}, "/", "")
	if err != nil {
		t.Fatal(err)
	}
	code := s.codeFor(t, id)
	for i := range 3 {
		_, err := client.Exec(id, wrongCode(code), &bytes.Buffer{}, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "wrong code") {
			t.Fatalf("attempt %d: got %v, want wrong code", i+1, err)
		}
	}
	if !strings.Contains(out.String(), "request revoked") {
		t.Errorf("terminal output missing revocation:\n%s", out.String())
	}
	if _, err := client.Exec(id, code, &bytes.Buffer{}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "unknown or expired") {
		t.Errorf("correct code after revocation: got %v", err)
	}
}

func TestTooManyFailuresDisablesExec(t *testing.T) {
	s, out := startServer(t, func(c *Config) { c.MaxFailures = 2 })
	for range 2 {
		id, err := client.Request([]string{"true"}, "/", "")
		if err != nil {
			t.Fatal(err)
		}
		client.Exec(id, wrongCode(s.codeFor(t, id)), &bytes.Buffer{}, &bytes.Buffer{})
	}
	waitFor(t, out, "exec is disabled until the daemon is restarted")

	id, err := client.Request([]string{"true"}, "/", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Exec(id, s.codeFor(t, id), &bytes.Buffer{}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Errorf("got %v, want disabled", err)
	}
}

func TestExpiry(t *testing.T) {
	s, out := startServer(t, func(c *Config) { c.CodeTTL = 50 * time.Millisecond })
	id, err := client.Request([]string{"true"}, "/", "")
	if err != nil {
		t.Fatal(err)
	}
	code := s.codeFor(t, id)
	waitFor(t, out, id+": expired")
	if _, err := client.Exec(id, code, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Error("expired request ran")
	}
}

func TestClientDisconnectKillsCommand(t *testing.T) {
	s, out := startServer(t, nil)
	id, err := client.Request([]string{"sleep", "30"}, "/", "")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("unix", proto.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	json.NewEncoder(conn).Encode(proto.Request{Op: proto.OpExec, ID: id, Code: s.codeFor(t, id)})
	waitFor(t, out, id+": approved, running")
	conn.Close()
	waitFor(t, out, id+": client disconnected")
}

func TestStalledClientKillsCommand(t *testing.T) {
	s, out := startServer(t, func(c *Config) { c.OutputStall = 200 * time.Millisecond })
	id, err := client.Request([]string{"yes"}, "/", "")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("unix", proto.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Never read, so the daemon's writes block once the socket buffer fills.
	json.NewEncoder(conn).Encode(proto.Request{Op: proto.OpExec, ID: id, Code: s.codeFor(t, id)})
	waitFor(t, out, id+": client stopped reading output")
}

// With stdout and stderr both writing, the writer that finds the stream
// already broken must see the stall too, or it could report the client as gone.
func TestFrameEncoderRepeatsFirstError(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	enc := &frameEncoder{conn: c1, enc: json.NewEncoder(c1)}
	frame := proto.Frame{T: proto.FrameStdout, D: []byte("x")}
	if err := enc.sendOutput(frame, 10*time.Millisecond, nil); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("first send: got %v, want deadline exceeded", err)
	}
	// The client reads again, so only the stored error can fail the next send.
	go io.Copy(io.Discard, c2)
	if err := enc.sendOutput(frame, time.Second, nil); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("second send: got %v, want deadline exceeded", err)
	}
}

func TestShutdownKillsCommand(t *testing.T) {
	s, _, stop := startStoppableServer(t, nil)
	id, err := client.Request([]string{"sh", "-c", "echo started; exec sleep 30"}, "/", "")
	if err != nil {
		t.Fatal(err)
	}
	code := s.codeFor(t, id)
	type result struct {
		exit int
		err  error
	}
	var stdout syncBuffer
	var stderr bytes.Buffer
	res := make(chan result, 1)
	go func() {
		exit, err := client.Exec(id, code, &stdout, &stderr)
		res <- result{exit, err}
	}()
	// Output proves the command started; "approved, running" is logged before.
	waitFor(t, &stdout, "started")
	stop()
	select {
	case r := <-res:
		if r.err != nil {
			t.Fatal(r.err)
		}
		if r.exit != 125 {
			t.Errorf("exit code %d, want 125", r.exit)
		}
		if !strings.Contains(stderr.String(), "daemon shutting down") {
			t.Errorf("stderr %q", stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("exec didn't return after shutdown")
	}
}

func TestRejectsOtherUID(t *testing.T) {
	s, out := startServer(t, nil)
	s.uid = -1
	if _, err := client.Request([]string{"true"}, "/", ""); err == nil {
		t.Error("request from other uid accepted")
	}
	waitFor(t, out, "rejected connection from uid")
}

// fakeNotify installs fake notify-send and wl-copy scripts and turns
// notifications on. notify-send records its args, prints "copy" once the test
// calls click, and on SIGINT logs "closed" and prints "copy" anyway, like a
// click racing with the request leaving pending. wl-copy records its args and
// stdin.
func fakeNotify(t *testing.T, c *Config, dir string) (click func()) {
	t.Helper()
	scripts := map[string]string{
		"notify-send": `#!/bin/sh
d=$(dirname "$0")
trap 'echo closed >>"$d/notify.log"; echo copy; exit 0' INT
printf '%s\0' "$@" >"$d/notify.tmp" && mv "$d/notify.tmp" "$d/notify.args"
while [ ! -e "$d/click" ]; do sleep 0.01; done
echo copy
`,
		"wl-copy": `#!/bin/sh
d=$(dirname "$0")
printf '%s\0' "$@" >"$d/wl-copy.args"
cat >"$d/clipboard"
`,
	}
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	c.Notify = true
	c.NotifySendPath = filepath.Join(dir, "notify-send")
	c.WlCopyPath = filepath.Join(dir, "wl-copy")
	return func() { os.WriteFile(filepath.Join(dir, "click"), nil, 0o644) }
}

func waitForFile(t *testing.T, path string) []byte {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, err := os.ReadFile(path)
		if err == nil {
			return b
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func nulArgs(b []byte) []string {
	return strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
}

func TestNotifyCopy(t *testing.T) {
	for _, notifyCode := range []bool{false, true} {
		t.Run(fmt.Sprintf("NotifyCode=%v", notifyCode), func(t *testing.T) {
			dir := shortTempDir(t)
			var click func()
			s, out := startServer(t, func(c *Config) {
				click = fakeNotify(t, c, dir)
				c.NotifyCode = notifyCode
			})
			id, err := client.Request([]string{"true"}, "/", "")
			if err != nil {
				t.Fatal(err)
			}
			code := s.codeFor(t, id)

			args := nulArgs(waitForFile(t, filepath.Join(dir, "notify.args")))
			var label string
			for _, a := range args {
				if l, ok := strings.CutPrefix(a, "--action=copy="); ok {
					label = l
				}
			}
			body := args[len(args)-1]
			if notifyCode {
				if label != "Copy "+code || !strings.Contains(body, "code: "+code) {
					t.Errorf("label %q, body %q: want the code in both", label, body)
				}
			} else {
				if label != "Copy code" || strings.ContainsAny(label, "0123456789") || strings.Contains(body, "code:") {
					t.Errorf("label %q, body %q: want no code", label, body)
				}
			}

			click()
			waitFor(t, out, id+": code copied to clipboard")
			if got, _ := os.ReadFile(filepath.Join(dir, "clipboard")); string(got) != code {
				t.Errorf("copied %q, want %q", got, code)
			}
			wlArgs := nulArgs(waitForFile(t, filepath.Join(dir, "wl-copy.args")))
			if !slices.Contains(wlArgs, "--sensitive") || slices.Contains(wlArgs, code) {
				t.Errorf("wl-copy args %q", wlArgs)
			}
		})
	}
}

func TestNotifyStopsWhenNotPending(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, s *Server, id string) error
	}{
		{"redeemed", func(t *testing.T, s *Server, id string) error {
			_, err := client.Exec(id, s.codeFor(t, id), &bytes.Buffer{}, &bytes.Buffer{})
			return err
		}},
		{"cancelled", func(t *testing.T, s *Server, id string) error { return client.Cancel(id) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := shortTempDir(t)
			s, out := startServer(t, func(c *Config) { fakeNotify(t, c, dir) })
			id, err := client.Request([]string{"true"}, "/", "")
			if err != nil {
				t.Fatal(err)
			}
			waitForFile(t, filepath.Join(dir, "notify.args"))

			if err := tc.end(t, s, id); err != nil {
				t.Fatal(err)
			}
			// notify-send is interrupted, and its late "copy" is ignored.
			waitFor(t, out, id+": copy ignored: request no longer pending")
			if log, _ := os.ReadFile(filepath.Join(dir, "notify.log")); string(log) != "closed\n" {
				t.Errorf("notify.log %q, want closed", log)
			}
			if _, err := os.Stat(filepath.Join(dir, "clipboard")); err == nil {
				t.Error("code copied after the request was no longer pending")
			}
		})
	}
}

func TestMalformedIDRefused(t *testing.T) {
	_, out := startServer(t, nil)
	for _, id := range []string{"", "nope", "DEADBEEF", "deadbeef  ✔ exited with 0", strings.Repeat("a", 1000)} {
		if err := client.Cancel(id); err == nil || !strings.Contains(err.Error(), "unknown or expired") {
			t.Errorf("cancel %q: got %v", id, err)
		}
		if _, err := client.Exec(id, "0000", &bytes.Buffer{}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "unknown or expired") {
			t.Errorf("exec %q: got %v", id, err)
		}
	}
	waitFor(t, out, "-: exec refused: malformed request id")
	if strings.Contains(out.String(), "aaaa") || strings.Contains(out.String(), "exited with 0") {
		t.Errorf("malformed id echoed:\n%s", out.String())
	}
}
