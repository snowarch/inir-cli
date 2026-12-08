package doctor

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// Options for a doctor run.
type Options struct {
	Fix    bool      // repair, here or through the bash doctor (`setup doctor --only=N`)
	Yes    bool      // no questions (setup -y)
	Only   []int     // steps to run; all when empty
	Out    io.Writer // where progress and the bash doctor's own output go
	Pretty bool      // print each step as it finishes
	// Offline skips `git fetch` in the repo step, which then reports the remote check skipped.
	Offline bool
}

func (o Options) wants(n int) bool {
	if len(o.Only) == 0 {
		return true
	}
	for _, x := range o.Only {
		if x == n {
			return true
		}
	}
	return false
}

// also are the words people say for a step that its ID and title lack.
var also = map[string]string{
	"dependencies": "packages programs missing install", "fonts": "icons emoji glyphs squares text",
	"user-config": "settings json options", "state-directories": "permissions save disk space cache",
	"service": "start boot login crash shell", "niri": "compositor umbriel hyprland jay", "polkit": "password sudo authentication",
	"helpers": "youtube music yt-dlp deno", "theme-colors": "theme material palette matugen",
	"qt-theming": "qt kde apps dolphin style", "conflicting-services": "notifications dunst mako swaync",
	"conflicting-shells": "waybar noctalia dms caelestia bars", "wallpapers": "wallpaper background live video picture awww",
	"niri-config": "keys keybinds binds shortcuts config", "graphics": "gpu opengl vulkan",
	"session": "sound audio pipewire bluetooth portal screenshare filepicker",
}

// Find is the steps a word names.
func Find(word string) []int {
	word = strings.ToLower(word)
	var out []int
	for _, st := range Steps {
		for _, w := range strings.FieldsFunc(strings.ToLower(st.ID+" "+strings.TrimPrefix(st.Title, "Checking ")+" "+also[st.ID]), func(r rune) bool { return r == ' ' || r == '-' }) {
			if w == word || len(word) > 3 && strings.HasPrefix(w, word) || len(w) > 3 && strings.TrimSuffix(word, "s") == w {
				out = append(out, st.N)
				break
			}
		}
	}
	return out
}

// Run checks every step and, with Fix, repairs what it finds, one step at a
// time and in order, since a repair can change what a later step finds
// (dependencies first).
func Run(e *Env, o Options) *Report {
	if o.Out == nil {
		o.Out = io.Discard
	}
	c := &checker{e: e, jq: lookPath("jq") != "", offline: o.Offline, out: o.Out,
		asks: !o.Yes && isTerminal(os.Stdin) && isTerminal(os.Stdout)}
	r := &Report{Schema: 1, Mode: "check", OS: e.OS, Runtime: e.RuntimeDir, Repo: e.RepoRoot}
	if o.Fix {
		r.Mode = "fix"
	}
	if o.Fix && len(o.Only) == 0 && !c.e.splitPayload() && !c.hasRepairProviders() && !c.bashDoctorTakesSteps() && isExec(filepath.Join(c.e.SetupDir, "setup")) {
		// A shell from before `setup doctor --only`: its doctor runs whole, once, as
		// it always did, and the report is what Go sees afterwards.
		c.bashWholeDoctor(o)
		o.Fix, o.Pretty = false, false // it printed every step already
	}
	var pr *printer
	if o.Pretty {
		pr = newPrinter(o.Out, len(Steps))
		pr.header(o.Fix)
	}
	for _, st := range Steps {
		if !o.wants(st.N) {
			continue
		}
		if o.Fix && st.N == 15 && c.asks {
			c.rebuildForQt(o.Out)
		}
		if pr != nil {
			pr.spin(st)
		}
		res := c.look(st)
		if pr != nil {
			pr.stop()
		}
		if o.Fix && (res.Status == StatusFixable || hasNativeRepair(res) || res.Status != StatusPass && st.Fixer) {
			res = c.repair(st, res, o)
		}
		if o.Pretty {
			pr.step(res)
		}
		r.Steps = append(r.Steps, res)
	}
	r.count()
	if o.Pretty {
		pr.summary(r)
	}
	return r
}

// repair hands a step to the bash doctor when it has something of its own there, then does the repairs the check
// brought; what is left afterwards did not work and is a failure.
func (c *checker) repair(st Step, before StepResult, o Options) StepResult {
	var fixed, broken []Line
	settled := map[string]bool{}
	var repaired []Line
	now := before
	status := Status("")
	if st.Fixer && needsBash(before) && !c.hasRepairProviders() && !(c.e.splitPayload() && (st.N == 6 || st.N == 11 || st.N == 15)) {
		said, ok := c.bashStep(st.N, o)
		now = c.look(st)
		if !ok {
			broken = append(broken, Line{Level: LevelFail, Text: "The bash doctor could not run this step"})
		}
		status = said
		if said == StatusFixed {
			for _, l := range before.Lines {
				if l.Level == LevelFixable && l.mend == nil {
					repaired = append(repaired, l)
				}
			}
		}
	}
	mended := false
	for _, l := range now.Lines {
		if l.mend == nil {
			continue
		}
		mended = true
		if err := l.mend(); err != nil {
			settled[l.Text] = true
			broken = append(broken, Line{Level: LevelFail, Text: l.Text}, Line{Level: LevelHint, Text: err.Error()})
		} else {
			repaired = append(repaired, l)
		}
	}
	if mended {
		now = c.look(st)
	}
	// A successful command is not evidence that the problem disappeared.
	// In particular the old Bash doctor may report "fixed" unconditionally.
	for _, done := range repaired {
		persists := false
		for _, l := range now.Lines {
			if l.Text == done.Text && (l.Level == LevelFail || l.Level == LevelFixable) {
				persists = true
				break
			}
		}
		if persists {
			settled[done.Text] = true
			broken = append(broken, Line{Level: LevelFail, Text: done.Text}, Line{Level: LevelHint, Text: "Repair did not resolve the problem"})
		} else {
			fixed = append(fixed, Line{Level: LevelFixed, Text: done.Fix})
		}
	}
	lines := append(fixed, broken...)
	for _, l := range now.Lines {
		switch {
		case settled[l.Text], l.Level == LevelPass && len(lines) > 0:
			continue
		case l.Level == LevelFixable:
			l = Line{Level: LevelFail, Text: l.Text}
		}
		lines = append(lines, l)
	}
	now.Lines = lines
	now.Status = (&step{lines: lines}).status()
	switch {
	case now.Status == StatusFail:
	case status == StatusFail:
		now.Status = StatusFail
	case len(fixed) > 0:
		now.Status = StatusFixed
	case status == StatusPass || status == StatusFixed:
		now.Status = status
	}
	return now
}

func hasNativeRepair(r StepResult) bool {
	for _, l := range r.Lines {
		if l.mend != nil {
			return true
		}
	}
	return false
}

func needsBash(r StepResult) bool {
	for _, l := range r.Lines {
		if l.mend == nil && (l.Level == LevelFixable || l.Level == LevelFail) {
			return true
		}
	}
	return r.Status == StatusSkip
}

func (c *checker) look(st Step) StepResult {
	s := &step{}
	st.check(c, s)
	return StepResult{N: st.N, ID: st.ID, Title: st.Title, Status: s.status(), Lines: s.lines, Missing: s.missing}
}

// bashDoctorTakesSteps is whether the installed setup knows --only and
// --report (sdata/lib/doctor.sh has _doctor_wants).
func (c *checker) bashDoctorTakesSteps() bool {
	data, err := os.ReadFile(filepath.Join(c.e.SetupDir, "sdata", "lib", "doctor.sh"))
	return err == nil && strings.Contains(string(data), "_doctor_wants()")
}

func (c *checker) setupCommand(o Options, args ...string) *exec.Cmd {
	return c.setupCommandAt(c.e.SetupDir, o, args...)
}

func (c *checker) setupCommandAt(root string, o Options, args ...string) *exec.Cmd {
	if o.Yes {
		args = append([]string{"-y"}, args...)
	}
	cmd := exec.Command(filepath.Join(root, "setup"), args...)
	cmd.Dir = root
	wd, _ := os.Getwd()
	cmd.Env = append(os.Environ(), "INIR_INVOKED_FROM="+wd, "INIR_CLI_DELEGATED=1")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, o.Out, o.Out
	return cmd
}

func (c *checker) bashWholeDoctor(o Options) {
	if isExec(filepath.Join(c.e.SetupDir, "setup")) {
		c.setupCommand(o, "doctor").Run()
	}
}

// bashStep runs `setup doctor --only=N` from where scripts/inir runs setup and
// reads the status it reports for the step. Step 1 installs packages and may
// ask for a password, so it runs in the open; the others are shown only when
// the repair fails.
func (c *checker) bashStep(n int, o Options) (Status, bool) {
	// An old setup without selective repairs could run its entire doctor
	// despite --only. Never broaden an explicitly selected repair.
	if !c.bashDoctorTakesSteps() || !isExec(filepath.Join(c.e.SetupDir, "setup")) {
		return "", false
	}
	report, err := os.CreateTemp("", "inir-doctor-report.*")
	if err != nil {
		return "", false
	}
	report.Close()
	defer os.Remove(report.Name())
	cmd := c.setupCommand(o, "doctor", "--only="+strconv.Itoa(n), "--report="+report.Name())
	var captured bytes.Buffer
	if n != 1 {
		cmd.Stdout, cmd.Stderr = &captured, &captured
	}
	cmd.Run() // its exit status is the step's, read from the report instead
	f, err := os.Open(report.Name())
	if err != nil {
		return "", false
	}
	defer f.Close()
	status := Status("")
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 && fields[0] == strconv.Itoa(n) {
			status = Status(fields[1])
		}
	}
	if status != StatusFixed && status != StatusPass {
		o.Out.Write(captured.Bytes())
	}
	return status, status != ""
}

// rebuildForQt is the step-15 pre-check of run_doctor_with_fixes: asked in a
// terminal, it rebuilds Quickshell for the installed Qt before checking.
func (c *checker) rebuildForQt(out io.Writer) {
	msg := ABIMismatch()
	if msg == "" {
		return
	}
	fmt.Fprintf(out, "\n  Quickshell was built for another Qt version: %s\n", msg)
	fmt.Fprintln(out, "  Quickshell uses Qt internals and asks to be rebuilt after every Qt update. Until then it can crash.")
	launcher := filepath.Join(c.e.payloadRoot(), "scripts", "inir")
	if c.e.payloadRoot() == "" || !isFile(launcher) {
		return
	}
	cmd := exec.Command("bash", launcher, "doctor", "--fix-abi")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, out, out
	cmd.Run()
}

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func lineText(l Line) string {
	switch l.Level {
	case LevelFixable:
		return l.Text + " (inir doctor fixes it)"
	case LevelFixed:
		return "Fixed: " + l.Text
	}
	return l.Text
}
