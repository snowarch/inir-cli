package installer

import (
	"fmt"
	"image/color"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/snowarch/inir-cli/internal/ui"
)

type phase int

const (
	looking  phase = iota // for something new
	choosing              // the install's questions
	offering              // what will happen, and the buttons
	password
	running
	ended
)

// outcome is how a job went: the last thing on the screen, and what is left
// in the terminal after it.
type outcome struct {
	tone   color.Color
	mark   string
	head   string
	detail []string
	reason []string // why it stopped, from the log
	code   int
}

// screen is the install and the update for a person at a terminal: one
// column that keeps its place from the first question to the last word. The
// mark on top draws itself as the job advances.
type screen struct {
	t         ui.Theme
	job       string // "update", "install": what Ctrl+C would stop
	name, sub string
	phase     phase
	w, h      int
	frame     int
	moving    bool // the clock is on

	body    func(width int) []string // what the middle holds
	drawn   []string
	drawnAt int // the width it was drawn for
	top     int // the first line in sight
	room    int
	log     bool

	buttons []string
	at      int
	zones   []zone
	press   func(button int) tea.Cmd
	hint    string

	form *huh.Form
	done func() tea.Cmd // the form was filled

	pw         textinput.Model
	pwUser     string
	pwChecking bool
	pwErr      string
	pwDone     func() tea.Cmd

	prog      *Progress
	shown     float64
	stopAsk   bool
	stop      func()
	finish    func(*Progress) outcome
	result    outcome
	stays     bool // on its last screen until a key
	cancelled bool
	first     tea.Cmd
	again     string // the command that opens this again
}

type zone struct{ x, y, w int }

type (
	tickMsg     struct{}
	passwordMsg struct{ err error }
)

func newScreen(t ui.Theme, job, name, sub string) *screen {
	return &screen{t: t, job: job, name: name, sub: sub, w: ui.Width(), h: 24, stays: true, again: "inir " + job}
}

func (s *screen) tick() tea.Cmd {
	if s.moving {
		return nil
	}
	s.moving = true
	return tea.Tick(time.Second/15, func(time.Time) tea.Msg { return tickMsg{} })
}

func (s *screen) Init() tea.Cmd { return tea.Batch(s.tick(), s.first) }

func (s *screen) offer(body func(int) []string, hint string, press func(int) tea.Cmd, buttons ...string) {
	s.phase, s.hint, s.press, s.buttons, s.at = offering, hint, press, buttons, 0
	s.fill(body)
}

func (s *screen) fill(body func(int) []string) { s.body, s.drawnAt, s.top = body, 0, 0 }

func (s *screen) ask(form *huh.Form, done func() tea.Cmd) tea.Cmd {
	s.phase, s.done = choosing, done
	s.form = form.WithTheme(ui.PageTheme(s.t)).WithKeyMap(ui.FormKeys()).WithShowHelp(false).WithWidth(s.width())
	return s.form.Init()
}

func (s *screen) askPassword(user string, done func() tea.Cmd) tea.Cmd {
	s.phase, s.pwUser, s.pwDone = password, user, done
	in := textinput.New()
	in.Prompt = ui.G.Prompt + " "
	in.EchoMode = textinput.EchoPassword
	styles := in.Styles()
	styles.Focused.Prompt = lipgloss.NewStyle().Foreground(s.t.Accent).Bold(true)
	styles.Focused.Text = lipgloss.NewStyle().Foreground(s.t.Text)
	styles.Cursor.Color = s.t.Accent
	in.SetStyles(styles)
	in.SetWidth(s.width() - 4)
	s.pw = in
	return s.pw.Focus()
}

func (s *screen) run(p *Progress, stop func(), finish func(*Progress) outcome) tea.Cmd {
	s.phase, s.prog, s.stop, s.finish = running, p, stop, finish
	return s.tick()
}

func (s *screen) leave() tea.Cmd {
	s.cancelled = true
	return tea.Quit
}

func (s *screen) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		s.w, s.h, s.drawnAt = msg.Width, msg.Height, 0
		if s.phase == choosing {
			s.form.WithWidth(s.width())
			return s, s.formUpdate(tea.WindowSizeMsg{Width: s.width(), Height: s.middle()})
		}
		return s, nil
	case tickMsg:
		s.moving = false
		s.frame++
		if s.phase == running {
			s.shown += (s.prog.Fraction() - s.shown) * 0.2
		}
		if s.phase == looking || s.phase == running || s.pwChecking || s.phase == ended && s.shown < 0.999 && s.result.code == 0 {
			if s.phase == ended {
				s.shown += (1 - s.shown) * 0.35
			}
			return s, s.tick()
		}
		return s, nil
	case func(*screen) tea.Cmd: // what a command brought back
		return s, msg(s)
	case passwordMsg:
		s.pwChecking = false
		if msg.err != nil {
			s.pwErr = msg.err.Error()
			s.pw.SetValue("")
			return s, nil
		}
		return s, s.pwDone()
	case EventMsg, OutputMsg:
		if s.prog != nil {
			s.prog.Take(msg)
			s.drawnAt = 0
		}
		return s, nil
	case DoneMsg:
		s.prog.Take(msg)
		s.phase, s.result, s.log = ended, s.finish(s.prog), false
		if len(s.result.reason) > 0 || len(s.prog.Warnings()) > 0 {
			news := s.body
			if s.result.code != 0 {
				news = nil
			}
			s.fill(func(w int) []string { return s.report(w, news) })
		}
		s.drawnAt = 0
		if !s.stays {
			return s, tea.Quit
		}
		return s, s.tick()
	case tea.MouseWheelMsg:
		if msg.Button == tea.MouseWheelUp {
			s.scroll(-3)
		} else if msg.Button == tea.MouseWheelDown {
			s.scroll(3)
		}
		return s, nil
	case tea.MouseClickMsg:
		for i, z := range s.zones {
			if s.phase == offering && msg.Button == tea.MouseLeft && msg.Y == z.y && msg.X >= z.x && msg.X < z.x+z.w {
				s.at = i
				return s, s.press(i)
			}
		}
		return s, nil
	case tea.KeyPressMsg:
		return s.key(msg)
	}
	var cmd tea.Cmd
	switch s.phase {
	case choosing:
		return s, s.formUpdate(msg)
	case password:
		s.pw, cmd = s.pw.Update(msg)
	}
	return s, cmd
}

func (s *screen) formUpdate(msg tea.Msg) tea.Cmd {
	m, cmd := s.form.Update(msg)
	s.form = m.(*huh.Form)
	// Huh only ever makes a question shorter: a taller terminal gets its rows back here.
	if f := s.form.GetFocusedField(); f != nil {
		f.WithHeight(s.middle())
	}
	switch s.form.State {
	case huh.StateAborted:
		return s.leave()
	case huh.StateCompleted:
		return s.done()
	}
	return cmd
}

func (s *screen) scroll(by int) {
	s.top = max(min(s.top+by, len(s.drawn)-s.room), 0)
}

func (s *screen) key(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	k := msg.String()
	if s.phase == choosing {
		return s, s.formUpdate(msg)
	}
	if s.phase == password {
		switch {
		case k == "ctrl+c" || k == "esc":
			return s, s.leave()
		case s.pwChecking:
			return s, nil
		case k == "enter":
			if s.pw.Value() == "" {
				return s, nil
			}
			pw := s.pw.Value()
			s.pwChecking, s.pwErr = true, ""
			return s, tea.Batch(s.tick(), func() tea.Msg { return passwordMsg{sudoValidate(pw)} })
		}
		var cmd tea.Cmd
		s.pw, cmd = s.pw.Update(msg)
		s.pwErr = ""
		return s, cmd
	}
	switch k {
	case "up", "k":
		s.scroll(-1)
		return s, nil
	case "down", "j":
		s.scroll(1)
		return s, nil
	case "pgup":
		s.scroll(-s.room)
		return s, nil
	case "pgdown", "space":
		s.scroll(s.room)
		return s, nil
	case "home":
		s.scroll(-len(s.drawn))
		return s, nil
	case "end":
		s.scroll(len(s.drawn))
		return s, nil
	}
	switch s.phase {
	case looking:
		if k == "ctrl+c" || k == "esc" || k == "q" {
			return s, s.leave()
		}
	case offering:
		switch k {
		case "ctrl+c", "esc", "q", "n":
			return s, s.leave()
		case "left", "h", "shift+tab":
			s.at = (s.at + len(s.buttons) - 1) % len(s.buttons)
		case "right", "tab":
			s.at = (s.at + 1) % len(s.buttons)
		case "enter":
			return s, s.press(s.at)
		case "y":
			return s, s.press(0)
		}
	case running:
		switch k {
		case "ctrl+c":
			if s.stopAsk && !s.prog.Stopped {
				s.prog.Stopped = true
				go s.stop()
			}
			s.stopAsk = true
			return s, nil
		case "l":
			s.log, s.drawnAt, s.top = !s.log, 0, 0
		}
		s.stopAsk = false
	case ended:
		switch k {
		case "l":
			s.log, s.drawnAt, s.top = !s.log, 0, 0
		case "enter", "esc", "q", "ctrl+c":
			return s, tea.Quit
		}
	}
	return s, nil
}

// ── drawing ──

func (s *screen) style(c color.Color) lipgloss.Style { return lipgloss.NewStyle().Foreground(c) }

func (s *screen) width() int { return max(min(s.w-6, 76), 20) }

// size is the mark's: none on a terminal too short to spare its rows.
func (s *screen) size() int {
	switch {
	case s.h >= 28:
		return 12
	case s.h >= 18:
		return 8
	}
	return 0
}

// above and foot are the rows around the middle, which gets the rest.
func (s *screen) above() int {
	if s.h < 18 {
		return 0
	}
	return max(min((s.h-32)/2, 6), 1)
}

const foot = 5

func (s *screen) middle() int {
	rest := foot + 3
	if s.tight() {
		rest = 4
	}
	return max(min(s.h-s.above()-max(s.size()/2, 1)-rest, 22), 1)
}

// tight is a question on a short terminal: its answers need the rows that
// other screens keep for the bar and the buttons.
func (s *screen) tight() bool {
	return s.size() == 0 && (s.phase == choosing || s.phase == password)
}

func (s *screen) head(w int) []string {
	name := s.style(s.t.Text).Bold(true).Render(s.name)
	sub := s.style(s.t.Muted).Render(ansi.Truncate(s.sub, max(w-16, 10), ui.G.Etc))
	size := s.size()
	if size == 0 {
		return []string{ansi.Truncate(name+"  "+sub, w, ui.G.Etc)}
	}
	lit := 1.0
	switch s.phase {
	case running:
		lit = s.shown
	case ended:
		lit = s.shown
	case looking:
		lit = 0
	}
	rows := ui.Mark(s.t, size, lit)
	at := len(rows)/2 - 1
	rows[at] += "   " + name
	rows[at+1] += "   " + sub
	return rows
}

func (s *screen) View() tea.View {
	w := s.width()
	left := max((s.w-w)/2, 1)
	head := s.head(w)
	s.room = s.middle()
	if s.drawnAt != w {
		follow := s.log && s.top >= len(s.drawn)-s.room
		s.drawn, s.drawnAt = nil, w
		switch {
		case s.log:
			for _, l := range s.prog.Log {
				s.drawn = append(s.drawn, s.style(s.t.Muted).Render(ansi.Truncate(l, w, ui.G.Etc)))
			}
		case s.body != nil:
			s.drawn = s.body(w)
		}
		if follow || s.log && s.top == 0 {
			s.top = max(len(s.drawn)-s.room, 0)
		}
		s.scroll(0)
	}
	var mid []string
	switch s.phase {
	case choosing:
		mid = still(strings.Split(strings.TrimRight(s.form.View(), "\n "), "\n"))
	case password:
		mid = still(s.passwordView(w))
	default:
		mid = s.drawn[s.top:min(s.top+s.room, len(s.drawn))]
	}
	if len(mid) > s.room {
		mid = mid[:s.room]
	}

	var out []string
	add := func(rows ...string) { out = append(out, rows...) }
	for range s.above() {
		add("")
	}
	add(head...)
	if s.h >= 14 {
		add("")
	}
	add(mid...)
	if more := len(s.drawn) - s.top - s.room; more > 0 && s.phase != choosing && s.phase != password {
		add(s.style(s.t.Faint).Render(fmt.Sprintf("%s %d more", ui.G.Down, more)), "")
	} else {
		add("", "")
	}
	s.zones = nil
	act := s.action(w, left, len(out))
	if s.tight() {
		act = act[len(act)-1:]
	}
	add(act...)

	pad := strings.Repeat(" ", left)
	for i, l := range out {
		if l != "" {
			out[i] = pad + l
		}
	}
	v := tea.NewView(strings.Join(out, "\n"))
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.WindowTitle = "iNiR " + s.job
	if s.phase == running {
		v.WindowTitle = fmt.Sprintf("iNiR %s · %d%%", s.job, s.percent())
		v.ProgressBar = tea.NewProgressBar(tea.ProgressBarDefault, s.percent())
	}
	return v
}

// still keeps what is under a question in one place from one to the next.
func still(rows []string) []string {
	for len(rows) < 10 {
		rows = append(rows, "")
	}
	return rows
}

func (s *screen) percent() int { return int(math.Round(s.shown * 100)) }

// keys says what to press, as many whole pairs as fit.
func (s *screen) keys(w int, pairs ...string) string {
	out := ""
	for i := 0; i+1 < len(pairs); i += 2 {
		next := s.style(s.t.Muted).Render(pairs[i]) + " " + s.style(s.t.Faint).Render(pairs[i+1])
		if out != "" {
			next = out + "   " + next
		}
		if ansi.StringWidth(next) > w {
			break
		}
		out = next
	}
	return out
}

// sides puts one text at each end of the line; the left one gives way.
func (s *screen) sides(w int, l, r string) string {
	l = ansi.Truncate(l, max(w-ansi.StringWidth(r)-2, 4), ui.G.Etc)
	return l + strings.Repeat(" ", max(w-ansi.StringWidth(l)-ansi.StringWidth(r), 1)) + r
}

// action is the bottom of the column, always the same rows: what to press, how
// far it is or how it went.
func (s *screen) action(w, left, y int) []string {
	muted, faint := s.style(s.t.Muted), s.style(s.t.Faint)
	reads := []string{}
	if len(s.drawn) > s.room {
		reads = []string{ui.G.Up + ui.G.Down, "read"}
	}
	switch s.phase {
	case looking:
		return []string{ui.Shimmer(s.t, "Looking for what is new", s.frame), "", "", "", ""}
	case choosing:
		how := []string{ui.G.Up + ui.G.Down, "choose"}
		switch s.form.GetFocusedField().(type) {
		case *huh.MultiSelect[string]:
			how = []string{ui.G.Up + ui.G.Down, "move", "space", "pick"}
		case *huh.Confirm:
			how = []string{ui.G.Side, "choose"}
		}
		return []string{"", "", "", "", s.keys(w, append(how, "enter", "next", "shift+tab", "back", "ctrl+c", "leave")...)}
	case password:
		return []string{"", "", "", "", s.keys(w, "enter", "go on", "esc", "leave")}
	case offering:
		var row strings.Builder
		x := left
		for i, b := range s.buttons {
			text := "  " + b + "  "
			if i == s.at && ui.Mono {
				text = "[ " + b + " ]"
			}
			style := muted
			if i == s.at {
				style = lipgloss.NewStyle().Foreground(s.t.OnAccent).Background(s.t.Accent).Bold(true)
			}
			s.zones = append(s.zones, zone{x, y, ansi.StringWidth(text)})
			x += ansi.StringWidth(text) + 1
			row.WriteString(style.Render(text) + " ")
		}
		return []string{row.String(), "", faint.Render(ansi.Truncate(s.hint, w, ui.G.Etc)), "",
			s.keys(w, append(reads, ui.G.Side, "choose", "enter", "go", "esc", "leave")...)}
	case running:
		pct := fmt.Sprintf("%3d%%", s.percent())
		stage, detail, measure := s.prog.Doing()
		if measure == "" {
			measure = Duration(time.Since(s.prog.start))
		}
		last := s.keys(w, append(reads, "l", map[bool]string{true: "hide the log", false: "log"}[s.log], "ctrl+c", "stop")...)
		switch {
		case s.prog.Stopped:
			stage, detail = "Stopping", ""
		case s.stopAsk:
			last = s.style(s.t.Warning).Render("Press ctrl+c again to stop the " + s.job)
		}
		return []string{
			ui.Bar(s.t, w-ansi.StringWidth(pct)-2, s.shown) + "  " + s.style(s.t.Text).Render(pct),
			s.sides(w, ui.Shimmer(s.t, stage, s.frame)+"  "+muted.Render(detail), faint.Render(measure)),
			"", "", last}
	}
	r := s.result
	rows := []string{s.sides(w, s.style(r.tone).Bold(true).Render(r.mark)+" "+s.style(s.t.Text).Bold(true).Render(r.head), faint.Render(Duration(s.prog.Elapsed)))}
	for _, d := range r.detail {
		for _, l := range strings.Split(ansi.Wrap(d, w-2, " "), "\n") {
			if len(rows) < foot-1 {
				rows = append(rows, "  "+muted.Render(l))
			}
		}
	}
	for len(rows) < foot-1 {
		rows = append(rows, "")
	}
	return append(rows, s.keys(w, append(reads, "enter", "close", "l", map[bool]string{true: "hide the log", false: "log"}[s.log])...))
}

func (s *screen) passwordView(w int) []string {
	muted := s.style(s.t.Muted)
	rows := []string{s.style(s.t.Text).Bold(true).Render("Password for " + s.pwUser)}
	for _, l := range strings.Split(ansi.Wrap("For the package manager and system services. Asked once, for the whole install.", w, " "), "\n") {
		rows = append(rows, muted.Render(l))
	}
	rows = append(rows, "", s.pw.View(), "")
	switch {
	case s.pwChecking:
		rows = append(rows, ui.Shimmer(s.t, "Checking", s.frame))
	case s.pwErr != "":
		rows = append(rows, s.style(s.t.Error).Render(upperFirst(s.pwErr)))
	}
	return rows
}

// report is the middle of a job that ended with something to say: why it
// stopped, what is worth a look, and then whatever was there.
func (s *screen) report(w int, rest func(int) []string) (out []string) {
	if len(s.result.reason) > 0 {
		out = append(out, s.style(s.t.Error).Render("What it said last"))
		for _, l := range s.result.reason {
			for _, part := range strings.Split(ansi.Wrap(l, w-2, " "), "\n") {
				out = append(out, "  "+s.style(s.t.Muted).Render(part))
			}
		}
		out = append(out, "")
	}
	if warnings := s.prog.Warnings(); len(warnings) > 0 {
		out = append(out, s.style(s.t.Warning).Render("Worth a look"))
		for _, l := range warnings {
			out = append(out, bullet(s.style(s.t.Muted), l, w)...)
		}
		out = append(out, "")
	}
	if rest != nil {
		out = append(out, rest(w)...)
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
}

// bullet wraps its lines under the text, not under the dot.
func bullet(style lipgloss.Style, text string, w int) (out []string) {
	for i, l := range strings.Split(ansi.Wrap(text, w-2, " "), "\n") {
		out = append(out, map[bool]string{true: style.Render(ui.G.Dot + " "), false: "  "}[i == 0]+style.Render(l))
	}
	return out
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// show runs the screen, and leaves in the terminal the few lines worth
// keeping once it is gone.
func (s *screen) show(p *tea.Program, log func() string) int {
	if _, err := p.Run(); err != nil {
		if s.stop != nil {
			s.stop()
		}
		ui.Log("inir " + s.job).Error(err)
		return 1
	}
	if s.cancelled || s.prog == nil {
		lipgloss.Println("  " + s.style(s.t.Muted).Render("Nothing changed. Run "+s.again+" whenever you are ready."))
		return 1
	}
	return s.result.print(s.t, s.prog, log())
}

// print is the epilogue: how it went, what is worth a look and where the rest is.
func (r outcome) print(t ui.Theme, m *Progress, log string) int {
	muted, faint := lipgloss.NewStyle().Foreground(t.Muted), lipgloss.NewStyle().Foreground(t.Faint)
	w := min(ui.Width(), 96) - 6
	lipgloss.Println()
	lipgloss.Println("  " + lipgloss.NewStyle().Foreground(r.tone).Bold(true).Render(r.mark) + " " +
		lipgloss.NewStyle().Foreground(t.Text).Bold(true).Render(r.head) + "  " + faint.Render(Duration(m.Elapsed)))
	show := func(rows []string) {
		for _, l := range rows {
			lipgloss.Println("    " + l)
		}
	}
	for _, d := range r.detail {
		show(strings.Split(muted.Render(ansi.Wrap(d, w, " ")), "\n"))
	}
	for _, l := range r.reason {
		show([]string{faint.Render(ui.G.Rule + " " + ansi.Truncate(l, w-2, ui.G.Etc))})
	}
	for i, l := range m.Warnings() {
		if i == 5 {
			show([]string{faint.Render(fmt.Sprintf(ui.G.Etc+" and %d more in the log", len(m.Warnings())-5))})
			break
		}
		show(bullet(lipgloss.NewStyle().Foreground(t.Warning), l, w))
	}
	show([]string{faint.Render("Log " + ui.Home(log))})
	lipgloss.Println()
	return r.code
}

// plainRun is the same job for a screen reader: one line per stage, nothing moves.
func plainRun(t ui.Theme, stages []*Stage, start func(send func(any)) (*Run, error), finish func(*Progress) outcome) int {
	p := NewProgress(stages)
	messages := make(chan any, 256)
	run, err := start(func(m any) { messages <- m })
	if err != nil {
		ui.Log("inir").Error(err)
		return 1
	}
	said := -1
	for m := range messages {
		p.Take(m)
		if p.cur != said {
			said = p.cur
			fmt.Println(p.stages[said].Title)
		}
		if _, ok := m.(DoneMsg); ok {
			break
		}
	}
	return finish(p).print(t, p, run.Log)
}

func accessible() bool {
	return os.Getenv("ACCESSIBLE") != "" || slices.Contains([]string{"", "dumb"}, os.Getenv("TERM"))
}
