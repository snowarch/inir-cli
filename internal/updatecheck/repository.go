package updatecheck

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// FetchedEnv tells setup's check that origin was fetched by who started it.
const FetchedEnv = "INIR_FETCHED"

// TrackingBranch matches setup's rule. Unlike the dashboard's check, the
// installer must not silently substitute another remote branch for a missing
// branch of a named checkout.
func TrackingBranch(ctx context.Context, repo string) string {
	branch, err := git(ctx, repo, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil || branch == "HEAD" || branch == "" {
		return "main"
	}
	return branch
}

// RepositoryState has the established setup exit-code contract: behind=0,
// current=1, unavailable=2, ahead=3, diverged=4.
func RepositoryState(ctx context.Context, repo, branch string) int {
	// The update screen fetched to show what is new, and says so.
	if os.Getenv(FetchedEnv) != "1" {
		if _, err := git(ctx, repo, "fetch", "origin", "--quiet"); err != nil {
			return 2
		}
	}
	counts, err := git(ctx, repo, "rev-list", "--left-right", "--count", "HEAD...refs/remotes/origin/"+branch)
	var ahead, behind int
	if err != nil {
		return 2
	}
	if n, err := fmt.Sscan(counts, &ahead, &behind); err != nil || n != 2 || ahead < 0 || behind < 0 {
		return 2
	}
	switch {
	case ahead == 0 && behind == 0:
		return 1
	case ahead == 0:
		return 0
	case behind == 0:
		return 3
	default:
		return 4
	}
}

func cleanRepository(ctx context.Context, repo string) bool {
	if _, err := os.Stat(filepath.Join(repo, ".git")); err != nil {
		return false
	}
	status, err := git(ctx, repo, "status", "--porcelain", "--untracked-files=normal")
	return err == nil && status == ""
}

// rewrittenLineage proves HEAD is part of the previous published remote
// history, not merely that the working tree is clean. Return the exact SHA
// pair so realignment can recheck it before changing the worktree.
func rewrittenLineage(ctx context.Context, repo, branch string) (head, remote string, ok bool) {
	current, err := git(ctx, repo, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || current != branch {
		return "", "", false
	}
	head, err = git(ctx, repo, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", "", false
	}
	ref := "refs/remotes/origin/" + branch
	remote, err = git(ctx, repo, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", "", false
	}
	previous, err := git(ctx, repo, "rev-parse", "--verify", ref+"@{1}^{commit}")
	if err != nil {
		return "", "", false
	}
	if _, err = git(ctx, repo, "merge-base", "--is-ancestor", head, previous); err != nil {
		return "", "", false
	}
	if _, err = git(ctx, repo, "merge-base", "--is-ancestor", previous, remote); err == nil {
		return "", "", false
	} else {
		var exit *exec.ExitError
		// The git helper may attach stderr to a failure. Anything except a
		// definite non-ancestor result is insufficient evidence to reset.
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return "", "", false
		}
	}
	return head, remote, true
}

func rewriteDetected(ctx context.Context, repo, branch string) bool {
	subject, err := git(ctx, repo, "reflog", "show", "-1", "--format=%gs", "refs/remotes/origin/"+branch)
	if err != nil || !strings.Contains(subject, "forced-update") {
		return false
	}
	_, _, ok := rewrittenLineage(ctx, repo, branch)
	return ok
}

// worktreeGit deliberately retains the user's normal Git filters and checkout
// configuration when a command actually writes the worktree.
func worktreeGit(ctx context.Context, repo string, out, errOut io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	cmd.Stdout, cmd.Stderr = out, errOut
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd.Run()
}

func realignRepository(ctx context.Context, repo, branch string, out, errOut io.Writer) int {
	if _, err := git(ctx, repo, "rev-parse", "--verify", "refs/remotes/origin/"+branch+"^{commit}"); err != nil {
		return 2
	}
	if !cleanRepository(ctx, repo) {
		return 3
	}
	head, remote, ok := rewrittenLineage(ctx, repo, branch)
	if !ok {
		return 6
	}
	now := time.Now()
	ref := fmt.Sprintf("refs/inir/recovery/%s-%s-%09d-%s", branch, now.Format("20060102-150405"), now.Nanosecond(), head[:8])
	if _, err := git(ctx, repo, "update-ref", ref, head, strings.Repeat("0", len(head))); err != nil {
		return 4
	}
	if current, target, safe := rewrittenLineage(ctx, repo, branch); !safe || current != head || target != remote || !cleanRepository(ctx, repo) {
		fmt.Fprintln(errOut, "Checkout or remote changed during recovery; no reset performed. Recovery ref:", ref)
		return 6
	}
	// --keep refuses to overwrite working-tree changes even if they appeared
	// after our clean check. The recovery ref retains the exact previous HEAD.
	if err := worktreeGit(ctx, repo, io.Discard, errOut, "reset", "--keep", remote); err != nil {
		fmt.Fprintln(errOut, "Recovery ref:", ref)
		return 5
	}
	fmt.Fprintln(out, ref)
	return 0
}

func RepositoryCommand(ctx context.Context, args []string, out, errOut io.Writer) int {
	if len(args) == 1 && args[0] == "--probe" {
		fmt.Fprintln(out, "repository-update-v1")
		return 0
	}
	if len(args) < 2 || len(args) > 3 || !filepath.IsAbs(args[1]) {
		fmt.Fprintln(errOut, "usage: inir cli repository-update ACTION REPO [BRANCH]")
		return 2
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	action, repo := args[0], args[1]
	branch := TrackingBranch(ctx, repo)
	if len(args) == 3 {
		branch = args[2]
	}
	if _, err := git(ctx, repo, "check-ref-format", "refs/heads/"+branch); err != nil {
		return 2
	}
	remote := "refs/remotes/origin/" + branch
	switch action {
	case "branch":
		fmt.Fprintln(out, branch)
		return 0
	case "clean":
		if cleanRepository(ctx, repo) {
			return 0
		}
		return 1
	case "check":
		return RepositoryState(ctx, repo, branch)
	case "rewrite":
		if rewriteDetected(ctx, repo, branch) {
			return 0
		}
		return 1
	case "realign":
		return realignRepository(ctx, repo, branch, out, errOut)
	case "pull":
		current, err := git(ctx, repo, "symbolic-ref", "--quiet", "--short", "HEAD")
		if err != nil || current != branch {
			fmt.Fprintln(errOut, "Refusing to pull: checkout branch changed or is detached")
			return 1
		}
		if err := worktreeGit(ctx, repo, out, errOut, "pull", "--ff-only", "origin", branch); err != nil {
			return 1
		}
		return 0
	case "incoming", "outgoing":
		rangeRef := "HEAD.." + remote
		if action == "outgoing" {
			rangeRef = remote + "..HEAD"
		}
		log, err := git(ctx, repo, "log", "--oneline", "-10", rangeRef)
		if err != nil {
			return 1
		}
		if log != "" {
			fmt.Fprintln(out, log)
		}
		return 0
	case "remote-commit":
		sha, err := git(ctx, repo, "rev-parse", "--short", remote)
		if err != nil {
			fmt.Fprintln(out, "unknown")
		} else {
			fmt.Fprintln(out, sha)
		}
		return 0
	default:
		return 2
	}
}
