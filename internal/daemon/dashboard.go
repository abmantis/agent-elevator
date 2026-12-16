package daemon

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

type section int

const (
	secActive section = iota
	secPast
	secNone section = -1
)

const (
	maxPast    = 1000
	maxNotices = 100
	maxNotes   = 20
	// maxHistory is how many past requests are printed on exit.
	maxHistory = 200
	// maxHistoryText bounds the bytes of command and of cwd printed per entry.
	maxHistoryText = 500
	// maxPastCommand bounds the bytes of command kept once a request is past.
	maxPastCommand = 16 << 10
	// maxPastText bounds the bytes of from and of each warning kept once a
	// request is past. Both are short, except from a requester that fakes them.
	maxPastText = 1 << 10
	// maxReason bounds the cells of reason kept; reasonLines the lines shown.
	maxReason   = 2000
	reasonLines = 3
	// pastLines bounds a past command's lines unless Past is expanded.
	pastLines = 3
	// scriptPreview is how many lines of a script show outside its view.
	scriptPreview = 4
	// labelWidth is the width of field labels like "command: ".
	labelWidth = 9
	minWidth   = 40
	minHeight  = 10
)

// Alternate screen, hidden cursor, no autowrap (an overlong line is clipped
// instead of pushing the others down), mouse clicks and wheel reported in SGR
// encoding, and the window title, with the previous one saved and restored.
// Leaving also clears the program status (see programStatus).
const (
	enterScreen = "\x1b[?1049h\x1b[?25l\x1b[?7l\x1b[?1000h\x1b[?1006h\x1b[22;0t\x1b]0;" + appTitle + "\x07"
	leaveScreen = "\x1b]7501;state=clear\x1b\\\x1b[23;0t\x1b[?1006l\x1b[?1000l\x1b[?7h\x1b[?25h\x1b[?1049l"
	appTitle    = "🛗 Agent Elevator"
)

const (
	sgrDim     = "2"
	sgrButton  = "7"
	sgrApprove = "1;7;32"
	sgrDeny    = "1;7;31"
)

// armDelay is how long a request's buttons must stay in place before they
// take clicks, so the agent can't time a request, or move one, to put a
// button under the user's cursor as they click.
var armDelay = time.Second

// contentCol is the 1-based screen column where a section's text starts.
const contentCol = 3

type note struct {
	at  time.Time
	msg string
}

// entry is a request as the dashboard shows it. Its text is already escaped.
type entry struct {
	id       string
	reason   string
	command  string
	cwd      string
	from     string
	warnings []string
	// code is only kept while the request is pending.
	code    string
	created time.Time
	expires time.Time
	started time.Time // zero while pending
	ended   time.Time
	outcome outcome
	result  string
	// commandCut is how many bytes of a past request's command were dropped.
	commandCut int
	notes      []note
	// script holds a script request's lines (see scriptLines), scriptLen how
	// many it has, and scriptCut how many bytes of a past one were dropped.
	script    []string
	scriptLen int
	scriptCut int
	// viewLine is the line of lines with the [ view ] button; viewLines caches
	// the script's view for width viewW.
	viewLine  int
	viewLines [][]seg
	viewW     int
	// waiting is set while the agent waits for the user to approve, approved
	// once they did.
	waiting  bool
	approved bool
	// btnAt is where the buttons were last drawn (row, column); armed is when
	// they take clicks.
	btnAt [2]int
	armed time.Time
	// notice marks a daemon message that isn't about a known request; alert
	// marks a daemon-wide problem. repeat counts identical notices in a row.
	notice bool
	alert  bool
	repeat int
	// lines caches the entry's rendered lines for width linesW.
	lines  [][]seg
	linesW int
}

func (e *entry) addNote(msg string) {
	e.notes = append(e.notes, note{time.Now(), msg})
	if len(e.notes) > maxNotes {
		e.notes = slices.Delete(e.notes, 0, len(e.notes)-maxNotes)
	}
	e.linesW = 0
}

type action int

const (
	actToggle  action = iota // expand or collapse sec
	actApprove               // approve request id
	actDeny                  // deny request id
	actView                  // show the script of request id
	actClose                 // close the script view
)

// button is a clickable region of the last frame.
type button struct {
	row, col0, col1 int // 1-based row, columns [col0, col1)
	act             action
	sec             section
	id              string
	armed           time.Time
}

// dashboard is the full-screen view: active requests (pending and running)
// on top, past ones below. Either can be expanded to fill the window.
type dashboard struct {
	out, in *os.File
	color   bool
	act     actions

	mu       sync.Mutex
	socket   string
	active   []*entry // oldest first, so entries don't move under the reader
	past     []*entry // oldest first, like active
	alertMsg string
	expanded section
	focus    section
	scroll   [2]int
	// selected is the request selected in each section, if any; the keys act
	// on the focused section's. Only the user's keys set it, and it clears
	// when the request leaves the section, so the agent can't put another
	// request under it. reveal scrolls the section to it in the next frame.
	selected [2]string
	reveal   [2]bool
	// confirm is the approve or deny that a first a or d asked to confirm by
	// pressing it again. id is empty if none.
	confirm struct {
		act action
		id  string
	}
	// hint takes the help line's place until the next key.
	hint string
	// viewing is the request whose script fills the window, if any.
	viewing    *entry
	viewScroll int
	viewPage   int
	// pastAtEnd keeps Past scrolled to its end, showing the latest entry,
	// until the user scrolls away from it.
	pastAtEnd bool
	width     int
	height    int
	// From the last frame, for mouse input.
	buttons   []button
	areas     [2][2]int // 1-based first and last row of each section, zero if hidden
	heads     [2][]int  // line of each entry's first line, per section
	maxScroll [2]int
	// wake is when the last frame changes by itself (a button arms), if ever.
	wake time.Time
	// todo holds the actions of pressed buttons, to run without d.mu: they
	// call into the server, which calls back into the view.
	todo []func()
	// prev holds the rows last written, so unchanged rows aren't rewritten
	// (which would clear a text selection in them).
	prev  []string
	prevW int
	// status is the program status last written.
	status string

	redraw chan struct{}
	quit   chan struct{}
	done   chan struct{}
	saved  *syscall.Termios
}

// newDashboard returns a dashboard if w and stdin are the terminal we're in
// the foreground of, else nil.
func newDashboard(w io.Writer) *dashboard {
	out, ok := w.(*os.File)
	if !ok || !isForegroundTerminal(out) || !isForegroundTerminal(os.Stdin) {
		return nil
	}
	d := newDashboardState()
	d.out, d.in = out, os.Stdin
	d.color = os.Getenv("NO_COLOR") == ""
	return d
}

func newDashboardState() *dashboard {
	return &dashboard{
		expanded:  secNone,
		focus:     secActive,
		pastAtEnd: true,
		width:     80,
		height:    24,
		redraw:    make(chan struct{}, 1),
		quit:      make(chan struct{}),
		done:      make(chan struct{}),
	}
}

func (d *dashboard) start(socket string) {
	d.mu.Lock()
	d.socket = sanitize(socket)
	d.mu.Unlock()
	if t, err := getTermios(d.in); err == nil {
		d.saved = t
		raw := *t
		// Keys without Enter and echo. ISIG stays, so Ctrl-C stops the daemon,
		// but Ctrl-Z and Ctrl-\ are off: they'd leave the screen in this mode
		// (and a stopped daemon hangs the agents). No XON/XOFF, so Ctrl-S
		// can't freeze it.
		raw.Lflag &^= syscall.ICANON | syscall.ECHO
		raw.Iflag &^= syscall.IXON
		raw.Cc[syscall.VMIN] = 1
		raw.Cc[syscall.VTIME] = 0
		raw.Cc[syscall.VSUSP] = 0
		raw.Cc[syscall.VQUIT] = 0
		setTermios(d.in, &raw, false)
	}
	io.WriteString(d.out, enterScreen)
	go d.readInput()
	go d.loop()
}

// stopTimeout bounds each wait for the terminal when stopping.
var stopTimeout = 2 * time.Second

// stop restores the terminal and prints the past requests, so a record stays
// in the scrollback.
func (d *dashboard) stop() {
	close(d.quit)
	// Give up on a terminal that doesn't take output, rather than hang.
	stuck := false
	select {
	case <-d.done:
	case <-time.After(stopTimeout):
		stuck = true
	}
	// Restoring the terminal from the background would stop us.
	signal.Ignore(syscall.SIGTTOU)
	d.mu.Lock()
	out := leaveScreen + d.history()
	d.mu.Unlock()
	written := make(chan struct{})
	go func() {
		io.WriteString(d.out, out)
		close(written)
	}()
	select {
	case <-written:
	case <-time.After(stopTimeout):
		stuck = true
	}
	if d.saved != nil {
		// Also drop queued input, like mouse reports, so it doesn't reach the
		// shell. That waits for output to drain, so not on a stuck terminal.
		setTermios(d.in, d.saved, !stuck)
	}
}

// history lists the past requests, oldest first. d.mu must be held.
func (d *dashboard) history() string {
	var b strings.Builder
	b.WriteString("Agent Elevator stopped.\n")
	start := max(len(d.past)-maxHistory, 0)
	if start > 0 {
		fmt.Fprintf(&b, "(%d older entries not shown)\n", start)
	}
	for _, e := range d.past[start:] {
		if e.notice {
			fmt.Fprintf(&b, "[%s] %s\n", e.ended.Format("15:04:05"), e.noticeText())
			continue
		}
		cmd := clipBytes(e.command, maxHistoryText, e.commandCut)
		if e.script != nil {
			cmd = "script (" + plural(e.scriptLen, "line") + ")"
		}
		fmt.Fprintf(&b, "[%s] %s: %s: %s", e.created.Format("15:04:05"), e.id, e.result, cmd)
		if e.cwd != "" {
			fmt.Fprintf(&b, " (in %s)", clipBytes(e.cwd, maxHistoryText, 0))
		}
		b.WriteString("\n")
	}
	return b.String()
}

// runePrefix cuts s to at most n bytes, on a rune boundary.
func runePrefix(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// clipBytes cuts s to at most n bytes and notes how many are missing,
// counting more that were cut before.
func clipBytes(s string, n, more int) string {
	p := runePrefix(s, n)
	if more += len(s) - len(p); more > 0 {
		p += fmt.Sprintf(" … (%d more bytes)", more)
	}
	return p
}

// changed schedules a redraw.
func (d *dashboard) changed() {
	select {
	case d.redraw <- struct{}{}:
	default:
	}
}

func (d *dashboard) loop() {
	defer close(d.done)
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	for {
		d.draw()
		var wake <-chan time.Time
		d.mu.Lock()
		if !d.wake.IsZero() {
			wake = time.After(time.Until(d.wake))
		}
		d.mu.Unlock()
		select {
		case <-d.quit:
			return
		case <-d.redraw:
		case <-winch:
		case <-wake:
		}
	}
}

// draw renders a frame. The terminal write happens without d.mu, so a stuck
// terminal can't block the daemon.
func (d *dashboard) draw() {
	w, h, err := termSize(d.out)
	if err != nil || w <= 0 || h <= 0 {
		w, h = 80, 24
	}
	d.mu.Lock()
	d.width, d.height = w, h
	frame := d.encode(d.frame())
	if s := d.programStatus(); s != d.status {
		d.status = s
		frame = append(frame, s...)
	}
	d.mu.Unlock()
	if len(frame) > 0 {
		d.out.Write(frame)
	}
}

// programStatus is the dashboard's report in the Program Status Protocol
// (OSC 7501), which terminals like Rex use to flag a tab that needs the
// user: blocked while a request waits for the user, idle otherwise. d.mu must
// be held.
func (d *dashboard) programStatus() string {
	n := 0
	for _, e := range d.active {
		if e.started.IsZero() && !e.approved {
			n++
		}
	}
	if n == 0 {
		return "\x1b]7501;state=idle:app=agent-elevator\x1b\\"
	}
	msg := base64.StdEncoding.EncodeToString([]byte(plural(n, "request") + " waiting for approval"))
	return "\x1b]7501;state=blocked:kind=permission:app=agent-elevator:msg=" + msg + "\x1b\\"
}

func (d *dashboard) request(p *pending) {
	e := &entry{
		id:      p.id,
		reason:  shortReason(p.reason),
		command: quoteArgv(p.argv),
		cwd:     quoteArg(p.cwd),
		from:    sanitize(p.peer.String()),
		code:    p.code,
		created: p.created,
		expires: p.expires,
		waiting: p.waiting,
	}
	if p.script != "" {
		e.command = ""
		e.script = scriptLines(p.script)
		e.scriptLen = len(e.script)
	}
	for _, w := range p.warnings {
		e.warnings = append(e.warnings, sanitize(w))
	}
	d.mu.Lock()
	d.active = append(d.active, e)
	d.mu.Unlock()
	d.changed()
}

// shortReason escapes the reason, collapses runs of white space (padding
// could otherwise push the rest of the request out of view) and bounds it.
func shortReason(reason string) string {
	s, _, cut := clipText(sanitize(reason), maxReason)
	s = strings.Join(strings.Fields(s), " ")
	if cut {
		s += "…"
	}
	return strings.Clone(s)
}

func (d *dashboard) canApprove() bool { return true }

func (d *dashboard) detached(id string) {
	d.mu.Lock()
	if i := d.activeIndex(id); i >= 0 {
		e := d.active[i]
		e.waiting = false
		e.addNote("the agent stopped waiting for approval, the code still works")
	}
	d.mu.Unlock()
	d.changed()
}

func (d *dashboard) approved(id string) {
	d.mu.Lock()
	if i := d.activeIndex(id); i >= 0 {
		e := d.active[i]
		e.waiting, e.approved = false, true
	}
	d.mu.Unlock()
	d.changed()
}

func (d *dashboard) running(id string) {
	d.mu.Lock()
	if i := d.activeIndex(id); i >= 0 {
		e := d.active[i]
		e.started = time.Now()
		e.code = ""
		e.linesW = 0
	}
	d.mu.Unlock()
	d.changed()
}

func (d *dashboard) finished(id string, o outcome, format string, args ...any) {
	msg := sanitize(fmt.Sprintf(format, args...))
	d.mu.Lock()
	var e *entry
	if i := d.activeIndex(id); i >= 0 {
		e = d.active[i]
		d.active = slices.Delete(d.active, i, i+1)
		if d.selected[secActive] == id {
			d.selected[secActive] = ""
		}
	} else {
		e = &entry{id: sanitize(id)}
	}
	e.code = ""
	if p := runePrefix(e.command, maxPastCommand); len(p) < len(e.command) {
		e.commandCut = len(e.command) - len(p)
		e.command = strings.Clone(p)
	}
	if e.script != nil {
		e.script, e.scriptCut = cutLines(e.script, maxPastCommand)
		e.viewW = 0
	}
	e.from = pastText(e.from)
	for i, w := range e.warnings {
		e.warnings[i] = pastText(w)
	}
	e.ended, e.outcome, e.result = time.Now(), o, msg
	e.linesW = 0
	d.addPast(e)
	d.mu.Unlock()
	d.changed()
}

// cutLines keeps the first n bytes of lines, and says how many it dropped.
func cutLines(lines []string, n int) ([]string, int) {
	for i, l := range lines {
		if len(l) <= n {
			n -= len(l)
			continue
		}
		kept := slices.Clone(lines[:i])
		p := runePrefix(l, n)
		if p != "" {
			kept = append(kept, strings.Clone(p))
		}
		cut := len(l) - len(p)
		for _, r := range lines[i+1:] {
			cut += len(r)
		}
		return kept, cut
	}
	return lines, 0
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// pastText cuts s to maxPastText bytes, ending in "…" if anything was cut.
func pastText(s string) string {
	if p := runePrefix(s, maxPastText); len(p) < len(s) {
		return p + "…"
	}
	return s
}

func (d *dashboard) event(id, format string, args ...any) {
	msg := sanitize(fmt.Sprintf(format, args...))
	d.mu.Lock()
	if e := d.find(id); e != nil {
		e.addNote(msg)
	} else {
		if id != "-" {
			msg = sanitize(id) + ": " + msg
		}
		d.addNotice(msg, false)
	}
	d.mu.Unlock()
	d.changed()
}

func (d *dashboard) alert(format string, args ...any) {
	msg := sanitize(fmt.Sprintf(format, args...))
	d.mu.Lock()
	d.alertMsg = msg
	d.addNotice(msg, true)
	d.mu.Unlock()
	d.changed()
}

func (d *dashboard) activeIndex(id string) int {
	return slices.IndexFunc(d.active, func(e *entry) bool { return e.id == id })
}

// find returns the active or past request with id.
func (d *dashboard) find(id string) *entry {
	if i := d.activeIndex(id); i >= 0 {
		return d.active[i]
	}
	if i := slices.IndexFunc(d.past, func(e *entry) bool { return !e.notice && e.id == id }); i >= 0 {
		return d.past[i]
	}
	return nil
}

// addNotice adds a daemon message to Past, or counts it if it repeats the
// last one.
func (d *dashboard) addNotice(msg string, alert bool) {
	if len(d.past) > 0 {
		if p := d.past[len(d.past)-1]; p.notice && p.alert == alert && p.result == msg {
			p.repeat++
			p.ended = time.Now()
			p.linesW = 0
			return
		}
	}
	d.addPast(&entry{notice: true, alert: alert, ended: time.Now(), result: msg, repeat: 1})
}

// addPast puts e at the end of Past. Requests and notices have their own limits,
// so a flood of notices can't push the requests out.
func (d *dashboard) addPast(e *entry) {
	d.past = append(d.past, e)
	limit := maxPast
	if e.notice {
		limit = maxNotices
	}
	n := 0
	for i, p := range slices.Backward(d.past) {
		if p.notice != e.notice {
			continue
		}
		if n++; n > limit {
			d.past = slices.Delete(d.past, i, i+1)
			break
		}
	}
}

func (e *entry) noticeText() string {
	if e.repeat > 1 {
		return fmt.Sprintf("%s (%d times)", e.result, e.repeat)
	}
	return e.result
}

// Rendering. A frame is a list of rows, each made of styled segments.

type seg struct{ text, sgr string }

// row is one screen row: left is drawn from the first column and right flush
// with the right edge, so borders stay in place whatever width the terminal
// gives the text on the left.
type row struct{ left, right []seg }

// block is one entry's lines in a section: an optional blank line, an
// optional head that changes every frame, the cached body, and for a pending
// request its code line, which box lays out with the buttons.
type block struct {
	gap  bool
	head []seg
	body [][]seg
	code *entry
	// view is the request whose body line viewLine gets a [ view ] button.
	view *entry
	// sel marks the selected request.
	sel bool
}

func (b block) len() int {
	n := len(b.body)
	if b.gap {
		n++
	}
	if b.head != nil {
		n++
	}
	if b.code != nil {
		n++
	}
	return n
}

// viewRow returns the line with the [ view ] button, or -1.
func (b block) viewRow() int {
	if b.view == nil {
		return -1
	}
	i := b.view.viewLine
	if b.gap {
		i++
	}
	if b.head != nil {
		i++
	}
	return i
}

func (b block) line(i int) []seg {
	if b.gap {
		if i == 0 {
			return nil
		}
		i--
	}
	if b.head != nil {
		if i == 0 {
			return b.head
		}
		i--
	}
	if i == len(b.body) {
		return nil // the code line
	}
	return b.body[i]
}

// cells is the width of s, an escaped string, counting non-ASCII runes as two
// cells: at least what a terminal draws. Lines wrapped by this never overflow,
// so no agent-controlled text gets clipped.
func cells(s string) int {
	n := 0
	for _, r := range s {
		n += runeCells(r)
	}
	return n
}

func runeCells(r rune) int {
	if r < utf8.RuneSelf {
		return 1
	}
	return 2
}

// clipText returns the longest prefix of s that fits in w cells, its width,
// and whether anything was cut. It only looks at that prefix.
func clipText(s string, w int) (string, int, bool) {
	n := 0
	for i, r := range s {
		if n+runeCells(r) > w {
			return s[:i], n, true
		}
		n += runeCells(r)
	}
	return s, n, false
}

// wrap splits s into lines of at most w cells. With words it breaks after the
// last space that fits, else anywhere, so commands show exactly as they are.
func wrap(s string, w int, words bool) []string {
	w = max(w, 2)
	var lines []string
	start, n, space := 0, 0, -1
	for i, r := range s {
		c := runeCells(r)
		if n+c > w {
			cut := i
			if words && space > start {
				cut = space
			}
			lines = append(lines, s[start:cut])
			start, n, space = cut, cells(s[cut:i]), -1
			if n+c > w {
				lines = append(lines, s[start:i])
				start, n = i, 0
			}
		}
		n += c
		if r == ' ' {
			space = i + 1
		}
	}
	return append(lines, s[start:])
}

// ellipsize ends s with "…", cutting it to fit in w cells.
func ellipsize(s string, w int) string {
	p, _, _ := clipText(s, w-2)
	return p + "…"
}

// clipSegs shortens segs to w cells, ending in "…" if anything was cut.
func clipSegs(segs []seg, w int) []seg {
	var out []seg
	for _, s := range segs {
		p, n, cut := clipText(s.text, w)
		if !cut {
			out = append(out, s)
			w -= n
			continue
		}
		if w > 2 {
			out = append(out, seg{ellipsize(p, w), s.sgr})
		}
		break
	}
	return out
}

func segsLen(segs []seg) int {
	n := 0
	for _, s := range segs {
		n += utf8.RuneCountInString(s.text)
	}
	return n
}

// frame lays out the screen. d.mu must be held.
// Nothing on screen changes with time alone, except buttons arming within
// armDelay of appearing or moving: rewriting a row would clear a text
// selection in some terminals, so the code must stay put to be copied.
func (d *dashboard) frame() []row {
	d.buttons = d.buttons[:0]
	d.wake = time.Time{}
	d.areas = [2][2]int{}
	defer d.disarmHidden()
	if d.width < minWidth || d.height < minHeight {
		rows := []row{
			{left: clipSegs([]seg{{"Terminal too small for Agent Elevator.", "1"}}, d.width)},
			{left: clipSegs([]seg{{fmt.Sprintf("Needs %dx%d, is %dx%d.", minWidth, minHeight, d.width, d.height), ""}}, d.width)},
		}
		return rows[:min(len(rows), d.height)]
	}

	rows := []row{d.header()}
	if d.alertMsg != "" {
		rows = append(rows, row{left: clipSegs([]seg{{" " + d.alertMsg, "1;31"}}, d.width)})
	}
	avail := d.height - len(rows) - 1
	top := len(rows)
	switch {
	case d.viewing != nil:
		rows = append(rows, d.scriptBox(top, avail)...)
	case d.expanded == secNone:
		half := (avail + 1) / 2
		rows = append(rows, d.box(secActive, top, half)...)
		rows = append(rows, d.box(secPast, top+half, avail-half)...)
	default:
		rows = append(rows, d.box(d.expanded, top, avail)...)
	}
	// A request that lost its button since the first key press can't be
	// confirmed.
	if d.confirm.id != "" && d.keyButton(d.confirm.act, d.confirm.id) < 0 {
		d.confirm.id = ""
	}
	rows = append(rows, row{left: clipSegs([]seg{d.helpLine()}, d.width)})
	return rows
}

// helpLine is the last row: what the keys do, or what the last one did.
// d.mu must be held.
func (d *dashboard) helpLine() seg {
	switch {
	case d.confirm.id != "":
		k, verb := keyFor(d.confirm.act)
		return seg{fmt.Sprintf(" press %s again to %s %s, any other key cancels", k, verb, d.confirm.id), "1;33"}
	case d.hint != "":
		return seg{" " + d.hint, "33"}
	case d.viewing != nil:
		return seg{" esc/q close  j/k scroll  g/G top/end  shift+drag select", sgrDim}
	}
	acts, expand := "aa approve  dd deny  v view", "e expand"
	if d.focus == secPast {
		acts = "v view"
	}
	if d.expanded != secNone {
		expand = "e collapse"
	}
	return seg{" j/k select  " + acts + "  " + expand + "  tab switch  n/N next/prev  g/G top/end  shift+drag select", sgrDim}
}

func keyFor(act action) (key, verb string) {
	if act == actApprove {
		return "a", "approve"
	}
	return "d", "deny"
}

func (d *dashboard) header() row {
	pending, running := 0, 0
	for _, e := range d.active {
		if e.started.IsZero() {
			pending++
		} else {
			running++
		}
	}
	var right []seg
	if pending > 0 {
		right = append(right, seg{fmt.Sprintf("%d pending", pending), "1;33"}, seg{" ", ""})
	}
	if running > 0 {
		right = append(right, seg{"  ", ""}, seg{fmt.Sprintf("%d running", running), "1;36"}, seg{" ", ""})
	}
	left := clipSegs([]seg{{" " + appTitle + " ", "1;7"}, {" " + d.socket, sgrDim}}, d.width-segsLen(right)-1)
	return row{left, right}
}

// box draws section sec on h rows from 0-based row top.
func (d *dashboard) box(sec section, top, h int) []row {
	if h <= 0 {
		return nil
	}
	border := sgrDim
	if d.focus == sec {
		border = "1;36"
	}
	title, n := " Active", len(d.active)
	if sec == secPast {
		title, n = " Past", len(d.past)
	}
	title += fmt.Sprintf(" (%d) ", n)
	label := "[ expand ]"
	if d.expanded == sec {
		label = "[ collapse ]"
	}

	rows := []row{d.boxTop(title, label, border, button{row: top + 1, act: actToggle, sec: sec})}
	d.areas[sec] = [2]int{top + 1, top + h}
	if h == 1 {
		return rows
	}

	cw := d.width - 4
	var blocks []block
	if sec == secActive {
		blocks = d.activeBlocks(cw)
	} else {
		blocks = d.pastBlocks(cw)
	}
	total := 0
	d.heads[sec] = d.heads[sec][:0]
	for _, b := range blocks {
		if b.gap {
			total++
		}
		d.heads[sec] = append(d.heads[sec], total)
		total += b.len()
		if b.gap {
			total--
		}
	}
	inner := h - 2
	maxScroll := max(total-inner, 0)
	if sec == secPast && d.pastAtEnd {
		d.scroll[sec] = maxScroll
	}
	revealed := false
	if d.reveal[sec] {
		d.reveal[sec] = false
		if i := d.selIndex(sec); i >= 0 {
			first, end := d.heads[sec][i], d.heads[sec][i]+blocks[i].len()
			if blocks[i].gap {
				end--
			}
			switch {
			case end-first > inner || first < d.scroll[sec]:
				d.scroll[sec] = first
			case end > d.scroll[sec]+inner:
				d.scroll[sec] = end - inner
			}
			revealed = true
		}
	}
	d.scroll[sec] = min(max(d.scroll[sec], 0), maxScroll)
	d.maxScroll[sec] = maxScroll
	if sec == secPast && revealed {
		d.pastAtEnd = d.scroll[sec] >= maxScroll
	}
	marker := sgrDim
	if d.focus == sec {
		marker = "1;36"
	}
	off := d.scroll[sec]
	bi, li := 0, off
	for bi < len(blocks) && li >= blocks[bi].len() {
		li -= blocks[bi].len()
		bi++
	}
	for range inner {
		r := row{left: []seg{{"│ ", border}}, right: []seg{{" │", border}}}
		if bi < len(blocks) {
			if b := blocks[bi]; b.sel && (!b.gap || li > 0) {
				r.left = []seg{{"│", border}, {"▌", marker}}
			}
			if b := blocks[bi]; b.code != nil && li == b.len()-1 {
				r.left = append(r.left, d.codeLine(b.code, cw, top+1+len(rows))...)
			} else if li == b.viewRow() {
				r.left = append(r.left, d.viewButton(b.line(li), b.view, cw, top+1+len(rows))...)
			} else {
				r.left = append(r.left, clipSegs(b.line(li), cw)...)
			}
			if li++; li >= blocks[bi].len() {
				bi, li = bi+1, 0
			}
		}
		rows = append(rows, r)
	}
	return append(rows, d.boxBottom(off, inner, total, border))
}

// boxTop is a box's top border with title, and the button b labelled label at
// its right end. d.mu must be held.
func (d *dashboard) boxTop(title, label, border string, b button) row {
	right := []seg{{label, sgrButton}, {"─┐", border}}
	fill := d.width - 2 - len(title) - segsLen(right)
	b.col0 = d.width - segsLen(right) + 1
	b.col1 = b.col0 + len(label)
	d.buttons = append(d.buttons, b)
	return row{
		left:  []seg{{"┌─", border}, {title, "1"}, {strings.Repeat("─", max(fill, 0)), border}},
		right: right,
	}
}

// boxBottom is a box's bottom border, saying which of total lines show if
// not all do: inner of them from off.
func (d *dashboard) boxBottom(off, inner, total int, border string) row {
	info, infoSGR := "", border
	if total > inner {
		info = fmt.Sprintf(" lines %d-%d of %d ", off+1, off+inner, total)
		if off+inner < total {
			info = fmt.Sprintf(" lines %d-%d of %d, more below ", off+1, off+inner, total)
			infoSGR = "1;33"
		}
	}
	right := []seg{{info, infoSGR}, {"─┘", border}}
	fill := d.width - 1 - segsLen(right)
	return row{left: []seg{{"└" + strings.Repeat("─", max(fill, 0)), border}}, right: right}
}

// scriptBox shows the script of the viewed request in full, with line
// numbers, on h rows from 0-based row top. d.mu must be held.
func (d *dashboard) scriptBox(top, h int) []row {
	e := d.viewing
	const border = "1;36"
	title := fmt.Sprintf(" Script of %s (%s) ", e.id, plural(e.scriptLen, "line"))
	rows := []row{d.boxTop(title, "[ close ]", border, button{row: top + 1, act: actClose})}
	lines := e.scriptView(d.width - 4)
	inner := max(h-2, 0)
	d.viewScroll = min(max(d.viewScroll, 0), max(len(lines)-inner, 0))
	d.viewPage = max(inner-1, 1)
	for i := range inner {
		r := row{left: []seg{{"│ ", border}}, right: []seg{{" │", border}}}
		if j := d.viewScroll + i; j < len(lines) {
			r.left = append(r.left, lines[j]...)
		}
		rows = append(rows, r)
	}
	return append(rows, d.boxBottom(d.viewScroll, inner, len(lines), border))
}

// scriptView is the script with line numbers, wrapped to w cells.
func (e *entry) scriptView(w int) [][]seg {
	if e.viewW == w {
		return e.viewLines
	}
	numW := len(strconv.Itoa(len(e.script)))
	blank := strings.Repeat(" ", numW+2)
	var lines [][]seg
	for i, l := range e.script {
		num := fmt.Sprintf("%*d  ", numW, i+1)
		for _, part := range wrap(l, w-len(blank), false) {
			lines = append(lines, []seg{{num, sgrDim}, {part, ""}})
			num = blank
		}
	}
	if e.scriptCut > 0 {
		lines = append(lines, []seg{{fmt.Sprintf("(%d more bytes not kept)", e.scriptCut), sgrDim}})
	}
	e.viewLines, e.viewW = lines, w
	return lines
}

// viewButton adds a [ view ] button to line, on screen row y, if it fits in
// w cells. Viewing changes nothing, so it needs no arming. d.mu must be held.
func (d *dashboard) viewButton(line []seg, e *entry, w, y int) []seg {
	const label = "[ (v)iew ]"
	segs := clipSegs(slices.Concat(line, []seg{{"   ", ""}, {label, sgrButton}}), w)
	if n := len(segs); n > 0 && segs[n-1].text == label {
		col0 := contentCol + segsLen(segs[:n-1])
		d.buttons = append(d.buttons, button{row: y, col0: col0, col1: col0 + len(label), act: actView, id: e.id})
	}
	return segs
}

func (d *dashboard) activeBlocks(w int) []block {
	if len(d.active) == 0 {
		return []block{{body: [][]seg{{{"No pending or running requests.", sgrDim}}}}}
	}
	blocks := make([]block, len(d.active))
	for i, e := range d.active {
		blocks[i] = block{gap: i > 0, head: e.activeHead(w), body: e.body(w, false, false), sel: e.id == d.selected[secActive]}
		if e.script != nil {
			blocks[i].view = e
		}
		if e.started.IsZero() {
			blocks[i].code = e
		}
	}
	return blocks
}

// disarmHidden forgets where the buttons of requests without any in this
// frame were, so they re-arm when they show again, even in the same place.
// d.mu must be held.
func (d *dashboard) disarmHidden() {
	for _, e := range d.active {
		if !slices.ContainsFunc(d.buttons, func(b button) bool { return b.id == e.id && (b.act == actApprove || b.act == actDeny) }) {
			e.btnAt = [2]int{}
		}
	}
}

// codeLine shows a pending request's code on screen row y, with a Deny
// button, and an Approve one while the agent waits for it. Once approved, it
// shows that instead. The buttons take clicks once they have stayed in place
// for armDelay; until then they're dim. d.mu must be held.
func (d *dashboard) codeLine(e *entry, w, y int) []seg {
	type btn struct {
		i     int
		act   action
		label string
		sgr   string
	}
	segs := []seg{{"code for " + e.id + ": ", "1"}, {e.code, "1;32"}}
	if e.approved {
		return clipSegs(append(segs, seg{"   (approved, waiting for the agent to run it)", sgrDim}), w)
	}
	var btns []btn
	add := func(act action, label, sgr string) {
		segs = append(segs, seg{"   ", ""})
		btns = append(btns, btn{len(segs), act, label, sgr})
		segs = append(segs, seg{label, sgrDim})
	}
	if e.waiting {
		add(actApprove, "[ (a)pprove ]", sgrApprove)
	} else {
		segs = append(segs, seg{"   (not waited)", sgrDim})
	}
	add(actDeny, "[ (d)eny ]", sgrDeny)
	segs = clipSegs(segs, w)
	for i, b := range btns {
		if b.i >= len(segs) || segs[b.i].text != b.label {
			btns = btns[:i] // cut off
			break
		}
	}
	if len(btns) == 0 {
		return segs
	}

	now := time.Now()
	if at := [2]int{y, contentCol + segsLen(segs[:btns[0].i])}; at != e.btnAt {
		e.btnAt, e.armed = at, now.Add(armDelay)
	}
	armed := !now.Before(e.armed)
	if !armed && (d.wake.IsZero() || e.armed.Before(d.wake)) {
		d.wake = e.armed
	}
	for _, b := range btns {
		if armed {
			segs[b.i].sgr = b.sgr
		}
		col0 := contentCol + segsLen(segs[:b.i])
		d.buttons = append(d.buttons, button{row: y, col0: col0, col1: col0 + len(b.label), act: b.act, id: e.id, armed: e.armed})
	}
	return segs
}

func (e *entry) activeHead(w int) []seg {
	at := seg{e.created.Format("15:04:05") + "  ", sgrDim}
	if e.started.IsZero() {
		state, sgr := "PENDING", "1;33"
		if e.approved {
			state, sgr = "APPROVED", "1;32"
		}
		segs := []seg{at, {state, sgr}, {"  " + e.id, "1"}, {"   expires " + e.expires.Format("15:04:05"), sgrDim}}
		if e.waiting {
			segs = append(segs, seg{"   agent waiting for approval", "36"})
		}
		return clipSegs(segs, w)
	}
	return clipSegs([]seg{at, {"RUNNING", "1;36"}, {"  " + e.id, "1"}}, w)
}

// body shows every field in full, wrapped: the user approves what they see
// in Active. A pending request's block ends with its code line (see
// codeLine), after everything it approves; a running one has its start time
// there instead, so entries keep their height and don't move. A past request
// has neither, and with clip its command is cut to pastLines lines.
func (e *entry) body(w int, past, clip bool) [][]seg {
	key := w
	if past && !clip {
		key = -w
	}
	if e.linesW == key {
		return e.lines
	}
	var lines [][]seg
	field := func(label, labelSGR string, values []string, sgr string) {
		for i, v := range values {
			if i > 0 {
				label = ""
			}
			lines = append(lines, []seg{{fmt.Sprintf("%-*s", labelWidth, label), labelSGR}, {v, sgr}})
		}
	}
	vw := w - labelWidth
	if e.reason != "" {
		r := wrap(e.reason, vw, true)
		if len(r) > reasonLines {
			r = r[:reasonLines]
			r[reasonLines-1] = ellipsize(r[reasonLines-1], vw)
		}
		field("reason:", sgrDim, r, "")
	}
	if e.command != "" {
		cmd := wrap(e.command, vw, false)
		if past && clip && len(cmd) > pastLines {
			more := len(cmd) - pastLines
			cmd = cmd[:pastLines]
			cmd[pastLines-1] = ellipsize(cmd[pastLines-1], vw)
			field("command:", sgrDim, cmd, "1")
			field("", "", []string{fmt.Sprintf("(%d more lines, expand Past to see them)", more)}, sgrDim)
		} else {
			field("command:", sgrDim, cmd, "1")
			if e.commandCut > 0 {
				field("", "", []string{fmt.Sprintf("(%d more bytes not kept)", e.commandCut)}, sgrDim)
			}
		}
	}
	if e.script != nil {
		// The script shows in full in its view; here the first lines.
		lines = append(lines, []seg{{fmt.Sprintf("%-*s", labelWidth, "script:"), sgrDim}, {plural(e.scriptLen, "line"), sgrDim}})
		e.viewLine = len(lines) - 1
		n := min(len(e.script), scriptPreview)
		for _, l := range e.script[:n] {
			if _, _, cut := clipText(l, vw); cut {
				l = ellipsize(l, vw)
			}
			field("", "", []string{l}, "1")
		}
		if more := e.scriptLen - n; more > 0 {
			field("", "", []string{"(" + plural(more, "more line") + ", view to see them)"}, sgrDim)
		}
	}
	if e.cwd != "" {
		field("cwd:", sgrDim, wrap(e.cwd, vw, false), "")
	}
	if e.from != "" {
		field("from:", sgrDim, wrap(e.from, vw, false), "")
	}
	for _, wr := range e.warnings {
		field("warning:", "1;33", wrap(wr, vw, true), "33")
	}
	for _, n := range e.notes {
		field("note:", sgrDim, wrap(n.at.Format("15:04:05")+" "+n.msg, vw, true), "")
	}
	if !past && !e.started.IsZero() {
		field("started:", sgrDim, []string{e.started.Format("15:04:05")}, "")
	}
	e.lines, e.linesW = lines, key
	return lines
}

// pastBlocks shows past requests like Active, with the result in place of
// the state. Unless Past is expanded, commands are cut to pastLines lines.
func (d *dashboard) pastBlocks(w int) []block {
	if len(d.past) == 0 {
		return []block{{body: [][]seg{{{"Nothing yet.", sgrDim}}}}}
	}
	blocks := make([]block, len(d.past))
	clip := d.expanded != secPast
	for i, e := range d.past {
		blocks[i] = block{gap: i > 0, head: e.pastHead(w), sel: !e.notice && e.id == d.selected[secPast]}
		if !e.notice {
			blocks[i].body = e.body(w, true, clip)
		}
		if e.script != nil {
			blocks[i].view = e
		}
	}
	return blocks
}

// pastHead shows a request's request time and result, or a notice in one line
// with its own time.
func (e *entry) pastHead(w int) []seg {
	if e.notice {
		sgr := "33"
		if e.alert {
			sgr = "1;31"
		}
		return clipSegs([]seg{{e.ended.Format("15:04:05") + "  ", sgrDim}, {e.noticeText(), sgr}}, w)
	}
	mark, sgr := "✘ ", "31"
	switch e.outcome {
	case outcomeOK:
		mark, sgr = "✔ ", "32"
	case outcomeDropped:
		mark, sgr = "○ ", sgrDim
	}
	return clipSegs([]seg{{e.created.Format("15:04:05") + "  ", sgrDim}, {e.id + "  ", "1"}, {mark + e.result, sgr}}, w)
}

// encode turns rows into terminal output, as one synchronized update of the
// rows that changed since the last call. d.mu must be held.
func (d *dashboard) encode(rows []row) []byte {
	full := d.prevW != d.width || len(d.prev) != d.height
	if full {
		d.prev, d.prevW = make([]string, d.height), d.width
	}
	var b bytes.Buffer
	for i := range d.height {
		var r bytes.Buffer
		fmt.Fprintf(&r, "\x1b[%d;1H\x1b[2K", i+1)
		if i < len(rows) {
			d.writeSegs(&r, rows[i].left)
			if right := rows[i].right; len(right) > 0 {
				fmt.Fprintf(&r, "\x1b[%d;%dH", i+1, max(d.width-segsLen(right)+1, 1))
				d.writeSegs(&r, right)
			}
		}
		if !full && r.String() == d.prev[i] {
			continue
		}
		d.prev[i] = r.String()
		b.Write(r.Bytes())
	}
	if b.Len() == 0 {
		return nil
	}
	return slices.Concat([]byte("\x1b[?2026h"), b.Bytes(), []byte("\x1b[?2026l"))
}

func (d *dashboard) writeSegs(b *bytes.Buffer, segs []seg) {
	for _, s := range segs {
		if d.color && s.sgr != "" {
			b.WriteString("\x1b[" + s.sgr + "m" + s.text + "\x1b[0m")
		} else {
			b.WriteString(s.text)
		}
	}
}

// Input.

func (d *dashboard) readInput() {
	buf := make([]byte, 256)
	var rest []byte
	for {
		n, err := d.in.Read(buf)
		if err != nil {
			return
		}
		d.mu.Lock()
		rest = slices.Clone(d.input(append(rest, buf[:n]...)))
		todo := d.todo
		d.todo = nil
		d.mu.Unlock()
		for _, f := range todo {
			f()
		}
		d.changed()
	}
}

// input handles the keys and mouse reports in b. It returns an escape
// sequence cut off at the end of b, for the next read to complete. A lone ESC
// is the Esc key when it arrives by itself. d.mu must be held.
func (d *dashboard) input(b []byte) []byte {
	if len(b) == 1 && b[0] == 0x1b {
		d.key("esc")
		return nil
	}
	for len(b) > 0 {
		n := d.inputOne(b)
		if n == 0 {
			if len(b) > 32 {
				return nil // not a sequence we know: drop it
			}
			return b
		}
		b = b[n:]
	}
	return nil
}

// inputOne handles the key or escape sequence at the start of b and returns
// its length, or 0 if b ends before the sequence does.
func (d *dashboard) inputOne(b []byte) int {
	if b[0] != 0x1b {
		d.key(string(b[0]))
		return 1
	}
	if len(b) == 1 {
		return 0
	}
	if b[1] != '[' && b[1] != 'O' {
		d.key("esc")
		return 1
	}
	if b[1] == '[' && len(b) > 2 && b[2] == '<' {
		end := bytes.IndexAny(b, "Mm")
		if end < 0 {
			return 0
		}
		d.mouse(string(b[3:end]), b[end] == 'M')
		return end + 1
	}
	// CSI or SS3: parameters, then a final byte.
	for i := 2; i < len(b); i++ {
		if b[i] >= 0x40 && b[i] <= 0x7e {
			d.key("csi:" + string(b[2:i+1]))
			return i + 1
		}
	}
	return 0
}

func (d *dashboard) key(k string) {
	d.hint = ""
	if d.viewing != nil {
		d.viewKey(k)
		return
	}
	// Any key but the same one again cancels a confirmation.
	confirm := d.confirm
	d.confirm.id = ""
	page := max(d.areas[d.focus][1]-d.areas[d.focus][0]-1, 1)
	switch k {
	case "a":
		d.keyPress(actApprove, confirm.act == actApprove && confirm.id == d.selected[d.focus])
	case "d":
		d.keyPress(actDeny, confirm.act == actDeny && confirm.id == d.selected[d.focus])
	case "v":
		switch e := d.selectedEntry(); {
		case e == nil:
			d.hint = "select a request with j/k first"
		case e.script == nil:
			d.hint = e.id + " is not a script"
		default:
			d.viewing, d.viewScroll = e, 0
		}
	case "e":
		d.toggle(d.focus)
	case "esc":
		d.expanded = secNone
	case "\t", "csi:Z":
		if d.expanded == secNone {
			d.focus = 1 - d.focus
		}
	case "\x0c": // Ctrl-L: redraw everything
		d.prev = nil
	case "k", "csi:A":
		d.selectNext(-1)
	case "j", "csi:B":
		d.selectNext(1)
	case "csi:5~":
		d.scroll[d.focus] -= page
	case "csi:6~", " ":
		d.scroll[d.focus] += page
	case "n": // next entry
		if i := slices.IndexFunc(d.heads[d.focus], func(h int) bool { return h > d.scroll[d.focus] }); i >= 0 {
			d.scroll[d.focus] = d.heads[d.focus][i]
		}
	case "N": // previous entry
		for _, h := range slices.Backward(d.heads[d.focus]) {
			if h < d.scroll[d.focus] {
				d.scroll[d.focus] = h
				break
			}
		}
	case "g", "csi:H", "csi:1~":
		d.scroll[d.focus] = 0
	case "G", "csi:F", "csi:4~":
		d.scroll[d.focus] = math.MaxInt32 // clamped by the next frame
	}
	d.scroll[d.focus] = max(d.scroll[d.focus], 0)
	d.scrolled()
}

// entries returns sec's entries, one per block.
func (d *dashboard) entries(sec section) []*entry {
	if sec == secActive {
		return d.active
	}
	return d.past
}

// selIndex returns the index of sec's selected request, or -1. d.mu must be
// held.
func (d *dashboard) selIndex(sec section) int {
	id := d.selected[sec]
	if id == "" {
		return -1
	}
	return slices.IndexFunc(d.entries(sec), func(e *entry) bool { return !e.notice && e.id == id })
}

// selectedEntry returns the focused section's selected request, or nil.
// d.mu must be held.
func (d *dashboard) selectedEntry() *entry {
	if i := d.selIndex(d.focus); i >= 0 {
		return d.entries(d.focus)[i]
	}
	return nil
}

// selectNext moves the focused section's selection by delta requests,
// skipping notices, or selects the first or last if none is. d.mu must be
// held.
func (d *dashboard) selectNext(delta int) {
	sec, es := d.focus, d.entries(d.focus)
	i := d.selIndex(sec)
	if i < 0 && delta > 0 {
		i = -1
	} else if i < 0 {
		i = len(es)
	}
	for j := i + delta; j >= 0 && j < len(es); j += delta {
		if !es[j].notice {
			d.selected[sec], d.reveal[sec] = es[j].id, true
			return
		}
	}
	// Already at the end: show it again.
	d.reveal[sec] = true
}

// keyButton returns the index of request id's button for act in the last
// frame, or -1. d.mu must be held.
func (d *dashboard) keyButton(act action, id string) int {
	return slices.IndexFunc(d.buttons, func(b button) bool { return b.act == act && b.id == id })
}

// keyPress handles a or d. The first press asks to press it again, which
// clicks the selected request's button. Like a click, that only works on a
// button on screen and armed; before it arms, the press is ignored and
// confirm stays. d.mu must be held.
func (d *dashboard) keyPress(act action, again bool) {
	_, verb := keyFor(act)
	e := d.selectedEntry()
	if e == nil {
		d.hint = "select a request with j/k first"
		return
	}
	i := d.keyButton(act, e.id)
	if i < 0 {
		d.hint = fmt.Sprintf("can't %s %s: it has no %s button on screen", verb, e.id, verb)
		return
	}
	d.confirm.act, d.confirm.id = act, e.id
	if again && !time.Now().Before(d.buttons[i].armed) {
		d.confirm.id = ""
		d.press(d.buttons[i])
	}
}

// viewKey handles a key while a script is viewed: Esc or q closes the view, the
// others scroll it like a section.
func (d *dashboard) viewKey(k string) {
	switch k {
	case "esc", "q":
		d.viewing = nil
	case "\x0c":
		d.prev = nil
	case "k", "csi:A":
		d.viewScroll--
	case "j", "csi:B":
		d.viewScroll++
	case "csi:5~":
		d.viewScroll -= d.viewPage
	case "csi:6~", " ":
		d.viewScroll += d.viewPage
	case "g", "csi:H", "csi:1~":
		d.viewScroll = 0
	case "G", "csi:F", "csi:4~":
		d.viewScroll = math.MaxInt32 // clamped by the next frame
	}
	d.viewScroll = max(d.viewScroll, 0)
}

// scrolled keeps Past at its end if the user scrolled to it, and stops if
// they scrolled away.
func (d *dashboard) scrolled() {
	d.pastAtEnd = d.scroll[secPast] >= d.maxScroll[secPast]
}

// toggle expands sec, or collapses it if it is expanded.
func (d *dashboard) toggle(sec section) {
	if d.expanded == sec {
		d.expanded = secNone
	} else {
		d.expanded = sec
	}
	d.focus = sec
}

// mouse handles an SGR mouse report: "button;column;row".
func (d *dashboard) mouse(params string, press bool) {
	f := strings.Split(params, ";")
	if len(f) != 3 || !press {
		return
	}
	btn, err1 := strconv.Atoi(f[0])
	x, err2 := strconv.Atoi(f[1])
	y, err3 := strconv.Atoi(f[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return
	}
	sec := secNone
	for s, a := range d.areas {
		if a[0] != 0 && y >= a[0] && y <= a[1] {
			sec = section(s)
		}
	}
	switch btn &^ (4 | 8 | 16) { // ignore shift, meta, ctrl
	case 0: // left click
		for _, b := range d.buttons {
			if y == b.row && x >= b.col0 && x < b.col1 {
				d.press(b)
				return
			}
		}
		if sec != secNone {
			d.focus = sec
		}
	case 64, 65: // wheel up, down
		if d.viewing != nil {
			d.viewScroll = max(d.viewScroll+(btn&1*2-1)*3, 0)
		} else if sec != secNone {
			d.scroll[sec] = max(d.scroll[sec]+(btn&1*2-1)*3, 0)
			d.scrolled()
		}
	}
}

// press handles a click on b. d.mu must be held.
func (d *dashboard) press(b button) {
	switch b.act {
	case actToggle:
		d.toggle(b.sec)
		return
	case actView:
		if e := d.find(b.id); e != nil {
			d.viewing, d.viewScroll = e, 0
		}
		return
	case actClose:
		d.viewing = nil
		return
	}
	if d.act == nil || time.Now().Before(b.armed) {
		return
	}
	act, id := d.act, b.id
	if b.act == actApprove {
		d.todo = append(d.todo, func() { act.approve(id) })
	} else {
		d.todo = append(d.todo, func() { act.deny(id) })
	}
}
