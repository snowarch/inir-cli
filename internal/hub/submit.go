package hub

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// HubRepo is the official hub on GitHub: where items are submitted, voted on and counted.
const HubRepo = "snowarch/inir-hub"

// A submission validates against the same branch it targets. An arbitrary
// local revision is useful for check, but cannot identify a PR destination.
func submissionTarget(base string) (string, error) {
	switch branch := filepath.Base(base); branch {
	case "main", "prerelease":
		return branch, nil
	default:
		return "", fail(ExitUsage, "submit --base must name main or prerelease (for example origin/prerelease); use hub check for an arbitrary revision")
	}
}

// Submit sends one item of a hub checkout to the official hub as a pull request: it checks the item as CI will,
// commits it on its own branch, pushes to the person's fork (made if missing) and opens the PR with the reviewer's
// card as its body. dryRun checks and prints the steps without running any of them.
func (r *Repo) Submit(dir, base string, dryRun bool, say func(string)) error {
	target, err := submissionTarget(base)
	if err != nil {
		return err
	}
	abs, _ := filepath.Abs(dir)
	entries := r.Check(base, false)
	if len(r.Errors) > 0 {
		return fail(ExitError, "%d error(s): fix them before submitting", len(r.Errors))
	}
	if len(entries) != 1 || r.rel(entries[0].folder) != r.rel(abs) {
		return fail(ExitUsage, "inir hub submit ITEM_DIR (one item folder of this hub)")
	}
	e := entries[0]
	version, name := text(e.item, "version"), orDefault(text(e.item, "name"), e.id)
	cards := r.Audit([]string{abs})
	body := "Submitted with `inir hub submit`.\n\n"
	if len(cards) == 1 {
		body += cards[0].Markdown()
	}
	say(fmt.Sprintf("%s %s checks out (%d warning(s))", e.id, version, len(r.Warnings)))
	say("Target: " + HubRepo + ":" + target + " (checked against " + base + ")")
	// Neither publishing branch is a submission branch, even for maintainers.
	branch := r.git("rev-parse", "--abbrev-ref", "HEAD")
	newBranch := branch == "main" || branch == "prerelease" || branch == "HEAD" || branch == ""
	if newBranch {
		branch = "submit/" + e.id + "-" + version
	}
	if dryRun {
		if newBranch {
			say("would create branch " + branch)
		}
		say("would commit only " + r.rel(abs) + " and docs/" + e.id)
		say("would push " + branch + " and open a pull request against " + target)
		return nil
	}

	run := func(args ...string) (string, error) {
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = r.Root
		out, err := cmd.Output()
		if err != nil {
			msg := err.Error()
			if x, ok := err.(*exec.ExitError); ok && len(x.Stderr) > 0 {
				msg = strings.TrimSpace(string(x.Stderr))
			}
			return "", fail(ExitError, "%s: %s", strings.Join(args[:2], " "), msg)
		}
		return strings.TrimSpace(string(out)), nil
	}

	if exec.Command("gh", "auth", "status").Run() != nil {
		say("gh is missing or logged out, so the rest is yours: commit the folder on a branch, push it to your fork of " +
			HubRepo + ", and open a pull request against " + target + " at https://github.com/" + HubRepo + "/compare/" + target + "... (paste the card from `inir hub audit --markdown " + r.rel(abs) + "`)")
		return nil
	}

	if newBranch {
		if _, err := run("git", "switch", "-c", branch); err != nil {
			return err
		}
	}
	paths := []string{r.rel(abs)}
	docs := "docs/" + e.id
	if isDir(filepath.Join(r.Root, docs)) || r.git("ls-files", "--", docs) != "" {
		paths = append(paths, docs)
	}
	if _, err := run(append([]string{"git", "add", "-A", "--"}, paths...)...); err != nil {
		return err
	}
	if exec.Command("git", append([]string{"-C", r.Root, "diff", "--cached", "--quiet", "--"}, paths...)...).Run() != nil {
		if _, err := run(append([]string{"git", "commit", "--only", "-m", fmt.Sprintf("feat(%s): %s %s", e.kind.Name, e.id, version), "--"}, paths...)...); err != nil {
			return err
		}
	}

	// Where to push: this checkout if it is a fork of the hub (or the hub and they can write to it), else a fork
	// gh makes now.
	var view struct {
		NameWithOwner string
		IsFork        bool
		Parent        struct {
			Owner struct{ Login string }
			Name  string
		}
		ViewerPermission string
	}
	viewCmd := exec.Command("gh", "repo", "view", "--json", "nameWithOwner,isFork,parent,viewerPermission")
	viewCmd.Dir = r.Root
	if b, err := viewCmd.Output(); err == nil {
		json.Unmarshal(b, &view)
	}
	remote, owner := "origin", strings.Split(view.NameWithOwner, "/")[0]
	forkOfHub := view.IsFork && view.Parent.Owner.Login+"/"+view.Parent.Name == HubRepo
	canWrite := view.NameWithOwner == HubRepo && slices.Contains([]string{"ADMIN", "MAINTAIN", "WRITE"}, view.ViewerPermission)
	if !forkOfHub && !canWrite {
		remote = "fork"
		owner, err = forkForSubmission(view.NameWithOwner, remote, run)
		if err != nil {
			return err
		}
	}
	if _, err := run("git", "push", "-u", remote, branch); err != nil {
		return err
	}
	url, err := run("gh", "pr", "create", "--repo", HubRepo, "--base", target, "--head", owner+":"+branch,
		"--title", fmt.Sprintf("%s: %s %s", e.kind.Name, name, version), "--body", body)
	if err != nil {
		return err
	}
	say("opened " + url + ": Check and the Hub's ownership and review policy determine whether it can merge")
	return nil
}

// gh only accepts --remote for the current checkout. Verify its identity first.
func forkForSubmission(repo, remote string, run func(...string) (string, error)) (string, error) {
	if !strings.EqualFold(repo, HubRepo) {
		return "", fail(ExitError, "cannot verify the current repository as %s or its fork", HubRepo)
	}
	login, err := run("gh", "api", "user", "-q", ".login")
	if err != nil {
		return "", err
	}
	if login == "" {
		return "", fail(ExitError, "cannot determine the GitHub account for the fork")
	}
	if _, err := run("gh", "repo", "fork", "--remote", "--remote-name", remote); err != nil {
		return "", err
	}
	return login, nil
}
