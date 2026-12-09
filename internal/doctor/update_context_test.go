package doctor

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func contextCheckout(t *testing.T, repo, version string) {
	t.Helper()
	write(t, filepath.Join(repo, "shell.qml"), "", 0644)
	write(t, filepath.Join(repo, "setup"), "#!/bin/sh\n", 0755)
	write(t, filepath.Join(repo, "VERSION"), version+"\n", 0644)
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "fixture"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git: %v %s", err, out)
		}
	}
}

func versionBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestUpdateContextLinkedMetadata(t *testing.T) {
	e, _ := fixture(t)
	contextCheckout(t, e.RuntimeDir, "3.2.0")
	write(t, filepath.Join(e.RuntimeDir, "version.json"), `{"version":"2.33.0","commit":"obsolete"}`, 0644)
	file := filepath.Join(e.ConfDir, "version.json")
	old := `{"repoPath":"missing","custom":9007199254740993,"installedAt":"keep"}`
	write(t, file, old, 0600)
	result, err := e.ResolveUpdateContext(e.RuntimeDir)
	if err != nil || !result.RepoFound || result.RepoPath != e.RuntimeDir || result.InstallMode != "repo-link" || result.UpdateStrategy != "repo-setup" || result.LocalVersion != "3.2.0" {
		t.Fatalf("context: %+v %v", result, err)
	}
	data := versionBytes(t, file)
	record := versionRecord(data)
	head, err := exec.Command("git", "-C", e.RuntimeDir, "rev-parse", "--short", "HEAD").Output()
	if err != nil || record["commit"] != strings.TrimSpace(string(head)) || record["version"] != "3.2.0" || record["installedAt"] != "keep" || !bytes.Contains(data, []byte("9007199254740993")) {
		t.Fatalf("identity: %s", data)
	}
	before, _ := os.Stat(file)
	_, err = e.ResolveUpdateContext(e.RuntimeDir)
	after, _ := os.Stat(file)
	if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) || after.Mode().Perm() != 0600 {
		t.Fatalf("repeat rewrote metadata: %v", err)
	}
	backups, _ := filepath.Glob(file + ".bak-*")
	if len(backups) != 1 || string(versionBytes(t, backups[0])) != old {
		t.Fatalf("recovery copy: %v", backups)
	}
}

func TestUpdateContextCopiedIdentity(t *testing.T) {
	e, _ := fixture(t)
	repo := filepath.Join(e.Home, "Projects/inir")
	contextCheckout(t, repo, "9.0.0")
	file := filepath.Join(e.ConfDir, "version.json")
	write(t, file, `{"version":"3.1.1","commit":"installed-generation","repoPath":"/missing","personal":true}`, 0600)
	write(t, filepath.Join(e.RuntimeDir, "VERSION"), "3.1.1\n", 0644)
	result, err := e.ResolveUpdateContext(e.RuntimeDir)
	if err != nil || !result.RepoFound || result.RepoPath != repo || result.LocalVersion != "3.1.1" || result.InstallMode != "repo-copy" {
		t.Fatalf("copy: %+v %v", result, err)
	}
	data := versionRecord(versionBytes(t, file))
	if data["version"] != "3.1.1" || data["commit"] != "installed-generation" || data["personal"] != true || data["repoPath"] != repo {
		t.Fatalf("copy identity changed: %+v", data)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	result, err = e.ResolveUpdateContext(e.RuntimeDir)
	if err != nil || !result.RepoFound || exists(file) {
		t.Fatalf("invented installed metadata: %+v %v", result, err)
	}
	write(t, filepath.Join(e.RuntimeDir, "version.json"), `{"version":"3.1.1","commit":"runtime-generation"}`, 0644)
	result, err = e.ResolveUpdateContext(e.RuntimeDir)
	if err != nil || result.LocalVersion != "3.1.1" || versionRecord(versionBytes(t, file))["commit"] != "runtime-generation" {
		t.Fatalf("runtime identity not recovered: %+v %v", result, err)
	}
}

func TestUpdateContextPackageAndForeignPayload(t *testing.T) {
	e, _ := fixture(t)
	file := filepath.Join(e.ConfDir, "version.json")
	old := `{"version":"3.0.0","commit":"copied","repoPath":"/missing"}`
	write(t, file, old, 0600)
	write(t, filepath.Join(e.RuntimeDir, "version.json"), `{"version":"3.1.1","installMode":"package-managed","updateStrategy":"package-manager"}`, 0644)
	result, err := e.ResolveUpdateContext(e.RuntimeDir)
	if err != nil || result.RepoFound || result.InstallMode != "package-managed" || result.LocalVersion != "3.1.1" || string(versionBytes(t, file)) != old {
		t.Fatalf("package authority: %+v %v", result, err)
	}
	foreign := filepath.Join(e.Home, "other payload 'quoted'")
	contextCheckout(t, foreign, "4.0.0")
	result, err = e.ResolveUpdateContext(foreign)
	if err != nil || result.RepoPath != foreign || result.LocalVersion != "4.0.0" || string(versionBytes(t, file)) != old {
		t.Fatalf("foreign payload: %+v %v", result, err)
	}
}

func TestUpdateContextAmbiguousDiscoveryAndPersonalLink(t *testing.T) {
	e, _ := fixture(t)
	for _, name := range []string{"a/inir", "b/inir"} {
		contextCheckout(t, filepath.Join(e.Home, name), "3.2.0")
	}
	result, err := e.ResolveUpdateContext(e.RuntimeDir)
	if err != nil || result.RepoFound {
		t.Fatalf("ambiguous discovery selected a checkout: %+v %v", result, err)
	}
	contextCheckout(t, e.RuntimeDir, "3.2.0")
	file := filepath.Join(e.ConfDir, "version.json")
	personal := filepath.Join(e.Home, "personal-version")
	write(t, personal, `{"custom":"personal"}`, 0600)
	if err := os.Symlink(personal, file); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ResolveUpdateContext(e.RuntimeDir); err == nil || !isSymlink(file) || string(versionBytes(t, personal)) != `{"custom":"personal"}` {
		t.Fatalf("personal version link not preserved: %v", err)
	}
}

func TestVersionPublicationRefusesConcurrentChange(t *testing.T) {
	file := filepath.Join(t.TempDir(), "version.json")
	write(t, file, "old", 0600)
	err := publishVersionRecord(file, []byte("old"), false, []byte("new"), func() error {
		return os.WriteFile(file, []byte("foreign"), 0600)
	})
	if err == nil || string(versionBytes(t, file)) != "foreign" {
		t.Fatalf("concurrent record overwritten: %v", err)
	}
}
