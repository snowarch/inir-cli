package installer

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"

	"github.com/snowarch/inir-cli/internal/doctor"
	"github.com/snowarch/inir-cli/internal/session"
	"github.com/snowarch/inir-cli/internal/ui"
)

// Interactive reports whether `inir install args` is for the wizard: a person
// at a terminal and no -y. Everything else stays setup's, unchanged.
func Interactive(args []string) bool {
	for _, a := range args {
		if a == "-y" || a == "--yes" || a == "-h" || a == "--help" {
			return false
		}
	}
	return isTTY(os.Stdin) && isTTY(os.Stdout) && os.Getenv("TERM") != "dumb"
}

// Main is the wizard: choices, what will happen, password, the install and
// what next, on one screen. args are setup install's own flags: --no-* start
// those groups unticked, --set-default-shell starts fish ticked, the rest go
// to setup as they are.
func Main(args []string) int {
	t := ui.Current()
	env := doctor.NewEnv()
	setupDir := SetupDir(env)
	if setupDir == "" {
		ui.Log("inir install").Error("run it from an iNiR checkout (./setup install)")
		return 1
	}
	sys := Detect(env.ConfDir)
	backupDir := os.Getenv("BACKUP_DIR")
	if backupDir == "" {
		backupDir = "~/inir-backup"
	}
	w := &wizard{t: t, dir: setupDir, args: args, sys: sys, backupDir: backupDir, again: "inir install"}
	if _, err := exec.LookPath("inir"); err != nil { // the first time, there is no such command yet
		w.again = ui.Home(filepath.Join(setupDir, "setup")) + " install"
	}
	if accessible() {
		return w.plain()
	}
	what := "a fresh install"
	if !sys.FirstRun {
		what = "your settings stay"
	}
	s := newScreen(t, "install", "iNiR "+Version(setupDir), sys.Name+" · "+what)
	s.again = w.again
	s.first = func() tea.Msg {
		pk := LoadPackages(setupDir, sys.OS) // asks the package manager: a moment on a slow disk
		return func(s *screen) tea.Cmd {
			w.pk, w.c = pk, defaults(sys, pk, args)
			return w.ask(s)
		}
	}
	w.program = tea.NewProgram(s)
	defer close(w.keepSudo())
	return s.show(w.program, func() string { return w.run.Log })
}

// wizard is one install, from its questions to its last word.
type wizard struct {
	t         ui.Theme
	dir       string
	args      []string
	sys       System
	pk        Packages
	c         Choices
	backupDir string
	again     string // the command that tries it again
	program   *tea.Program
	run       *Run
}

func (w *wizard) keepSudo() chan struct{} {
	stop := make(chan struct{})
	go KeepSudo(stop)
	return stop
}

func (w *wizard) ask(s *screen) tea.Cmd {
	cmd := s.ask(huh.NewForm(picks(w.t, w.sys, w.pk, w.backupDir, &w.c, s.h < 14)...), func() tea.Cmd {
		return w.review(s)
	})
	return tea.Batch(cmd, s.formUpdate(tea.WindowSizeMsg{Width: s.width(), Height: s.middle()}))
}

func (w *wizard) review(s *screen) tea.Cmd {
	hint := "Nothing has changed yet."
	if !w.sys.Sudo {
		hint += " Your password is next, asked once."
	}
	s.offer(func(width int) (out []string) {
		out = append(out, lipgloss.NewStyle().Bold(true).Foreground(w.t.Text).Render("What will happen"))
		for _, l := range Review(w.sys, w.pk, w.c) {
			out = append(out, bullet(lipgloss.NewStyle().Foreground(w.t.Muted), l, width)...)
		}
		return out
	}, hint, func(button int) tea.Cmd {
		switch button {
		case 1:
			return w.ask(s)
		case 2:
			return s.leave()
		}
		return func() tea.Msg {
			ready := exec.Command("sudo", "-n", "true").Run() == nil
			return func(s *screen) tea.Cmd {
				if ready {
					return w.start(s)
				}
				return s.askPassword(userName(), func() tea.Cmd { return w.start(s) })
			}
		}
	}, "Install", "Change something", "Not now")
	return nil
}

func (w *wizard) launch(send func(any)) (*Run, error) {
	flags, answers := w.c.Flags(w.pk.Optional())
	for _, a := range w.args {
		if !strings.HasPrefix(a, "--no-") && a != "--set-default-shell" && !slices.Contains(flags, a) {
			flags = append(flags, a)
		}
	}
	run, err := Start(w.dir, "install", flags, answers, false, send)
	w.run = run
	return run, err
}

func (w *wizard) start(s *screen) tea.Cmd {
	stages := InstallStages()
	s.fill(func(width int) []string { return w.meanwhile(stages, width) })
	next := s.run(NewProgress(stages), func() { w.run.Stop() }, w.outcome)
	return tea.Batch(next, func() tea.Msg {
		if _, err := w.launch(func(m any) { w.program.Send(m) }); err != nil {
			return DoneMsg{err}
		}
		return nil
	})
}

// firstKeys are the ones to know on the first day, as defaults/ binds them.
var firstKeys = [][2]string{
	{"Super+Space", "search anything"},
	{"Super+/", "every shortcut"},
	{"Super+T", "a terminal"},
	{"Super+,", "Settings"},
	{"Super+Q", "close the window"},
	{"Super+Shift+W", "another desktop"},
}

// meanwhile is what there is to read while it installs: where it is, and the
// first keys to know.
func (w *wizard) meanwhile(stages []*Stage, width int) (out []string) {
	style := lipgloss.NewStyle()
	text, muted, faint := style.Foreground(w.t.Text), style.Foreground(w.t.Muted), style.Foreground(w.t.Faint)
	for _, s := range stages {
		mark, title, clock := faint.Render("·"), faint.Render(s.Title), ""
		switch s.Status {
		case Running:
			mark, title = style.Foreground(w.t.Accent).Render(ui.G.Here), text.Render(s.Title)
		case Done:
			mark, title, clock = style.Foreground(w.t.Success).Render(ui.G.Done), muted.Render(s.Title), Duration(s.End.Sub(s.Start))
			if len(s.Warnings) > 0 {
				mark = style.Foreground(w.t.Warning).Render("!")
			}
		case Failed:
			mark, title, clock = style.Foreground(w.t.Error).Render(ui.G.Failed), text.Render(s.Title), Duration(s.End.Sub(s.Start))
		case Skipped:
			clock = "not needed"
		}
		line := mark + " " + title
		out = append(out, line+strings.Repeat(" ", max(width-ansi.StringWidth(line)-ansi.StringWidth(clock), 1))+faint.Render(clock))
	}
	out = append(out, "", text.Bold(true).Render("Your first keys"))
	columns := 1 + width/68
	for i := 0; i < len(firstKeys); i += columns {
		var row strings.Builder
		for _, k := range firstKeys[i:min(i+columns, len(firstKeys))] {
			row.WriteString(style.Foreground(w.t.Accent).Render(fmt.Sprintf("%-15s", k[0])) + muted.Render(fmt.Sprintf("%-20s", k[1])))
		}
		out = append(out, ansi.Truncate(row.String(), width, ui.G.Etc))
	}
	return out
}

func (w *wizard) plain() int {
	var err error
	w.pk = LoadPackages(w.dir, w.sys.OS)
	if w.c, err = Ask(w.t, w.sys, w.pk, w.backupDir, w.args); err == nil {
		err = Authenticate(w.t)
	}
	if errors.Is(err, ErrCancelled) {
		fmt.Println("Nothing changed. Run " + w.again + " whenever you are ready.")
		return 1
	}
	if err != nil {
		ui.Log("inir install").Error(err)
		return 1
	}
	defer close(w.keepSudo())
	return plainRun(w.t, InstallStages(), w.launch, w.outcome)
}

func (w *wizard) outcome(p *Progress) outcome {
	t := w.t
	o := outcome{tone: t.Success, mark: ui.G.Done, head: "iNiR is installed"}
	switch {
	case p.Stopped:
		return outcome{tone: t.Warning, mark: "!", head: "Install stopped", code: 1,
			detail: []string{"What already ran stays. Running " + w.again + " again is safe."}}
	case p.Failed() != nil || p.Err != nil:
		o = outcome{tone: t.Error, mark: ui.G.Failed, head: "The install stopped", code: 1,
			detail: []string{"Running " + w.again + " again is safe once that is sorted."}}
		if s := p.Failed(); s != nil {
			o.head += " at " + strings.ToLower(s.Title)
		}
		if w.run != nil {
			o.reason = lastLines(w.run.Log, 6)
		} else if p.Err != nil {
			o.reason = []string{p.Err.Error()}
		}
	case len(p.Reboot) > 0:
		o.head = "iNiR is installed. Restart before using it"
		o.detail = append(slices.Clone(p.Reboot), "Then pick "+loginSessions()+" at the login screen.")
	case session.Probe(session.NewEnv(os.Environ())) == nil:
		o.detail = []string{"The shell is already running on the new files."}
	default:
		o.detail = []string{"Log out and pick " + loginSessions() + " at the login screen."}
	}
	return o
}

// SetupDir is the checkout to install from: the one that handed over
// (INIR_SETUP_DIR), the one we are standing in, or the installed one.
func SetupDir(env *doctor.Env) string {
	if d := os.Getenv("INIR_SETUP_DIR"); d != "" && isSetup(d) {
		return d
	}
	if wd, err := os.Getwd(); err == nil && isSetup(wd) {
		return wd
	}
	if isSetup(env.SetupDir) {
		return env.SetupDir
	}
	return ""
}

func isSetup(dir string) bool {
	st, err := os.Stat(filepath.Join(dir, "setup"))
	if err != nil || st.Mode()&0o111 == 0 {
		return false
	}
	_, err = os.Stat(filepath.Join(dir, "sdata", "subcmd-install"))
	return err == nil
}

// loginSessions names the sessions iNiR runs in that this machine has, as the
// login screen lists them.
func loginSessions() string {
	var names []string
	for _, c := range []struct{ name, file string }{{"Niri", "niri.desktop"}, {"Umbriel", "umbriel.desktop"}, {"Hyprland", "hyprland.desktop"}, {"Jay", "jay.desktop"}} {
		if _, err := os.Stat("/usr/share/wayland-sessions/" + c.file); err == nil {
			names = append(names, c.name)
		}
	}
	switch len(names) {
	case 0:
		return "Niri"
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}

func lastLines(path string, n int) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		if l := strings.TrimSpace(ansi.Strip(sc.Text())); l != "" && !strings.HasPrefix(l, "[inir] ") {
			lines = append(lines, l)
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

func isTTY(f *os.File) bool {
	return term.IsTerminal(f.Fd())
}
