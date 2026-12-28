package installer

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"

	"github.com/snowarch/inir-cli/internal/doctor"
	"github.com/snowarch/inir-cli/internal/ui"
	"github.com/snowarch/inir-cli/internal/updatecheck"
)

type install struct {
	dir, repo, version, commit string
}

func installed(env *doctor.Env, dir string) install {
	in := install{dir: dir, repo: env.Checkout(dir)}
	if in.repo != "" {
		in.dir = in.repo
	}
	in.version, in.commit = Version(in.dir), in.head()
	if in.repo == "" {
		return in
	}
	if v := env.Version(); v.InstallMode() == "repo-copy" {
		if version := v.Field("version"); version != "" {
			in.version = version
		}
		if commit := v.Field("commit"); commit != "" {
			in.commit = git(in.dir, "rev-parse", "--verify", "--quiet", commit+"^{commit}")
		}
	}
	return in
}

func (in install) head() string {
	if in.repo == "" {
		return ""
	}
	return git(in.repo, "rev-parse", "HEAD")
}

// Update is `inir update` for a person at a terminal: what is coming, one
// question, how far it is and how it went, on one screen.
func Update(args []string) int {
	t := ui.Current()
	env := doctor.NewEnv()
	setupDir := SetupDir(env)
	if setupDir == "" {
		return failUpdate("no iNiR checkout found; from the folder you cloned iNiR into run: ./setup update")
	}
	was := installed(env, setupDir)
	has := func(flags ...string) bool {
		return slices.ContainsFunc(flags, func(f string) bool { return slices.Contains(args, f) })
	}
	simulate, yes := has("--simulate", "--dry-run"), has("-y", "--yes")
	if !isTTY(os.Stdin) || !isTTY(os.Stdout) {
		if !yes && !simulate {
			return failUpdate("a non-interactive update needs --yes")
		}
		return applyQuiet(was, args)
	}
	u := &update{t: t, was: was, args: args, simulate: simulate, again: "inir update"}
	if accessible() {
		return u.plain(!yes && !simulate && !has("--local"))
	}
	s := u.screen()
	// The shell opens a terminal of its own for this (-q): the last screen waits there for a key.
	s.stays = !yes || has("-q", "--quiet")
	switch {
	case has("--local"):
		s.first = u.start(s)
	default:
		s.first = func() tea.Msg {
			news, err := updatecheck.Look(context.Background(), was.repo, was.version, was.commit, !simulate)
			u.fetched = err == nil && !simulate
			return func(s *screen) tea.Cmd { return u.found(s, news, !yes && !simulate) }
		}
	}
	return u.show(s)
}

// update is one run of setup's update and what the person sees of it.
type update struct {
	t        ui.Theme
	was      install
	args     []string
	simulate bool
	again    string // the command that tries it again
	news     updatecheck.News
	fetched  bool
	program  *tea.Program
	run      *Run
}

func (u *update) screen() *screen {
	s := newScreen(u.t, "update", "iNiR "+u.was.version, "")
	if u.was.repo != "" {
		s.sub = channelName(git(u.was.repo, "rev-parse", "--abbrev-ref", "HEAD"))
	}
	return s
}

func (u *update) show(s *screen) int {
	u.program = tea.NewProgram(s)
	code := s.show(u.program, func() string { return u.run.Log })
	if u.run != nil && u.run.ExitCode() != 0 {
		return u.run.ExitCode()
	}
	return code
}

// found is what the look for something new brought: the offer or, with
// nothing to decide, the update itself.
func (u *update) found(s *screen, news updatecheck.News, ask bool) tea.Cmd {
	u.news = news
	if u.simulate { // shows what the newest release says
		changelog, _ := os.ReadFile(filepath.Join(u.was.dir, "CHANGELOG.md"))
		if all := updatecheck.Changelog(string(changelog), "0.0.0"); len(all) > 0 {
			u.news.Releases = all[:1]
		}
	}
	if news.To != news.From {
		s.name = "iNiR " + news.To
		s.sub = "you have " + news.From + " · " + s.sub
	}
	body := func(w int) []string { return newsRows(u.t, u.news.Releases, s.name, w) }
	if !ask || len(news.Releases) == 0 && news.Behind == 0 {
		s.fill(body)
		return u.start(s)
	}
	s.offer(body, "Your settings and edits stay. inir rollback goes back.", func(button int) tea.Cmd {
		if button == 1 {
			return s.leave()
		}
		return u.start(s)
	}, "Update", "Not now")
	return nil
}

func (u *update) launch(send func(any)) (*Run, error) {
	// Most updates never need root; when one does and there is no sudo ticket,
	// it fails and says so at the end instead of waiting on a hidden prompt.
	detach := exec.Command("sudo", "-n", "true").Run() != nil
	var env []string
	if u.fetched {
		env = []string{updatecheck.FetchedEnv + "=1"}
	}
	run, err := Start(u.was.dir, "update", u.args, env, detach, send)
	u.run = run
	return run, err
}

func (u *update) start(s *screen) tea.Cmd {
	next := s.run(NewProgress(UpdateStages()), func() { u.run.Stop() }, u.outcome)
	return tea.Batch(next, func() tea.Msg {
		if _, err := u.launch(func(m any) { u.program.Send(m) }); err != nil {
			return DoneMsg{err}
		}
		return nil
	})
}

func (u *update) plain(ask bool) int {
	if ask {
		fmt.Println("Looking for what is new")
		var err error
		u.news, err = updatecheck.Look(context.Background(), u.was.repo, u.was.version, u.was.commit, true)
		u.fetched = err == nil
		if len(u.news.Releases) > 0 || u.news.Behind > 0 {
			fmt.Println(strings.Join(newsRows(u.t, u.news.Releases, "", min(ui.Width(), 96)), "\n"))
			ok := true
			err := huh.NewConfirm().Title("Update iNiR "+u.was.version+" to "+u.news.To+"?").
				Affirmative("Update").Negative("Not now").Value(&ok).RunAccessible(os.Stdout, os.Stdin)
			if err != nil || !ok {
				fmt.Println("Nothing changed. Run inir update whenever you are ready.")
				return 1
			}
		}
	}
	code := plainRun(u.t, UpdateStages(), u.launch, u.outcome)
	if u.run != nil && u.run.ExitCode() != 0 {
		return u.run.ExitCode()
	}
	return code
}

func applyQuiet(was install, args []string) int {
	detach := exec.Command("sudo", "-n", "true").Run() != nil
	run, err := Start(was.dir, "update", args, nil, detach, nil)
	if err != nil {
		return failUpdate(err.Error())
	}
	if err := run.Wait(); err != nil {
		return run.ExitCode()
	}
	return 0
}

func failUpdate(message string) int {
	path := updateLogPath()
	if os.MkdirAll(filepath.Dir(path), 0o755) == nil {
		_ = os.WriteFile(path, []byte(message+"\n"), 0o644)
	}
	_ = writeUpdateStatus("failed:1:" + message)
	ui.Log("inir update").Error(message)
	return 1
}

func (u *update) outcome(p *Progress) outcome {
	t, was := u.t, u.was
	o := outcome{tone: t.Success, mark: ui.G.Done}
	after, head := Version(was.dir), was.head()
	failed := p.Failed() != nil || p.Err != nil
	switch {
	case p.Stopped:
		o = outcome{tone: t.Warning, mark: "!", head: "Update stopped", code: 1,
			detail: []string{"inir rollback undoes what already ran; " + u.again + " starts over."}}
	case u.run == nil:
		o = outcome{tone: t.Error, mark: ui.G.Failed, head: "The update could not start", code: 1}
		if p.Err != nil {
			o.reason = []string{p.Err.Error()}
		}
	case failed && wentBack(u.run.Log):
		// setup already put the old version back (rc 24); a rollback hint would undo nothing
		o = outcome{tone: t.Error, mark: ui.G.Failed, head: "Still on iNiR " + was.version, code: 1,
			detail: []string{"The new version did not load, so iNiR put back the one you had.",
				u.again + " tries it again; inir logs shows what failed."}}
	case failed:
		o = outcome{tone: t.Error, mark: ui.G.Failed, head: "The update stopped", code: 1, reason: lastLines(u.run.Log, 6)}
		if s := p.Failed(); s != nil {
			o.head += " at " + strings.ToLower(s.Title)
		}
		// setup says why in one sentence, and whether anything changed.
		if why := failureReason(); why != "" {
			o.detail = []string{why}
		} else {
			o.detail = []string{"inir rollback goes back to how it was."}
		}
	case u.simulate:
		o.head, o.detail = "Rehearsal done", []string{"Nothing changed."}
	case head == was.commit && after == was.version && len(u.news.Releases) == 0:
		o.head, o.detail = "iNiR "+after+" is up to date", nil
	default:
		o.head = "iNiR " + after + " is in place"
		o.detail = []string{"Something off? inir rollback goes back."}
	}
	return o
}

// failureReason is the sentence setup left for the shell when it gave up.
func failureReason() string {
	b, _ := os.ReadFile(updateStatusPath())
	f := strings.SplitN(strings.TrimSpace(string(b)), ":", 3)
	if len(f) < 3 || f[0] != "failed" {
		return ""
	}
	return strings.TrimSpace(f[2])
}

// setup's last words: the "Update not applied" alert, whose message names ./setup rollback only when it couldn't go back
func wentBack(log string) bool {
	tail := lastLines(log, 6)
	i := slices.IndexFunc(tail, func(l string) bool { return strings.Contains(l, "Update not applied") })
	return i >= 0 && !slices.ContainsFunc(tail[i:], func(l string) bool { return strings.Contains(l, "setup rollback") })
}

// Version is the checkout's VERSION, as setup reads it.
func Version(dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, "VERSION"))
	v, _, _ := strings.Cut(string(b), "\n")
	return strings.TrimSpace(v)
}

func git(dir string, args ...string) string {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func gitOK(dir string, args ...string) bool {
	return exec.Command("git", append([]string{"-C", dir}, args...)...).Run() == nil
}

func lines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}
