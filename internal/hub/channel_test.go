package hub

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestTheBaseBranchPicksTheCatalogue(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("INIR_HUB_SOURCES", "")
	repo := filepath.Join(dir, "repo")
	git := func(args ...string) string {
		out, err := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	os.MkdirAll(repo, 0o755)
	git("init", "-q", "-b", "main")
	git("commit", "-q", "--allow-empty", "-m", "a")
	git("checkout", "-q", "-b", "prerelease")
	old := git("rev-parse", "HEAD")
	git("commit", "-q", "--allow-empty", "-m", "b")
	base := git("rev-parse", "HEAD")

	index := func(name, head, items string) string {
		at := filepath.Join(dir, name)
		os.MkdirAll(at, 0o755)
		os.WriteFile(filepath.Join(at, "index.json"), []byte(`{"schema": 1, "name": "`+name+`", `+head+`"items": [`+items+`]}`), 0o644)
		return at
	}
	family := func(version string) string {
		return `{"id": "ii", "kind": "family", "provides": "modules/ii", "version": "` + version + `", "package": "packages/x"}`
	}
	widget := func(id, version string) string {
		return `{"id": "` + id + `", "kind": "widget", "version": "` + version + `", "package": "packages/x"}`
	}
	official, prerelease := Official, Prerelease
	t.Cleanup(func() { Official, Prerelease = official, prerelease })
	Official = index("main", `"blocked": [{"id": "new-one", "reason": "bad"}], `,
		family("2.36.2")+","+widget("clock", "1.0.5"))
	Prerelease = index("pre", `"base": "`+base+`", `,
		family("2.36.27")+","+widget("clock", "1.0.4")+","+widget("new-one", "1.0.0"))

	e := &Env{ConfigHome: filepath.Join(dir, "config"), State: filepath.Join(dir, "state"), Cache: filepath.Join(dir, "cache"),
		Plugins: filepath.Join(dir, "plugins"), Version: "3.1.2"}
	t.Setenv("INIR_REPO_ROOT", repo)
	see := func() map[string]Item {
		e.Sources = e.sources()
		raw, _ := e.Catalogue(0)
		out := map[string]Item{}
		for _, item := range e.Annotate(raw) {
			out[str(item, "id")] = item
		}
		return out
	}

	got := see()
	if str(got["ii"], "version") != "2.36.27" || str(got["clock"], "version") != "1.0.5" || got["new-one"] == nil {
		t.Errorf("prerelease: ii %v, clock %v, new-one %v", got["ii"]["version"], got["clock"]["version"], got["new-one"])
	}
	if got["new-one"]["blocked"] != "bad" {
		t.Errorf("what hub main pulls stays pulled on prerelease: %v", got["new-one"]["blocked"])
	}

	// The checkout can be ahead of the installed copy after a snapshot rollback.
	// Browsing must use the runtime stamp; only setup's candidate view uses HEAD.
	stamp := filepath.Join(e.ConfigHome, "inir", "version.json")
	writeFixture(t, stamp, `{"install_mode":"repo-copy","repo_path":"`+repo+`","commit":"`+old+`"}`)
	if got = see(); str(got["ii"], "version") != "2.36.2" {
		t.Fatal("new prerelease family offered to rolled-back base", got["ii"])
	}
	e.CandidateBase = true
	if got = see(); str(got["ii"], "version") != "2.36.27" {
		t.Fatal("setup lost candidate family", got["ii"])
	}
	e.CandidateBase = false
	if err := os.Remove(stamp); err != nil {
		t.Fatal(err)
	}

	git("checkout", "-q", "-B", "prerelease", old)
	if got = see(); str(got["ii"], "version") != "2.36.2" || got["new-one"] == nil {
		t.Errorf("a base older than the catalogue's: ii %v, new-one %v", got["ii"]["version"], got["new-one"])
	}

	os.MkdirAll(filepath.Join(e.Plugins, "ii"), 0o755)
	e.saveRecords(map[string]Record{"ii": {Kind: "family", Version: "2.36.27", Source: Prerelease}})
	if got = see(); got["ii"]["update"] != false {
		t.Error("a base behind the catalogue is never offered an older family")
	}
	git("checkout", "-q", "main")
	if got = see(); str(got["ii"], "version") != "2.36.2" || got["new-one"] != nil || got["ii"]["update"] != true {
		t.Errorf("main: ii %v (update %v), new-one %v", got["ii"]["version"], got["ii"]["update"], got["new-one"])
	}

	t.Setenv("INIR_REPO_ROOT", "")
	git("checkout", "-q", "prerelease")
	if e.branch() != "" {
		t.Error("a package has no checkout, so it reads hub main")
	}
	os.MkdirAll(filepath.Join(e.ConfigHome, "inir"), 0o755)
	os.WriteFile(filepath.Join(e.ConfigHome, "inir", "version.json"), []byte(`{"repo_path": "`+repo+`"}`), 0o644)
	if e.branch() != "prerelease" {
		t.Error("the checkout setup recorded is read")
	}
}
