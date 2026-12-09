package doctor

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallVersionRecord(t *testing.T) {
	e, _ := fixture(t)
	contextCheckout(t, e.RepoRoot, "3.2.0")
	head, err := exec.Command("git", "-C", e.RepoRoot, "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	commit := strings.TrimSpace(string(head))
	file := filepath.Join(e.ConfDir, "version.json")
	write(t, file, `{"custom":9007199254740993,"dependencies":"user"}`, 0600)
	if err := e.WriteInstallVersion(file, "3.2.0", commit, "setup", true); err != nil {
		t.Fatal(err)
	}
	data := versionBytes(t, file)
	r := versionRecord(data)
	if r["installMode"] != "repo-copy" || r["install_mode"] != "repo-copy" || r["repoPath"] != e.RepoRoot || r["dependencies"] != "user" || !bytes.Contains(data, []byte("9007199254740993")) {
		t.Fatalf("record: %s", data)
	}
	legacy := filepath.Join(e.ConfDir, "version")
	if string(versionBytes(t, legacy)) != "3.2.0\n" {
		t.Fatal("legacy mismatch")
	}
	before, _ := os.Stat(file)
	if err := e.WriteInstallVersion(file, "3.2.0", commit, "setup", true); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(file)
	if !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("unchanged record rewritten")
	}
	if backups, err := filepath.Glob(file + ".bak-*"); err != nil || len(backups) != 0 {
		t.Fatalf("unnecessary installation backups: %v %v", backups, err)
	}
	if err := e.WriteInstallVersion(file, "4.0.0", commit, "update", true); err == nil {
		t.Fatal("stale checkout identity accepted")
	}
	if !bytes.Equal(data, versionBytes(t, file)) || string(versionBytes(t, legacy)) != "3.2.0\n" {
		t.Fatal("refused write mutated metadata")
	}
	if err := e.WriteInstallVersion(filepath.Join(e.RuntimeDir, "version.json"), "3.2.0", commit, "setup-install", false); err != nil {
		t.Fatal(err)
	}
	// The linked checkout is not an installed metadata destination.
	e.RepoRoot = e.RuntimeDir
	contextCheckout(t, e.RepoRoot, "3.2.0")
	if err := e.WriteInstallVersion(filepath.Join(e.RuntimeDir, "version.json"), "3.2.0", commit, "setup-install", false); err == nil {
		t.Fatal("source checkout write accepted")
	}
}

func TestInstallVersionPreservesCorruptRecord(t *testing.T) {
	e, _ := fixture(t)
	write(t, filepath.Join(e.RepoRoot, "version.json"), `{"installMode":"package-managed"}`, 0644)
	file := filepath.Join(e.ConfDir, "version.json")
	write(t, file, "{truncated", 0600)
	if err := e.WriteInstallVersion(file, "3.2.0", "package-commit", "setup", true); err != nil {
		t.Fatal(err)
	}
	backups, err := filepath.Glob(file + ".bak-*")
	if err != nil || len(backups) != 1 || string(versionBytes(t, backups[0])) != "{truncated" {
		t.Fatalf("corrupt original was not retained: %v %v", backups, err)
	}
}

func TestInstallVersionPackageAndPersonalLink(t *testing.T) {
	e, _ := fixture(t)
	write(t, filepath.Join(e.RepoRoot, "version.json"), `{"installMode":"package-managed","packageManager":"xbps","package_name":"inir","packageUpdateHint":"sudo xbps-install -Su"}`, 0644)
	file := filepath.Join(e.ConfDir, "version.json")
	if err := e.WriteInstallVersion(file, "3.1.1", "package-commit", "setup", true); err != nil {
		t.Fatal(err)
	}
	data := versionBytes(t, file)
	r := versionRecord(data)
	if r["installMode"] != "package-managed" || r["updateStrategy"] != "package-manager" || r["packageManager"] != "xbps" || r["packageName"] != "inir" || r["repoPath"] != "" {
		t.Fatalf("package record: %s", data)
	}
	legacy := filepath.Join(e.ConfDir, "version")
	if err := os.Remove(legacy); err != nil {
		t.Fatal(err)
	}
	personal := filepath.Join(e.Home, "personal")
	write(t, personal, "personal", 0600)
	if err := os.Symlink(personal, legacy); err != nil {
		t.Fatal(err)
	}
	if err := e.WriteInstallVersion(file, "3.2.0", "new-package", "update", true); err == nil {
		t.Fatal("legacy personal link overwritten")
	}
	if !bytes.Equal(data, versionBytes(t, file)) || string(versionBytes(t, personal)) != "personal" {
		t.Fatal("refused write mutated metadata")
	}
}
