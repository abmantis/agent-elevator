package daemon

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// outcome classifies how a request left the active ones.
type outcome int

const (
	outcomeOK      outcome = iota // exited with 0
	outcomeFailed                 // exited non-zero or failed to start
	outcomeKilled                 // process group killed
	outcomeDropped                // never ran: expired, cancelled or revoked
)

// view is the user's terminal. Everything the agent controls (argv, cwd,
// reason, process names, errors) goes through sanitize or quoteArg so it can't
// inject terminal escapes or hide text.
type view interface {
	// start and stop bracket Serve.
	start(socket string)
	stop()
	// request shows a new pending request and its code.
	request(p *pending)
	// running marks a request approved and its command started.
	running(id string)
	// finished marks a request done: its command ended, or it was dropped.
	finished(id string, o outcome, format string, args ...any)
	// event notes something about a request, or the daemon with id "-".
	event(id, format string, args ...any)
	// alert reports a daemon-wide problem.
	alert(format string, args ...any)
	// canApprove reports whether the user can approve requests here, without
	// the code. Only then may a request wait for approval.
	canApprove() bool
	// detached notes that the client waiting for a request's approval left.
	detached(id string)
	// approved marks a request approved in the view, its code sent to the
	// waiting client.
	approved(id string)
}

// actions are what the user can do to a pending request from the view.
type actions interface {
	approve(id string)
	deny(id string)
}

// newView returns the dashboard when w is the foreground terminal, else a log.
func newView(w io.Writer, act actions) view {
	if d := newDashboard(w); d != nil {
		d.act = act
		return d
	}
	return newLogView(w)
}

// logView prints one line per event, for when the daemon has no terminal.
type logView struct {
	mu    sync.Mutex
	w     io.Writer
	color bool
}

func newLogView(w io.Writer) *logView {
	color := false
	if f, ok := w.(*os.File); ok && os.Getenv("NO_COLOR") == "" {
		if fi, err := f.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
			color = true
		}
	}
	return &logView{w: w, color: color}
}

func (u *logView) style(sgr, s string) string {
	if !u.color {
		return s
	}
	return "\x1b[" + sgr + "m" + s + "\x1b[0m"
}

func (u *logView) write(s string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	io.WriteString(u.w, s)
}

func (u *logView) start(path string) {
	u.write(fmt.Sprintf("Agent Elevator listening on %s\nRequests and their codes appear here. Keep this terminal out of the agents' reach.\n", sanitize(path)))
}

func (u *logView) stop() {}

func (u *logView) running(id string) { u.event(id, "approved, running") }

func (u *logView) canApprove() bool { return false }

func (u *logView) detached(id string) {
	u.event(id, "the agent stopped waiting for approval, the code still works")
}

func (u *logView) approved(id string) {
	u.event(id, "approved, waiting for the agent to run it")
}

func (u *logView) finished(id string, _ outcome, format string, args ...any) {
	u.event(id, format, args...)
}

func (u *logView) event(id, format string, args ...any) {
	msg := sanitize(fmt.Sprintf(format, args...))
	u.write(fmt.Sprintf("[%s] %s: %s\n", time.Now().Format("15:04:05"), sanitize(id), msg))
}

func (u *logView) alert(format string, args ...any) {
	msg := sanitize(fmt.Sprintf(format, args...))
	u.write(u.style("1;31", fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), msg)) + "\n")
}

func (u *logView) request(p *pending) {
	var b strings.Builder
	header := fmt.Sprintf("━━━ request %s  %s ━━━", p.id, time.Now().Format("15:04:05"))
	fmt.Fprintf(&b, "\n%s\n", u.style("1", header))
	if p.reason != "" {
		fmt.Fprintf(&b, "  reason:  %s\n", sanitize(p.reason))
	}
	if p.script != "" {
		lines := scriptLines(p.script)
		fmt.Fprintf(&b, "  script:  %s\n", plural(len(lines), "line"))
		numW := len(strconv.Itoa(len(lines)))
		for i, l := range lines {
			fmt.Fprintf(&b, "    %*d  %s\n", numW, i+1, u.style("1", l))
		}
	} else {
		fmt.Fprintf(&b, "  command: %s\n", u.style("1", quoteArgv(p.argv)))
	}
	fmt.Fprintf(&b, "  cwd:     %s\n", quoteArg(p.cwd))
	fmt.Fprintf(&b, "  from:    %s\n", sanitize(p.peer.String()))
	for _, w := range p.warnings {
		fmt.Fprintf(&b, "  %s %s\n", u.style("1;33", "warning:"), sanitize(w))
	}
	b.WriteString("\n  Only share this code if you want to run this command.\n")
	fmt.Fprintf(&b, "  code:    %s  (expires %s)\n", u.style("1;32", p.code), p.expires.Format("15:04:05"))
	fmt.Fprintf(&b, "%s\n\n", u.style("1", strings.Repeat("━", utf8.RuneCountInString(header))))
	u.write(b.String())
}

const (
	maxNotifySummary = 100
	maxNotifyCommand = 200
)

var markup = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// notify shows a notification with a button that copies the code. The code is
// only in the notification (body and button label) with NotifyCode.
func (s *Server) notify(p *pending) {
	summary := "Agent Elevator request"
	if p.reason != "" {
		summary = truncate(sanitize(p.reason), maxNotifySummary)
	}
	body := truncate(quoteArgv(p.argv), maxNotifyCommand)
	if p.script != "" {
		body = "script (" + plural(len(scriptLines(p.script)), "line") + ")"
	}
	label := "Copy code"
	if s.cfg.NotifyCode {
		body += "\ncode: " + p.code
		label = "Copy " + p.code
	}
	body += "\nrequest " + p.id

	// With an action, notify-send waits for a click or dismissal and prints the
	// chosen action. SIGINT makes it close the notification, so once the request
	// is no longer pending the button goes away.
	cmd := exec.CommandContext(p.ctx, s.cfg.NotifySendPath,
		"--app-name=Agent Elevator", "--icon="+s.cfg.NotifyIcon, "--action=copy="+label, "--", summary, markup.Replace(body))
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 5 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err == nil {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if sc.Text() == "copy" {
				s.copyCode(p)
			}
		}
		err = cmd.Wait()
	}
	if err != nil && p.ctx.Err() == nil {
		s.ui.event(p.id, "notify-send failed: %v %s", err, strings.TrimSpace(stderr.String()))
	}
}

// copyCode puts the code on the clipboard, if the request is still pending.
func (s *Server) copyCode(p *pending) {
	if p.ctx.Err() != nil {
		s.ui.event(p.id, "copy ignored: request no longer pending")
		return
	}

	// wl-copy forks a child that serves the clipboard and keeps stderr open
	// until the clipboard changes, so a pipe would block Wait until then.
	errFile, err := os.CreateTemp("", "elevator-wl-copy-")
	if err != nil {
		s.ui.event(p.id, "wl-copy failed: %v", err)
		return
	}
	os.Remove(errFile.Name())
	defer errFile.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// The code goes on stdin, not argv. --sensitive asks clipboard managers to
	// keep it out of their history; --type skips wl-copy's MIME sniffing.
	cmd := exec.CommandContext(ctx, s.cfg.WlCopyPath, "--sensitive", "--type", "text/plain")
	cmd.Stdin = strings.NewReader(p.code)
	cmd.Stderr = errFile
	if err := cmd.Run(); err != nil {
		msg, _ := io.ReadAll(io.NewSectionReader(errFile, 0, 1024))
		s.ui.event(p.id, "wl-copy failed: %v %s", err, strings.TrimSpace(string(msg)))
		return
	}
	s.ui.event(p.id, "code copied to clipboard")
}

// escape replaces invalid UTF-8 and non-printable runes (control, format,
// bidi override, non-ASCII space) with \x, \u or \U escapes. With ansiC it
// also escapes backslash and single quote, for use inside $'...'.
func escape(s string, ansiC bool) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case ansiC && (r == '\\' || r == '\''):
			b.WriteByte('\\')
			b.WriteRune(r)
		case unicode.IsPrint(r):
			b.WriteRune(r)
		case r < 0x80:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r <= 0xffff:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			fmt.Fprintf(&b, `\U%08x`, r)
		}
		i += size
	}
	return b.String()
}

func sanitize(s string) string { return escape(s, false) }

// scriptLines splits script into escaped lines, with tabs expanded to spaces
// (a tab stop every 8 cells) so its indentation shows.
func scriptLines(script string) []string {
	raw := strings.Split(strings.TrimSuffix(script, "\n"), "\n")
	lines := make([]string, len(raw))
	for i, l := range raw {
		var b strings.Builder
		n := 0
		for j, part := range strings.Split(l, "\t") {
			if j > 0 {
				pad := 8 - n%8
				b.WriteString(strings.Repeat(" ", pad))
				n += pad
			}
			s := sanitize(part)
			b.WriteString(s)
			n += cells(s)
		}
		lines[i] = b.String()
	}
	return lines
}

var safeArg = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// quoteArg quotes an argument the way a shell would need it, escaping
// anything non-printable.
func quoteArg(a string) string {
	switch {
	case a == "":
		return "''"
	case safeArg.MatchString(a):
		return a
	case sanitize(a) == a:
		return "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	default:
		return "$'" + escape(a, true) + "'"
	}
}

func quoteArgv(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = quoteArg(a)
	}
	return strings.Join(q, " ")
}
