package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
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
	return startServerWith(t, mod, nil)
}

// approvingView is the log view, but lets requests wait for approval like the
// dashboard does. Tests approve with Server.approve.
type approvingView struct{ view }

func (approvingView) canApprove() bool { return true }

func startApprovingServer(t *testing.T, mod func(*Config)) (*Server, *syncBuffer) {
	t.Helper()
	s, out, _ := startServerWith(t, mod, func(s *Server) { s.ui = approvingView{s.ui} })
	return s, out
}

// startServerWith is startStoppableServer that calls setup on the server
// before it starts serving.
func startServerWith(t *testing.T, mod func(*Config), setup func(*Server)) (*Server, *syncBuffer, func()) {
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
	if setup != nil {
		setup(s)
	}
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
	id, err := client.Request(argv, cwd, "testing", 0)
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

func TestRequestScript(t *testing.T) {
	s, out := startServer(t, nil)
	cwd := shortTempDir(t)

	// The interpreter gets the script as $0, and can read it again.
	script := "#!/bin/sh -e\necho \"$0\" \"$#\"\nwc -l < \"$0\"\npwd\nexit 3\n"
	id, err := client.RequestScript(script, cwd, "testing", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"reason:  testing", "script:  5 lines", "    1  #!/bin/sh -e", "    5  exit 3"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("terminal output missing %q:\n%s", want, out.String())
		}
	}

	var stdout, stderr bytes.Buffer
	exit, err := client.Exec(id, s.codeFor(t, id), &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if exit != 3 {
		t.Errorf("exit code %d, want 3; stderr %q", exit, stderr.String())
	}
	wantCwd, _ := filepath.EvalSymlinks(cwd)
	if got, want := stdout.String(), "/dev/fd/3 0\n5\n"+wantCwd+"\n"; got != want {
		t.Errorf("stdout %q, want %q", got, want)
	}
}

func TestRequestScriptValidation(t *testing.T) {
	startServer(t, nil)
	for script, want := range map[string]string{
		"echo hi\n":          "#! line",
		"#!sh\necho hi\n":    "absolute path",
		"#!\necho hi\n":      "absolute path",
		" #!/bin/sh\necho\n": "#! line",
	} {
		if _, err := client.RequestScript(script, "/", "", 0); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("script %q: got %v, want %q", script, err, want)
		}
	}

	conn, err := net.Dial("unix", proto.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	json.NewEncoder(conn).Encode(proto.Request{Op: proto.OpRequest, Argv: []string{"true"}, Script: "#!/bin/sh\n", Cwd: "/"})
	var resp proto.RequestResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil || resp.OK || !strings.Contains(resp.Error, "not both") {
		t.Errorf("command and script: got %+v, %v", resp, err)
	}
}

func TestScriptArgv(t *testing.T) {
	for script, want := range map[string][]string{
		"#!/bin/sh":                          {"/bin/sh"},
		"#!/bin/sh\necho hi":                 {"/bin/sh"},
		"#! /usr/bin/env  bash -e \necho":    {"/usr/bin/env", "bash -e"},
		"#!/usr/bin/env\t-S uv run --script": {"/usr/bin/env", "-S uv run --script"},
	} {
		got, err := scriptArgv(script)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%q: got %q, %v; want %q", script, got, err, want)
		}
	}
}

func TestCancel(t *testing.T) {
	s, out := startServer(t, func(c *Config) { c.MaxFailures = 1 })
	id, err := client.Request([]string{"true"}, "/", "", 0)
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
	id, err = client.Request([]string{"true"}, "/", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Exec(id, s.codeFor(t, id), &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Errorf("exec after cancels: %v", err)
	}
}

func TestRequestValidation(t *testing.T) {
	startServer(t, nil)
	if _, err := client.Request([]string{"true"}, "/nonexistent-dir", "", 0); err == nil {
		t.Error("nonexistent cwd accepted")
	}
	if _, err := client.Request([]string{"true"}, "relative", "", 0); err == nil {
		t.Error("relative cwd accepted")
	}
	if _, err := client.Request(nil, "/", "", 0); err == nil {
		t.Error("empty command accepted")
	}
}

func TestStartFailure(t *testing.T) {
	s, _ := startServer(t, nil)
	id, err := client.Request([]string{"definitely-not-a-command-xyz"}, "/", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Exec(id, s.codeFor(t, id), &bytes.Buffer{}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "failed to start") {
		t.Errorf("got %v, want failed to start", err)
	}
}

func TestWrongCodeRevokesRequest(t *testing.T) {
	s, out := startServer(t, nil)
	id, err := client.Request([]string{"true"}, "/", "", 0)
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
		id, err := client.Request([]string{"true"}, "/", "", 0)
		if err != nil {
			t.Fatal(err)
		}
		client.Exec(id, wrongCode(s.codeFor(t, id)), &bytes.Buffer{}, &bytes.Buffer{})
	}
	waitFor(t, out, "exec is disabled until the daemon is restarted")

	id, err := client.Request([]string{"true"}, "/", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Exec(id, s.codeFor(t, id), &bytes.Buffer{}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Errorf("got %v, want disabled", err)
	}
}

func TestExpiry(t *testing.T) {
	s, out := startServer(t, func(c *Config) { c.CodeTTL = 50 * time.Millisecond })
	id, err := client.Request([]string{"true"}, "/", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	code := s.codeFor(t, id)
	waitFor(t, out, id+": expired")
	if _, err := client.Exec(id, code, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Error("expired request ran")
	}
}

func TestRequestTTL(t *testing.T) {
	s, out := startServer(t, func(c *Config) { c.MaxCodeTTL = 2 * time.Hour })
	for ttl, want := range map[time.Duration]time.Duration{
		0:                       15 * time.Minute,
		time.Hour:               time.Hour,
		2 * time.Hour:           2 * time.Hour,
		1500 * time.Millisecond: 2 * time.Second,
	} {
		id, err := client.Request([]string{"true"}, "/", "", ttl)
		if err != nil {
			t.Fatalf("ttl %s: %v", ttl, err)
		}
		s.mu.Lock()
		p := s.reqs[id]
		got := p.expires.Sub(p.created)
		s.mu.Unlock()
		if got != want {
			t.Errorf("ttl %s: expires after %s, want %s", ttl, got, want)
		}
	}

	for _, ttl := range []time.Duration{2*time.Hour + time.Second, -time.Hour} {
		if _, err := client.Request([]string{"true"}, "/", "", ttl); err == nil || !strings.Contains(err.Error(), "ttl must be between 1s and 2h0m0s") {
			t.Errorf("ttl %s: got %v, want refused", ttl, err)
		}
	}
	// A TTL too large for a Duration is refused, not wrapped around.
	conn, err := net.Dial("unix", proto.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	json.NewEncoder(conn).Encode(proto.Request{Op: proto.OpRequest, Argv: []string{"true"}, Cwd: "/", TTL: math.MaxInt64})
	var resp proto.RequestResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil || resp.OK || !strings.Contains(resp.Error, "ttl must be between") {
		t.Errorf("huge ttl: %v %+v", err, resp)
	}

	// The request's TTL, not the daemon's default, sets when it expires.
	id, err := client.Request([]string{"true"}, "/", "", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, out, id+": expired")
}

func TestClientDisconnectKillsCommand(t *testing.T) {
	s, out := startServer(t, nil)
	id, err := client.Request([]string{"sleep", "30"}, "/", "", 0)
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
	id, err := client.Request([]string{"yes"}, "/", "", 0)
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
	id, err := client.Request([]string{"sh", "-c", "echo started; exec sleep 30"}, "/", "", 0)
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
	if _, err := client.Request([]string{"true"}, "/", "", 0); err == nil {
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
			id, err := client.Request([]string{"true"}, "/", "", 0)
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
			id, err := client.Request([]string{"true"}, "/", "", 0)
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

func TestRequestWaitApprove(t *testing.T) {
	s, out := startApprovingServer(t, nil)
	var id string
	code, err := client.RequestWait([]string{"sh", "-c", "echo out; exit 3"}, "/", "testing", 0, func(i string) {
		id = i
		s.approve(id)
	})
	if err != nil {
		t.Fatal(err)
	}
	if code != s.codeFor(t, id) {
		t.Errorf("got code %q, want the request's", code)
	}
	waitFor(t, out, id+": approved, waiting for the agent to run it")

	// Approving again does nothing; the request stays pending for exec.
	s.approve(id)
	var stdout bytes.Buffer
	if exit, err := client.Exec(id, code, &stdout, &bytes.Buffer{}); err != nil || exit != 3 || stdout.String() != "out\n" {
		t.Errorf("exec: exit %d, err %v, stdout %q", exit, err, stdout.String())
	}
	if strings.Contains(out.String(), "approve ignored") {
		t.Errorf("second approve noted:\n%s", out.String())
	}
}

func TestRequestWaitDropped(t *testing.T) {
	s, out := startApprovingServer(t, func(c *Config) { c.CodeTTL = 200 * time.Millisecond })
	var id string
	_, err := client.RequestWait([]string{"true"}, "/", "", 0, func(i string) {
		id = i
		s.deny(id)
	})
	if err == nil || err.Error() != "request denied by the user" {
		t.Errorf("deny: got %v", err)
	}
	waitFor(t, out, id+": denied")

	_, err = client.RequestWait([]string{"true"}, "/", "", 0, func(id string) { client.Cancel(id) })
	if err == nil || err.Error() != "request cancelled" {
		t.Errorf("cancel: got %v", err)
	}

	var stdout bytes.Buffer
	_, err = client.RequestWait([]string{"echo", "hi"}, "/", "", 0, func(id string) {
		client.Exec(id, s.codeFor(t, id), &stdout, &bytes.Buffer{})
	})
	if err == nil || err.Error() != "request run with its code by elevator exec" || stdout.String() != "hi\n" {
		t.Errorf("run with code: got %v, exec stdout %q", err, stdout.String())
	}

	_, err = client.RequestWait([]string{"true"}, "/", "", 0, func(string) {})
	if err == nil || err.Error() != "request expired" {
		t.Errorf("expiry: got %v", err)
	}
}

func TestRequestWaitShutdown(t *testing.T) {
	_, _, stop := startServerWith(t, nil, func(s *Server) { s.ui = approvingView{s.ui} })
	_, err := client.RequestWait([]string{"true"}, "/", "", 0, func(string) { stop() })
	if err == nil || err.Error() != "daemon shutting down" {
		t.Errorf("got %v, want daemon shutting down", err)
	}
}

// quietDashboard is the dashboard without the terminal.
type quietDashboard struct{ *dashboard }

func (quietDashboard) start(string) {}
func (quietDashboard) stop()        {}

// A click on Approve hands the waiting client the code, and the dashboard
// shows the request approved until the agent runs it.
func TestDashboardApprovesWaitingRequest(t *testing.T) {
	defer func(old time.Duration) { armDelay = old }(armDelay)
	armDelay = 0
	d := testDashboard(100, 30)
	startServerWith(t, nil, func(s *Server) {
		d.act = s
		s.ui = quietDashboard{d}
	})
	var id string
	code, err := client.RequestWait([]string{"echo", "hi"}, "/", "", 0, func(i string) {
		id = i
		d.clickAction(t, actApprove)
	})
	if err != nil {
		t.Fatal(err)
	}
	rows := d.screen()
	if rowOf(rows, "APPROVED  "+id) < 0 || rowOf(rows, "(approved, waiting for the agent to run it)") < 0 {
		t.Errorf("want the request approved:\n%s", strings.Join(rows, "\n"))
	}
	if slices.ContainsFunc(d.buttons, func(b button) bool { return b.act != actToggle }) {
		t.Errorf("buttons left after approving: %+v", d.buttons)
	}
	var stdout bytes.Buffer
	if exit, err := client.Exec(id, code, &stdout, &bytes.Buffer{}); err != nil || exit != 0 || stdout.String() != "hi\n" {
		t.Fatalf("exec: exit %d, err %v, stdout %q", exit, err, stdout.String())
	}
	if rows := d.screen(); rowOf(rows, "✔ exited with 0") < 0 {
		t.Errorf("Past missing the run:\n%s", strings.Join(rows, "\n"))
	}
}

// A client that stops waiting (e.g. its tool call timed out) leaves the
// request pending: approving no longer works, the code does.
func TestRequestWaitClientLeaves(t *testing.T) {
	s, out := startApprovingServer(t, nil)
	conn, err := net.Dial("unix", proto.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	json.NewEncoder(conn).Encode(proto.Request{Op: proto.OpRequest, Argv: []string{"echo", "hi"}, Cwd: "/", Wait: true})
	var resp proto.RequestResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil || !resp.OK {
		t.Fatalf("request: %v %+v", err, resp)
	}
	conn.Close()
	waitFor(t, out, resp.ID+": the agent stopped waiting")

	s.approve(resp.ID)
	waitFor(t, out, resp.ID+": approve ignored")
	var stdout bytes.Buffer
	if exit, err := client.Exec(resp.ID, s.codeFor(t, resp.ID), &stdout, &bytes.Buffer{}); err != nil || exit != 0 || stdout.String() != "hi\n" {
		t.Errorf("exec with code: exit %d, err %v, stdout %q", exit, err, stdout.String())
	}
}

func TestRequestWaitNeedsDashboard(t *testing.T) {
	s, _ := startServer(t, nil)
	_, err := client.RequestWait([]string{"true"}, "/", "", 0, func(string) { t.Error("request accepted") })
	if err == nil || !strings.Contains(err.Error(), "no dashboard") {
		t.Errorf("got %v, want no dashboard", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.reqs) != 0 {
		t.Errorf("refused request left pending")
	}
}
