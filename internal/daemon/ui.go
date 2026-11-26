package daemon

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// ui writes to the user's terminal. Everything the agent controls (argv, cwd,
// reason, process names, errors) goes through sanitize or quoteArg so it can't
// inject terminal escapes or hide text.
type ui struct {
	mu    sync.Mutex
	w     io.Writer
	color bool
}

func newUI(w io.Writer) *ui {
	color := false
	if f, ok := w.(*os.File); ok && os.Getenv("NO_COLOR") == "" {
		if fi, err := f.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
			color = true
		}
	}
	return &ui{w: w, color: color}
}

func (u *ui) style(sgr, s string) string {
	if !u.color {
		return s
	}
	return "\x1b[" + sgr + "m" + s + "\x1b[0m"
}

func (u *ui) write(s string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	io.WriteString(u.w, s)
}

func (u *ui) started(path string) {
	u.write(fmt.Sprintf("Agent Elevator listening on %s\nRequests and their codes appear here. Keep this terminal out of the agents' reach.\n", sanitize(path)))
}

func (u *ui) event(id, format string, args ...any) {
	msg := sanitize(fmt.Sprintf(format, args...))
	u.write(fmt.Sprintf("[%s] %s: %s\n", time.Now().Format("15:04:05"), sanitize(id), msg))
}

func (u *ui) alert(format string, args ...any) {
	msg := sanitize(fmt.Sprintf(format, args...))
	u.write(u.style("1;31", fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), msg)) + "\n")
}

func (u *ui) request(p *pending) {
	var b strings.Builder
	header := fmt.Sprintf("━━━ request %s  %s ━━━", p.id, time.Now().Format("15:04:05"))
	fmt.Fprintf(&b, "\n%s\n", u.style("1", header))
	if p.reason != "" {
		fmt.Fprintf(&b, "  reason:  %s\n", sanitize(p.reason))
	}
	fmt.Fprintf(&b, "  command: %s\n", u.style("1", quoteArgv(p.argv)))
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

func (s *Server) notify(p *pending) {
	summary := "Agent Elevator request"
	if p.reason != "" {
		summary = truncate(sanitize(p.reason), maxNotifySummary)
	}
	body := truncate(quoteArgv(p.argv), maxNotifyCommand)
	if s.cfg.NotifyCode {
		body += "\ncode: " + p.code
	}
	body += "\nrequest " + p.id

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, s.cfg.NotifySendPath,
		"--app-name=Agent Elevator", "--", summary, markup.Replace(body),
	).CombinedOutput()
	if err != nil {
		s.ui.event(p.id, "notify-send failed: %v %s", err, strings.TrimSpace(string(out)))
	}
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
