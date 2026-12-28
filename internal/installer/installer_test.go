package installer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/snowarch/inir-cli/internal/ui"
	"github.com/snowarch/inir-cli/internal/updatecheck"
)

func TestIsTTYRejectsNullDevice(t *testing.T) {
	f, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if isTTY(f) {
		t.Fatal("/dev/null is not an interactive terminal")
	}
}

func TestUpdateRunOwnsStatusAndLog(t *testing.T) {
	state := t.TempDir()
	setup := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("TEST_SETUP_EXIT", "0")
	script := `#!/bin/sh
[ "$1" = update ] && [ "$2" = -y ] && [ "$3" = --quiet ] || exit 90
status="$XDG_STATE_HOME/quickshell/user/update-status"
[ "$(cat "$status")" = updating ] || exit 91
printf 'progress:2:7:Syncing files\n' > "$status"
printf 'setup output\n'
if [ "$TEST_SETUP_EXIT" != 0 ]; then
    printf 'failed:%s:setup failure\n' "$TEST_SETUP_EXIT" > "$status"
    exit "$TEST_SETUP_EXIT"
fi
`
	setupPath := filepath.Join(setup, "setup")
	if err := os.WriteFile(setupPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	run, err := Start(setup, "update", []string{"--quiet"}, nil, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := run.Wait(); err != nil || run.ExitCode() != 0 {
		t.Fatalf("successful update: exit %d, err %v", run.ExitCode(), err)
	}
	if run.Log != updateLogPath() || run.Log != filepath.Join(state, "quickshell", "user", "update.log") {
		t.Fatalf("update log path = %q", run.Log)
	}
	if got, err := os.ReadFile(updateStatusPath()); err != nil || string(got) != "success\n" {
		t.Fatalf("success status = %q, err %v", got, err)
	}
	if got, err := os.ReadFile(run.Log); err != nil || !strings.Contains(string(got), "setup output") {
		t.Fatalf("update log = %q, err %v", got, err)
	}

	t.Setenv("TEST_SETUP_EXIT", "23")
	run, err = Start(setup, "update", []string{"--quiet"}, nil, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := run.Wait(); err == nil || run.ExitCode() != 23 {
		t.Fatalf("failed update: exit %d, err %v", run.ExitCode(), err)
	}
	if got, err := os.ReadFile(updateStatusPath()); err != nil || string(got) != "failed:23:setup failure\n" {
		t.Fatalf("failure status = %q, err %v", got, err)
	}
}

func TestFlagsCarryEveryChoice(t *testing.T) {
	optional := Packages{}.Optional()
	c := Choices{Groups: []string{"audio", "fonts"}, Extras: []string{extraYAMIS, extraFish}, Backup: false}
	args, env := c.Flags(optional)
	if want := []string{"--no-toolkit", "--no-screencapture"}; !slices.Equal(args, want) {
		t.Fatalf("args = %v, want %v", args, want)
	}
	for _, kv := range []string{
		"INIR_BACKUP_CONFIGS=no", "INIR_INSTALL_WALLS=no", "INIR_INSTALL_YAMIS=yes",
		"INIR_INSTALL_SDDM_THEME=no", "INIR_SET_DEFAULT_SHELL=true",
	} {
		if !slices.Contains(env, kv) {
			t.Errorf("env lacks %s: %v", kv, env)
		}
	}
}

func run(m *Progress, msgs ...any) {
	for _, msg := range msgs {
		m.Take(msg)
	}
}

func TestStagesFollowSetup(t *testing.T) {
	m := NewProgress(InstallStages())
	// --skip-deps: setup goes from conflicts straight to system.
	run(m,
		EventMsg{"info", "before any stage"},
		EventMsg{"stage", "conflicts"},
		EventMsg{"stage", "system"},
		EventMsg{"warn", "Could not wire inir.service"},
		EventMsg{"reboot", "Your user joined video"},
		EventMsg{"stage", "files"},
		EventMsg{"ok", "Fish shell config installed"},
	)
	got := map[string]Status{}
	for _, s := range m.Stages() {
		got[s.Key] = s.Status
	}
	want := map[string]Status{"conflicts": Done, "deps": Skipped, "system": Done, "files": Running, "finish": Waiting}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	if s := m.Stages()[2]; len(s.Warnings) != 1 {
		t.Errorf("system warnings = %v", s.Warnings)
	}
	if len(m.Reboot) != 1 || m.Stages()[3].Last != "Fish shell config installed" {
		t.Errorf("reboot %v, last %q", m.Reboot, m.Stages()[3].Last)
	}
	run(m, DoneMsg{errors.New("exit status 1")})
	if s := m.Stages(); s[3].Status != Failed || s[4].Status != Skipped {
		t.Errorf("after failure: files %v, finish %v", s[3].Status, s[4].Status)
	}
	if f := m.Failed(); f == nil || f.Title != "Shell and configs" {
		t.Errorf("failed stage = %v", f)
	}
}

func TestTailShowsWhatATerminalWould(t *testing.T) {
	m := NewProgress(InstallStages())
	run(m, EventMsg{"stage", "deps"}, OutputMsg("  0  0\r 37%  12M\r 50%  1M\x1b[K\r"), OutputMsg("\x1b[1m==> Done\x1b[0m"))
	if got := strings.Join(m.Log, "|"); got != "50%  1M|==> Done" {
		t.Errorf("tail = %q", got)
	}
}

func TestReviewSaysWhatHappens(t *testing.T) {
	s := System{OS: "arch", FirstRun: true, Configs: true, Others: []string{"dms-shell"}}
	say := func(c Choices) string { return strings.Join(Review(s, Packages{}, c), "\n") }
	if r := say(Choices{Backup: true, RemoveOthers: true}); !strings.Contains(r, "Removes dms-shell") {
		t.Errorf("review hides the removal:\n%s", r)
	}
	r := say(Choices{Backup: true, Extras: []string{extraSDDM}})
	for _, want := range []string{"pacman -Syu", "Keeps dms-shell", "Backs up your configs", "login screen"} {
		if !strings.Contains(r, want) {
			t.Errorf("review lacks %q:\n%s", want, r)
		}
	}
}

func TestDuration(t *testing.T) {
	for in, want := range map[string]string{"4s": "4s", "125s": "2m 05s", "3720s": "1h 02m"} {
		d, _ := time.ParseDuration(in)
		if got := Duration(d); got != want {
			t.Errorf("Duration(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestUpdateStagesFollowSetup(t *testing.T) {
	m := NewProgress(UpdateStages())
	// Nothing to pull: setup goes straight to syncing files.
	run(m,
		EventMsg{"stage", "2"},
		OutputMsg("  \x1b[32m●\x1b[0m \x1b[35m◉\x1b[0m \x1b[2m○\x1b[0m [2/7] Syncing files"),
		OutputMsg("  ✓ modules/ii/bar (3 files updated)"),
	)
	if len(m.Log) != 1 || !strings.Contains(m.Log[0], "modules/ii/bar") {
		t.Errorf("tail = %q, want only the file line", m.Log)
	}
	run(m,
		EventMsg{"ok", "Synced 1247 files"},
		EventMsg{"stage", "3"},
		EventMsg{"warn", "Could not refresh the inir launcher"},
		EventMsg{"stage", "7"},
	)
	s := m.Stages()
	if s[0].Status != Skipped || s[1].Status != Done || s[1].Last != "Synced 1247 files" {
		t.Fatalf("pull %v, sync %v %q", s[0].Status, s[1].Status, s[1].Last)
	}
	if len(s[2].Warnings) != 1 || s[3].Status != Skipped || s[6].Status != Running {
		t.Fatalf("setup check %v, finalizing %v, restart %v", s[2].Warnings, s[3].Status, s[6].Status)
	}
	m.Take(DoneMsg{})
	if f := m.Fraction(); f != 1 {
		t.Errorf("a finished update is %v done", f)
	}
}

func TestProgressCountsWhatItCan(t *testing.T) {
	m := NewProgress(UpdateStages())
	run(m, EventMsg{"stage", "1"}, EventMsg{"bytes", "qs-rs\t30000000\t60000000"})
	if stage, detail, measure := m.Doing(); stage != "Downloading" || detail != "qs-rs" || measure != "30.0 / 60.0 MB" {
		t.Errorf("doing %q %q %q", stage, detail, measure)
	}
	far := m.Fraction()
	run(m, EventMsg{"bytes", "qs-rs, inir-files\t30000000\t90000000"})
	if now := m.Fraction(); now < far {
		t.Errorf("the bar went back from %v to %v", far, now)
	}
	m = NewProgress(InstallStages())
	run(m, EventMsg{"stage", "deps"}, OutputMsg("[ 43/180] Installing qt6-base-0:6.12     100%"))
	if _, detail, measure := m.Doing(); detail != "qt6-base-0:6.12" || measure != "43 of 180" {
		t.Errorf("dnf: %q %q", detail, measure)
	}
	// pacman on a pipe, in the system's language.
	run(m, OutputMsg("Paquetes (2) niri-26.04-2.1  qt6-base-6.12.1-1"), OutputMsg("comprobando conjunto..."),
		OutputMsg(" niri-26.04-2.1-x86_64 descargando..."))
	if _, detail, measure := m.Doing(); detail != "downloading niri" || measure != "1 of 2" {
		t.Errorf("pacman downloads: %q %q", detail, measure)
	}
	run(m, OutputMsg("instalando niri..."), OutputMsg("instalando qt6-base..."))
	if _, detail, measure := m.Doing(); detail != "installing qt6-base" || measure != "2 of 2" {
		t.Errorf("pacman installs: %q %q", detail, measure)
	}
}

// Every state of the screen fits the terminal it is in, whatever its size.
// Every question shows its answers, down to the last one, on any terminal.
func TestQuestionsShowTheirAnswers(t *testing.T) {
	for _, size := range [][2]int{{120, 40}, {80, 24}, {58, 20}, {42, 13}, {40, 12}, {30, 9}} {
		w := &wizard{t: ui.Current(), sys: System{Name: "Arch Linux", OS: "arch", FirstRun: true, Configs: true, SDDM: true, Umbriel: true}}
		w.c = defaults(w.sys, w.pk, nil)
		s := newScreen(w.t, "install", "iNiR 3.3.3", "Arch Linux")
		var send func(tea.Msg)
		send = func(m tea.Msg) {
			_, cmd := s.Update(m)
			for cmd != nil {
				next := cmd()
				if _, moved := next.(tea.KeyPressMsg); next == nil || moved {
					return
				}
				if fmt.Sprintf("%T", next) != "huh.nextFieldMsg" && fmt.Sprintf("%T", next) != "huh.nextGroupMsg" {
					return
				}
				_, cmd = s.Update(next)
			}
		}
		send(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		w.ask(s)
		for _, q := range []struct{ title, last string }{
			{"Extras", "Fish"}, {"Where iNiR runs", "Hyprland"}, {"Back up", "Skip"},
		} {
			send(tea.KeyPressMsg{Code: tea.KeyEnter})
			send(tea.KeyPressMsg{Code: 'G', Text: "G"})
			view := ansi.Strip(s.View().Content)
			if !strings.Contains(view, q.title) || !strings.Contains(view, q.last) {
				t.Errorf("%dx%d: %q without %q:\n%s", size[0], size[1], q.title, q.last, view)
			}
			if rows := strings.Count(view, "\n") + 1; rows > size[1] {
				t.Errorf("%dx%d: %q takes %d rows", size[0], size[1], q.title, rows)
			}
		}
	}
}

func TestScreenFits(t *testing.T) {
	news := []updatecheck.Released{{Name: "iNiR", Version: "3.4.0", Date: "2027-01-10", Notes: []updatecheck.Note{
		{Kind: "new", Area: "Dock", Text: "A line long enough to wrap twice in a narrow terminal, so that what follows it shows whether the column holds"},
		{Kind: "fixed", Area: "Media", Text: "No cover from a file that is gone"}}}}
	for _, size := range [][2]int{{120, 40}, {80, 24}, {58, 20}, {40, 12}, {30, 9}} {
		w, h := size[0], size[1]
		u := &update{t: ui.Current(), was: install{version: "3.3.3"}, again: "inir update"}
		s := newScreen(u.t, "update", "iNiR 3.3.3", "prerelease")
		s.Update(tea.WindowSizeMsg{Width: w, Height: h})
		fits := func(state string) {
			t.Helper()
			rows := strings.Split(ansi.Strip(s.View().Content), "\n")
			if len(rows) > h {
				t.Errorf("%dx%d %s: %d rows", w, h, state, len(rows))
			}
			for _, r := range rows {
				if ansi.StringWidth(r) > w {
					t.Errorf("%dx%d %s: %d wide: %q", w, h, state, ansi.StringWidth(r), r)
				}
			}
		}
		fits("looking")
		u.found(s, updatecheck.News{From: "3.3.3", To: "3.4.0", Behind: 4, Releases: news}, true)
		fits("offering")
		s.run(NewProgress(UpdateStages()), func() {}, u.outcome)
		s.Update(EventMsg{"stage", "1"})
		s.Update(EventMsg{"bytes", "qs-rs, inir-accel, inir-files\t30000000\t60000000"})
		s.Update(EventMsg{"warn", "Could not refresh the inir launcher"})
		fits("running")
		s.Update(DoneMsg{errors.New("exit status 1")})
		fits("ended")
	}
}

const changelog = `# Changelog

## [Unreleased]

- Something on the branch

## [2.34.0] - 2026-10-20

### Added
- Live window previews ([#301](https://github.com/snowarch/iNiR/issues/301)), with a line long enough to wrap twice in a narrow terminal so the hang shows

### Contributors
Thanks to [@someone](https://github.com/someone).

## [2.33.0] - 2026-10-08

### Fixed
- Old things
`

func TestNews(t *testing.T) {
	got := updatecheck.Changelog(changelog, "2.33.0")
	if len(got) != 2 || got[0].Version != "" || got[1].Version != "2.34.0" || got[1].Date != "2026-10-20" {
		t.Fatalf("new releases, newest first: %+v", got)
	}
	n := got[1].Notes
	if len(n) != 1 || n[0].Kind != "new" || !strings.HasPrefix(n[0].Text, "Live window previews, with a line") {
		t.Errorf("a note keeps its words and loses its links: %+v", n)
	}
	out := ansi.Strip(strings.Join(newsRows(ui.Current(), got, "", 60), "\n"))
	for _, want := range []string{"iNiR 2.34.0 · 2026-10-20", "New", "• Live window previews"} {
		if !strings.Contains(out, want) {
			t.Errorf("news lack %q:\n%s", want, out)
		}
	}
	for _, not := range []string{"##", "https://", "Contributors", "someone"} {
		if strings.Contains(out, not) {
			t.Errorf("news keep %q:\n%s", not, out)
		}
	}
	notes := updatecheck.Commits([]string{"chore(version): 2.34.2", "fix(dock): b", "feat(iris): a", "no prefix"})
	want := []updatecheck.Note{{Kind: "new", Area: "iRiS", Text: "A"}, {Kind: "fixed", Area: "Dock", Text: "B"}, {Text: "no prefix"}}
	if !slices.Equal(notes, want) {
		t.Errorf("commits read %+v", notes)
	}
}
