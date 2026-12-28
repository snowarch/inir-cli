package installer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"

	"github.com/snowarch/inir-cli/internal/doctor"
	"github.com/snowarch/inir-cli/internal/ui"
	"github.com/snowarch/inir-cli/internal/updatecheck"
)

type channel struct {
	name, branch, desc string
	also               []string
}

var channels = []channel{
	{"stable", "main", "Released versions, for everyday use", []string{"release", "released"}},
	{"prerelease", "prerelease", "The newest work, to test it before its release", []string{"testing", "test", "beta", "pre", "dev"}},
}

func channelNamed(word string) (channel, bool) {
	i := slices.IndexFunc(channels, func(c channel) bool {
		return word == c.name || word == c.branch || slices.Contains(c.also, word)
	})
	if i < 0 {
		return channel{}, false
	}
	return channels[i], true
}

func channelName(branch string) string {
	for _, c := range channels {
		if c.branch == branch {
			return c.name
		}
	}
	return branch
}
func Channel(args []string) int {
	log := ui.Log("inir channel")
	var word string
	for _, a := range args {
		switch {
		case a == "-y" || a == "--yes":
		case word == "" && !strings.HasPrefix(a, "-"):
			word = strings.ToLower(a)
		default:
			log.Error("usage: inir channel [stable|prerelease] [-y]")
			return 2
		}
	}
	to, known := channelNamed(word)
	if word != "" && !known {
		log.Error("no such channel, pick stable or prerelease", "channel", word)
		return 2
	}
	env := doctor.NewEnv()
	was := installed(env, SetupDir(env))
	if was.repo == "" || env.Version().UpdateStrategy() == "package-manager" {
		log.Error("a package brings iNiR here, so the package decides which version you get")
		return 1
	}
	branch := git(was.repo, "rev-parse", "--abbrev-ref", "HEAD")
	asks := Interactive(args)
	if word == "" && !asks {
		fmt.Println(channelName(branch))
		return 0
	}
	t := ui.Current()
	if asks {
		ui.Header(os.Stdout, t, "inir channel", "iNiR "+was.version+" · "+channelName(branch))
		lipgloss.Println()
	}
	if word == "" {
		picked, err := pickChannel(t, branch)
		if err != nil && !errors.Is(err, huh.ErrUserAborted) {
			log.Error(err)
			return 1
		}
		if err != nil {
			ui.Card(os.Stdout, t.Muted, "Nothing changed. You are on "+channelName(branch)+".")
			return 1
		}
		to = picked
	}
	if to.branch == branch {
		say := "You are on " + to.name + ". inir update brings what is new."
		if asks {
			ui.Card(os.Stdout, t.Success, say)
		} else {
			fmt.Println(say)
		}
		return 0
	}
	if err := follow(was.repo, to.branch); err != nil {
		if !asks {
			log.Error(err)
			return 1
		}
		ui.Card(os.Stdout, t.Error, lipgloss.NewStyle().Width(min(ui.Width(), 96)-8).Render(
			"Nothing changed: you are still on "+channelName(branch)+".\n\n"+err.Error()))
		return 1
	}
	keepCLI(was.repo)
	code, again := 0, "inir channel "+to.name
	if asks {
		u := &update{t: t, was: was, again: again}
		if accessible() {
			code = u.plain(false)
		} else {
			s := u.screen()
			s.first = func() tea.Msg {
				// The branch is switched already: what it brings is from the commit that ran to the one checked out.
				n := updatecheck.News{From: was.version, To: Version(was.repo), Releases: updatecheck.Between(context.Background(), was.repo, was.commit, "HEAD", was.version)}
				return func(s *screen) tea.Cmd { return u.found(s, n, false) }
			}
			code = u.show(s)
		}
	} else {
		setup := exec.Command(filepath.Join(was.repo, "setup"), "-y", "update")
		setup.Env = append(os.Environ(), "INIR_CLI_DELEGATED=1")
		setup.Stdin, setup.Stdout, setup.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := setup.Run(); err != nil {
			log.Error("the update did not finish, "+again+" tries again", "err", err)
			code = 1
		}
	}
	if code != 0 && env.Version().InstallMode() == "repo-copy" && installed(env, was.dir).commit == was.commit {
		git(was.repo, "switch", "--quiet", branch)
	}
	return code
}

func pickChannel(t ui.Theme, branch string) (channel, error) {
	var options []huh.Option[string]
	picked := branch
	for _, c := range channels {
		label := fmt.Sprintf("%-11s %s", c.name, c.desc)
		if c.branch == branch {
			label += " · now"
		}
		options = append(options, huh.NewOption(label, c.branch))
	}
	keys := ui.FormKeys()
	keys.Quit = key.NewBinding(key.WithKeys("esc", "ctrl+c"))
	keys.Select.Filter.SetEnabled(false)
	err := huh.NewForm(huh.NewGroup(huh.NewSelect[string]().
		Title("Which iNiR do you want?").
		Description("Change back any time. inir rollback undoes it, settings included.").
		Options(options...).Value(&picked),
	)).WithTheme(ui.FormTheme(t)).WithKeyMap(keys).WithWidth(min(ui.Width()-4, 88)).
		WithAccessible(os.Getenv("ACCESSIBLE") != "").Run()
	c, _ := channelNamed(picked)
	return c, err
}
func follow(repo, branch string) error {
	run := func(args ...string) error {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "LC_ALL=C", "GIT_TERMINAL_PROMPT=0")
		out, err := cmd.CombinedOutput()
		if err == nil {
			return nil
		}
		why := strings.TrimSpace(string(out))
		if strings.Contains(why, "would be overwritten") {
			why += "\n\nPut your edits aside and try again: git -C " + repo + " stash -u"
		}
		return errors.New(why)
	}
	covers := []string{"+refs/heads/*:refs/remotes/origin/*", "+refs/heads/" + branch + ":refs/remotes/origin/" + branch}
	if !slices.ContainsFunc(lines(git(repo, "config", "--get-all", "remote.origin.fetch")),
		func(l string) bool { return slices.Contains(covers, l) }) {
		if err := run("remote", "set-branches", "--add", "origin", branch); err != nil {
			return err
		}
	}
	if err := run("fetch", "--quiet", "origin", branch); err != nil {
		return fmt.Errorf("could not download %s:\n%w", branch, err)
	}
	if gitOK(repo, "show-ref", "--verify", "--quiet", "refs/heads/"+branch) {
		return run("switch", "--quiet", branch)
	}
	return run("switch", "--quiet", "--create", branch, "--track", "origin/"+branch)
}
