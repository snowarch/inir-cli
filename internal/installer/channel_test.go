package installer

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/snowarch/inir-cli/internal/buildinfo"
	"github.com/snowarch/inir-cli/internal/doctor"
)

func sh(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %s", strings.Join(args, " "), out)
	}
	return strings.TrimSpace(string(out))
}

func commit(t *testing.T, dir, file, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	sh(t, dir, "add", "-A")
	sh(t, dir, "commit", "-qm", body)
}

func origin(t *testing.T) string {
	dir := t.TempDir()
	sh(t, dir, "init", "-qb", "main")
	commit(t, dir, "setup", "#!/bin/sh")
	commit(t, dir, "shell.qml", "stable")
	sh(t, dir, "switch", "-qc", "prerelease")
	commit(t, dir, "shell.qml", "prerelease")
	sh(t, dir, "switch", "-q", "main")
	return dir
}

func TestFollowGoesThereAndBack(t *testing.T) {
	from := origin(t)
	for name, how := range map[string][]string{
		"full":    {"clone", "-q"},
		"single":  {"clone", "-q", "--single-branch"},
		"shallow": {"clone", "-q", "--depth", "1"},
	} {
		repo := filepath.Join(t.TempDir(), "inir")
		sh(t, "", append(how, "file://"+from, repo)...)
		for _, branch := range []string{"prerelease", "main", "prerelease"} {
			if err := follow(repo, branch); err != nil {
				t.Fatalf("%s clone to %s: %v", name, branch, err)
			}
			if on := sh(t, repo, "rev-parse", "--abbrev-ref", "HEAD", "@{u}"); on != branch+"\norigin/"+branch {
				t.Errorf("%s clone is on %q, want %s following origin", name, on, branch)
			}
		}
		if body, _ := os.ReadFile(filepath.Join(repo, "shell.qml")); string(body) != "prerelease" {
			t.Errorf("%s clone holds %q", name, body)
		}
	}
}

func TestFollowKeepsLocalEdits(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "inir")
	sh(t, "", "clone", "-q", origin(t), repo)
	if err := os.WriteFile(filepath.Join(repo, "shell.qml"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := follow(repo, "prerelease")
	if err == nil || !strings.Contains(err.Error(), "shell.qml") || !strings.Contains(err.Error(), "stash") {
		t.Errorf("edits in the way: %v", err)
	}
	if on := sh(t, repo, "rev-parse", "--abbrev-ref", "HEAD"); on != "main" {
		t.Errorf("moved to %s", on)
	}
	if body, _ := os.ReadFile(filepath.Join(repo, "shell.qml")); string(body) != "mine" {
		t.Errorf("the edit became %q", body)
	}
}

func TestFollowOfflineChangesNothing(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "inir")
	from := origin(t)
	sh(t, "", "clone", "-q", from, repo)
	sh(t, repo, "remote", "set-url", "origin", filepath.Join(from, "gone"))
	if err := follow(repo, "prerelease"); err == nil || !strings.Contains(err.Error(), "could not download prerelease") {
		t.Errorf("offline: %v", err)
	}
	if on := sh(t, repo, "rev-parse", "--abbrev-ref", "HEAD"); on != "main" {
		t.Errorf("moved to %s", on)
	}
}

func TestChannelWords(t *testing.T) {
	for word, want := range map[string]string{
		"stable": "main", "main": "main", "prerelease": "prerelease", "testing": "prerelease", "beta": "prerelease",
	} {
		if c, ok := channelNamed(word); !ok || c.branch != want {
			t.Errorf("%q is %q, want %q", word, c.branch, want)
		}
	}
	if _, ok := channelNamed("nope"); ok {
		t.Error("nope is a channel")
	}
	if channelName("main") != "stable" || channelName("w/mine") != "w/mine" {
		t.Errorf("main is %q, a branch of yours %q", channelName("main"), channelName("w/mine"))
	}
}

func TestInstalledReadsTheCloneOfACopiedInstall(t *testing.T) {
	home, repo := t.TempDir(), filepath.Join(t.TempDir(), "inir")
	sh(t, "", "clone", "-q", origin(t), repo)
	was := sh(t, repo, "rev-parse", "HEAD")
	runtime := filepath.Join(home, ".config", "quickshell", "inir")
	record := filepath.Join(home, ".config", "inir", "version.json")
	for path, body := range map[string]string{
		filepath.Join(runtime, "setup"):     "#!/bin/sh",
		filepath.Join(runtime, "shell.qml"): "stable",
		record:                              `{"version": "3.1.1", "commit": "` + was[:8] + `", "repoPath": "` + repo + `", "installMode": "repo-copy", "updateStrategy": "repo-setup"}`,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	for _, k := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "DOTS_CORE_CONFDIR", "INIR_RUNTIME_DIR", "INIR_SETUP_DIR"} {
		t.Setenv(k, "")
	}
	if err := follow(repo, "prerelease"); err != nil {
		t.Fatal(err)
	}
	env := doctor.NewEnv()
	in := installed(env, env.SetupDir)
	if in.repo != repo || in.dir != repo || in.version != "3.1.1" || in.commit != was {
		t.Errorf("installed = %+v, want the clone %s at %s", in, repo, was)
	}
	if in.head() == was {
		t.Error("the clone moved and head did not")
	}
}

func TestKeepCLI(t *testing.T) {
	was := buildinfo.Version
	t.Cleanup(func() { buildinfo.Version = was })
	buildinfo.Version = "0.2.20"
	pin := func(v string) string { return `{"cli":{"version":"` + v + `"}}` }
	for _, c := range []struct {
		name, here, there string
		keep              bool
	}{
		{"going to an older one", "0.2.9", "0.2.9", true},
		{"a checkout behind", "0.2.9", "0.2.21", false},
		{"the same", "0.2.20", "0.2.20", false},
		{"a newer one", "0.2.21", "0.2.21", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("INIR_FETCH_CLI", "")
			origin, repo := t.TempDir(), filepath.Join(t.TempDir(), "repo")
			sh(t, origin, "init", "-q", "-b", "main")
			if err := os.MkdirAll(filepath.Join(origin, "sdata"), 0o755); err != nil {
				t.Fatal(err)
			}
			commit(t, origin, "sdata/prebuilt.json", pin(c.here))
			sh(t, origin, "clone", "-q", origin, repo)
			if c.there != c.here {
				commit(t, origin, "sdata/prebuilt.json", pin(c.there))
			}
			keepCLI(repo)
			if got := os.Getenv("INIR_FETCH_CLI") == "0"; got != c.keep {
				t.Fatalf("keeps %v, want %v", got, c.keep)
			}
		})
	}
}
