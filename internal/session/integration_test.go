package session

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func integrationFixture(t *testing.T) (Env, string) {
	t.Helper()
	root := t.TempDir()
	e := NewEnv(os.Environ())
	e["HOME"] = filepath.Join(root, "home")
	e["SHELL"] = "/bin/bash"
	for key, name := range map[string]string{
		"XDG_CONFIG_HOME": "config", "XDG_DATA_HOME": "data", "XDG_STATE_HOME": "state",
		"XDG_CACHE_HOME": "cache", "XDG_BIN_HOME": "bin", "XDG_RUNTIME_DIR": "run",
	} {
		e[key] = filepath.Join(e["HOME"], name)
	}
	if err := os.MkdirAll(e["HOME"], 0755); err != nil {
		t.Fatal(err)
	}
	payload := filepath.Join(root, "payload")
	integrationPut(t, filepath.Join(payload, "scripts/inir"), "#!/bin/sh\nexit 0\n", 0755)
	return e, payload
}

func integrationPut(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func integrationRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestNativeLauncherTopologyAndPersonalTargets(t *testing.T) {
	e, payload := integrationFixture(t)
	target := filepath.Join(e["XDG_BIN_HOME"], "inir")
	personal := filepath.Join(e["HOME"], "personal")
	integrationPut(t, personal, "personal launcher", 0700)
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(personal, target); err != nil {
		t.Fatal(err)
	}
	if changed, err := SyncLauncher(e, payload, "repo-copy"); err != nil || !changed {
		t.Fatalf("copy: %v %v", changed, err)
	}
	if info, _ := os.Lstat(target); !info.Mode().IsRegular() || info.Mode().Perm() != 0755 {
		t.Fatalf("copy topology: %v", info)
	}
	if integrationRead(t, personal) != "personal launcher" {
		t.Fatal("changed personal target")
	}
	if changed, err := SyncLauncher(e, payload, "repo-link"); err != nil || !changed {
		t.Fatalf("link: %v %v", changed, err)
	}
	if link, err := os.Readlink(target); err != nil || link != filepath.Join(payload, "scripts/inir") {
		t.Fatalf("link target: %q %v", link, err)
	}
	if changed, err := SyncLauncher(e, payload, "repo-link"); err != nil || changed {
		t.Fatalf("repeat: %v %v", changed, err)
	}
	if changed, err := SyncLauncher(e, payload, "package-managed"); err != nil || changed {
		t.Fatalf("package ownership: %v %v", changed, err)
	}
}

func TestIntegrationSourceAndDestinationChanges(t *testing.T) {
	e, payload := integrationFixture(t)
	path := filepath.Join(e["HOME"], "existing")
	integrationPut(t, path, "before", 0600)
	entry, err := integrationSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	integrationPut(t, path, "personal edit", 0600)
	if _, err := entry.publish([]byte("replacement"), "", 0644); err == nil || integrationRead(t, path) != "personal edit" {
		t.Fatal("replaced a concurrent edit")
	}
	absent := filepath.Join(e["HOME"], "new")
	entry, err = integrationSnapshot(absent)
	if err != nil {
		t.Fatal(err)
	}
	integrationPut(t, absent, "appeared", 0600)
	if _, err := entry.publish([]byte("replacement"), "", 0644); err == nil || integrationRead(t, absent) != "appeared" {
		t.Fatal("overwrote a concurrent creation")
	}
	source := filepath.Join(payload, "scripts/inir")
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, source); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncLauncher(e, payload, "repo-copy"); err == nil {
		t.Fatal("accepted external launcher link")
	}
	if _, err := os.Lstat(filepath.Join(e["XDG_BIN_HOME"], "inir")); !os.IsNotExist(err) {
		t.Fatal("wrote launcher before source validation")
	}
	fifo := filepath.Join(e["HOME"], "fifo")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := integrationSnapshot(fifo); err == nil {
		t.Fatal("accepted a fifo")
	}
}

func TestDesktopIntegrationAndQuoting(t *testing.T) {
	e, payload := integrationFixture(t)
	e["XDG_BIN_HOME"] = filepath.Join(e["HOME"], "bin $name \"quoted\" 50%")
	for _, name := range []string{"inir", "inir-settings"} {
		integrationPut(t, filepath.Join(payload, "assets/applications", name+".desktop"), "[Desktop Entry]\nType=Application\nName=iNiR\nExec=inir old\n", 0644)
	}
	integrationPut(t, filepath.Join(payload, "assets/icons/desktop-symbolic.svg"), "<svg>old generation</svg>", 0644)
	if count, err := SyncDesktopIntegration(e, payload); err != nil || count != 3 {
		t.Fatalf("sync: %d %v", count, err)
	}
	body := integrationRead(t, filepath.Join(e["XDG_DATA_HOME"], "applications/inir.desktop"))
	if !strings.Contains(body, "Exec=/usr/bin/env -- \"") || !strings.Contains(body, "\\\\$name") || !strings.Contains(body, "50%%") ||
		!strings.Contains(body, "\\\\\"quoted\\\\\"") || !strings.Contains(body, "\" service restart\n") {
		t.Fatalf("incorrect Exec quoting: %q", body)
	}
	if count, err := SyncDesktopIntegration(e, payload); err != nil || count != 0 {
		t.Fatalf("repeat: %d %v", count, err)
	}
	if _, err := DesktopEntry(nil, "/tmp/bin=bad/inir", "settings"); err == nil {
		t.Fatal("accepted an unrepresentable executable")
	}
}

func TestAccelHooksRestoreLatestOwnedBackup(t *testing.T) {
	e, _ := integrationFixture(t)
	bin := filepath.Join(e["XDG_DATA_HOME"], "inir/accel/current/inir-accel")
	integrationPut(t, bin, "#!/bin/sh\nexit 0\n", 0755)
	dir := filepath.Join(e["XDG_STATE_HOME"], "quickshell/user/generated/bin")
	for _, name := range AccelHooks {
		integrationPut(t, filepath.Join(dir, name), "current compiled "+name, 0700)
		integrationPut(t, filepath.Join(dir, name+".go.bak"), "older compiled "+name, 0700)
	}
	if count, err := SyncAccelHooks(e); err != nil || count != len(AccelHooks) {
		t.Fatalf("install: %d %v", count, err)
	}
	if count, err := SyncAccelHooks(e); err != nil || count != 0 {
		t.Fatalf("repeat: %d %v", count, err)
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	if count, err := SyncAccelHooks(e); err != nil || count != len(AccelHooks) {
		t.Fatalf("restore: %d %v", count, err)
	}
	for _, name := range AccelHooks {
		if integrationRead(t, filepath.Join(dir, name)) != "current compiled "+name {
			t.Fatal("restored obsolete helper")
		}
		if info, _ := os.Stat(filepath.Join(dir, name)); info.Mode().Perm() != 0700 {
			t.Fatal("changed helper mode")
		}
	}
	personal := filepath.Join(e["HOME"], "personal")
	integrationPut(t, personal, "personal", 0600)
	if err := os.Remove(filepath.Join(dir, AccelHooks[0])); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(personal, filepath.Join(dir, AccelHooks[0])); err != nil {
		t.Fatal(err)
	}
	integrationPut(t, bin, "#!/bin/sh\nexit 0\n", 0755)
	if _, err := SyncAccelHooks(e); err == nil || integrationRead(t, personal) != "personal" {
		t.Fatal("replaced a personal helper link")
	}
}

func TestBundledFontsRepairRelocationLossAndChangedBytes(t *testing.T) {
	e, payload := integrationFixture(t)
	bin := filepath.Join(e["HOME"], "tools")
	log := filepath.Join(e["HOME"], "cache.log")
	integrationPut(t, filepath.Join(bin, "fc-cache"), "#!/bin/sh\nprintf 'cache\\n' >> \"$INIR_FONT_TEST_LOG\"\n", 0755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	e["PATH"], e["INIR_FONT_TEST_LOG"] = os.Getenv("PATH"), log
	integrationPut(t, filepath.Join(payload, "assets/fonts/Face.ttf"), "first", 0644)
	integrationPut(t, filepath.Join(payload, "modules/example/assets/fonts/nested/Face.otf"), "plugin", 0644)
	integrationPut(t, filepath.Join(payload, "modules/notes.md"), "personal module notes", 0644)
	if err := os.Symlink("notes.md", filepath.Join(payload, "modules/readme")); err != nil {
		t.Fatal(err)
	}
	fonts := filepath.Join(e["XDG_DATA_HOME"], "fonts")
	integrationPut(t, filepath.Join(fonts, "inir-personal/keep.ttf"), "personal", 0600)
	external := filepath.Join(e["HOME"], "external-fonts")
	integrationPut(t, filepath.Join(external, "keep.ttf"), "personal external", 0600)
	if err := os.Symlink(external, filepath.Join(fonts, "inir-custom")); err != nil {
		t.Fatal(err)
	}
	sync := func() int {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		count, err := SyncBundledFonts(ctx, e, payload)
		if err != nil {
			t.Fatal(err)
		}
		return count
	}
	if sync() != 2 {
		t.Fatal("missing initial font directories")
	}
	before := integrationRead(t, log)
	if sync() != 0 || integrationRead(t, log) != before {
		t.Fatal("repeated font cache work")
	}
	face := filepath.Join(fonts, "inir/Face.ttf")
	if err := os.Remove(face); err != nil {
		t.Fatal(err)
	}
	if sync() != 1 || integrationRead(t, face) != "first" {
		t.Fatal("missing font link was not repaired")
	}
	next := filepath.Join(filepath.Dir(payload), "relocated")
	if err := os.Rename(payload, next); err != nil {
		t.Fatal(err)
	}
	payload = next
	if sync() != 2 || integrationRead(t, face) != "first" {
		t.Fatal("old source survived relocation")
	}
	source := filepath.Join(payload, "assets/fonts/Face.ttf")
	info, _ := os.Stat(source)
	before = integrationRead(t, log)
	integrationPut(t, source, "other", 0644)
	if err := os.Chtimes(source, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	sync()
	if integrationRead(t, log) == before {
		t.Fatal("same-name changed font did not refresh fontconfig")
	}
	if err := os.RemoveAll(filepath.Join(payload, "modules/example")); err != nil {
		t.Fatal(err)
	}
	sync()
	if _, err := os.Lstat(filepath.Join(fonts, "inir-example")); !os.IsNotExist(err) {
		t.Fatal("orphan managed fonts remain")
	}
	if integrationRead(t, filepath.Join(fonts, "inir-personal/keep.ttf")) != "personal" ||
		integrationRead(t, filepath.Join(fonts, "inir-custom/keep.ttf")) != "personal external" {
		t.Fatal("personal font directories changed")
	}
}

func TestNativeProfilesPreservePersonalContentAndLinks(t *testing.T) {
	e, _ := integrationFixture(t)
	profile := filepath.Join(e["HOME"], ".bashrc")
	real := filepath.Join(e["HOME"], "dotfiles/bashrc")
	integrationPut(t, real, "export PERSONAL=1\n", 0600)
	if err := os.Symlink(real, profile); err != nil {
		t.Fatal(err)
	}
	integrationPut(t, filepath.Join(e["HOME"], ".bash_profile"), "# iNiR launcher PATH\nold\n# end iNiR launcher PATH\n", 0644)
	if _, err := SyncShellPath(e, e["XDG_BIN_HOME"]); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(e["HOME"], ".bash_profile")); !os.IsNotExist(err) {
		t.Fatal("obsolete login profile still masks .profile")
	}
	before := integrationRead(t, real)
	if !strings.HasPrefix(before, "export PERSONAL=1\n") || !strings.Contains(before, "# iNiR launcher PATH") {
		t.Fatal("lost personal profile content")
	}
	if link, err := os.Readlink(profile); err != nil || link != real {
		t.Fatal("lost dotfile manager link")
	}
	if _, err := SyncShellPath(e, e["XDG_BIN_HOME"]); err != nil || integrationRead(t, real) != before {
		t.Fatalf("profile repeat: %v", err)
	}
	if changed, err := SyncRCBlock("remove", "", profile, nil); err != nil || !changed || integrationRead(t, real) != "export PERSONAL=1\n" {
		t.Fatalf("remove: %v %v", changed, err)
	}
	integrationPut(t, real, "# iNiR launcher PATH\npersonal without end\n", 0600)
	before = integrationRead(t, real)
	if _, err := SyncRCBlock("set", "path", profile, []byte("new")); err == nil || integrationRead(t, real) != before {
		t.Fatal("replaced malformed profile block")
	}
}

func TestLegacyStartupRemovesOnlyOwnedCommands(t *testing.T) {
	e, _ := integrationFixture(t)
	path := filepath.Join(e["XDG_CONFIG_HOME"], "niri/config.d/50-startup.kdl")
	keep := "spawn-at-startup \"personal\"\n// spawn-at-startup \"inir\" \"start\"\nspawn-at-startup \"inir\" \"run\" \"custom\"\n"
	integrationPut(t, path, "spawn-at-startup \"inir\" \"start\"\n"+keep+"spawn-at-startup \"qs\" \"-c\" \"ii\"\n", 0600)
	if count, err := RemoveLegacyNiriStartup(e); err != nil || count != 1 || integrationRead(t, path) != keep {
		t.Fatalf("startup repair: %d %v", count, err)
	}
	if count, err := RemoveLegacyNiriStartup(e); err != nil || count != 0 {
		t.Fatalf("startup repeat: %d %v", count, err)
	}
}

func TestIntegrationCommandRCInputAndProbe(t *testing.T) {
	e, _ := integrationFixture(t)
	var out, stderr bytes.Buffer
	ctx := context.Background()
	if code := IntegrationCommand(ctx, e, []string{"--probe"}, nil, &out, &stderr); code != 0 || out.String() != "integration-v1\n" {
		t.Fatalf("probe: %d %s", code, stderr.String())
	}
	path := filepath.Join(e["HOME"], ".profile")
	if code := IntegrationCommand(ctx, e, []string{"rc-block", "set", "path", path}, strings.NewReader("body\n"), io.Discard, &stderr); code != 0 {
		t.Fatalf("profile command: %d %s", code, stderr.String())
	}
	if integrationRead(t, path) != "# iNiR launcher PATH\nbody\n# end iNiR launcher PATH\n" {
		t.Fatal("profile input was not preserved")
	}
	if code := IntegrationCommand(ctx, e, []string{"unknown"}, nil, io.Discard, io.Discard); code != 2 {
		t.Fatalf("unknown operation: %d", code)
	}
}
