package doctor

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fixture is a fake install under a temp HOME: a runtime copy with the
// critical files, a config dir with the installed marker.
func fixture(t *testing.T) (*Env, *checker) {
	t.Helper()
	home := t.TempDir()
	e := &Env{Getenv: func(string) string { return "" }, Home: home, OS: "arch"}
	e.ConfigHome = filepath.Join(home, ".config")
	e.StateHome = filepath.Join(home, ".local", "state")
	e.CacheHome = filepath.Join(home, ".cache")
	e.DataHome = filepath.Join(home, ".local", "share")
	e.BinHome = filepath.Join(home, ".local", "bin")
	e.ConfDir = filepath.Join(e.ConfigHome, "inir")
	e.RuntimeDir = filepath.Join(e.ConfigHome, "quickshell", "inir")
	e.RepoRoot = filepath.Join(home, "inir")
	for _, f := range []string{"shell.qml", "GlobalStates.qml", "modules/common/Config.qml", "services/NiriService.qml", "modules/ii/plugin.json"} {
		write(t, filepath.Join(e.RuntimeDir, f), "", 0o644)
	}
	write(t, filepath.Join(e.ConfDir, "installed_true"), "", 0o644)
	no := false
	return e, &checker{e: e, jq: true, usableUserSystemd: &no}
}

func write(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func checkStep(c *checker, n int) *step {
	s := &step{}
	Steps[n-1].check(c, s)
	return s
}

func mendStep(c *checker, n int) StepResult {
	return c.repair(Steps[n-1], c.look(Steps[n-1]), Options{})
}

func want(t *testing.T, name string, s *step, status Status) {
	t.Helper()
	if got := s.status(); got != status {
		t.Errorf("%s: %s, want %s (%v)", name, got, status, s.lines)
	}
}

func TestStepsAreNumberedInOrder(t *testing.T) {
	for i, s := range Steps {
		if s.N != i+1 {
			t.Fatalf("step %d at %d", s.N, i+1)
		}
	}
}

func TestRuntimeMissingFailsOnce(t *testing.T) {
	_, c := fixture(t)
	c.e.RuntimeDir = ""
	a, b := checkStep(c, 4), checkStep(c, 5)
	want(t, "first", a, StatusFail)
	want(t, "second", b, StatusPass) // only "skipped" info, like bash
}

func TestScriptPermissions(t *testing.T) {
	e, c := fixture(t)
	write(t, filepath.Join(e.RuntimeDir, "scripts", "ok.sh"), "", 0o755)
	write(t, filepath.Join(e.RuntimeDir, "scripts", "lib", "test-skip.py"), "", 0o644)
	want(t, "all executable", checkStep(c, 5), StatusPass)
	write(t, filepath.Join(e.RuntimeDir, "scripts", "lib", "bad.py"), "", 0o644)
	want(t, "one not", checkStep(c, 5), StatusFixable)
}

func TestUserConfig(t *testing.T) {
	e, c := fixture(t)
	cfg := filepath.Join(e.ConfDir, "config.json")
	want(t, "absent", checkStep(c, 7), StatusPass)
	write(t, cfg, `{"a": 1}`, 0o644)
	want(t, "valid", checkStep(c, 7), StatusPass)

	write(t, cfg, "{\n  // mine\n  \"url\": \"http://x/*y*/\",\n  \"list\": [1, 2,],\n}\n}", 0o644)
	if r := mendStep(c, 7); r.Status != StatusFixed {
		t.Errorf("hand edited: %v", r)
	}
	var m map[string]any
	if !readJSON(cfg, &m) || m["url"] != "http://x/*y*/" || len(m["list"].([]any)) != 2 {
		t.Errorf("kept %v", m)
	}

	write(t, filepath.Join(e.ConfDir, "backups", "2026-01-01", "config.json"), `{"kept": true}`, 0o644)
	write(t, cfg, `{"a": `, 0o644)
	m = nil
	r := mendStep(c, 7)
	if r.Status != StatusFixed || !readJSON(cfg, &m) || m["kept"] != true {
		t.Errorf("from the backup: %v %v", r, m)
	}
	if left, _ := filepath.Glob(cfg + ".bak-*"); len(left) == 0 {
		t.Error("the broken file is not kept")
	}
}

func TestStateDirectoriesAndManifest(t *testing.T) {
	e, c := fixture(t)
	want(t, "dirs missing", checkStep(c, 8), StatusFixable)
	os.MkdirAll(filepath.Join(e.StateHome, "quickshell", "user"), 0o755)
	os.MkdirAll(filepath.Join(e.CacheHome, "quickshell"), 0o755)
	want(t, "dirs there", checkStep(c, 8), StatusPass)
	want(t, "manifest missing", checkStep(c, 10), StatusFixable)
	write(t, filepath.Join(e.RuntimeDir, ".inir-manifest"), "shell.qml:\n", 0o644)
	want(t, "manifest there", checkStep(c, 10), StatusPass)
}

func TestVersionTracking(t *testing.T) {
	e, c := fixture(t)
	file := filepath.Join(e.ConfDir, "version.json")
	runtime := filepath.Join(e.RuntimeDir, "version.json")
	want(t, "no installed identity", checkStep(c, 9), StatusFail)
	record := `{"version":"2.34.0","commit":"abc","installMode":"repo-copy","repoPath":"/other","custom":true}`
	write(t, runtime, record, 0o644)
	legacy := filepath.Join(e.ConfigHome, "illogical-impulse", "version.json")
	write(t, legacy, `{"version":"2.0.0","commit":"old"}`, 0o644)
	want(t, "missing", checkStep(c, 9), StatusFixable)
	if r := mendStep(c, 9); r.Status != StatusFixed || !sameContent(file, runtime) {
		t.Fatalf("runtime metadata not restored: %+v", r)
	}
	write(t, file, `{"version": "2.34.0"}`, 0o644)
	s := checkStep(c, 9)
	want(t, "incomplete", s, StatusFixable)
	if s.lines[0].Fix != "Repaired version tracking from runtime metadata" {
		t.Errorf("fix text %q", s.lines[0].Fix)
	}
	if r := mendStep(c, 9); r.Status != StatusFixed || !sameContent(file, runtime) {
		t.Fatalf("incomplete metadata not repaired: %+v", r)
	}
	if backups, _ := filepath.Glob(file + ".bak-*"); len(backups) != 1 {
		t.Fatal("incomplete record was not kept")
	}
	want(t, "complete", checkStep(c, 9), StatusPass)
	// The old path is a valid source for a missing record; migration
	// preserves its complete content, including fields not known to Doctor.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(runtime); err != nil {
		t.Fatal(err)
	}
	write(t, legacy, record, 0o644)
	if r := mendStep(c, 9); r.Status != StatusFixed || !sameContent(file, legacy) {
		t.Fatalf("legacy record not migrated: %+v", r)
	}
}

func TestVersionTrackingRefusesChangedEvidence(t *testing.T) {
	e, c := fixture(t)
	file := filepath.Join(e.ConfDir, "version.json")
	runtime := filepath.Join(e.RuntimeDir, "version.json")
	write(t, runtime, `{"version":"2.34.0","commit":"abc"}`, 0o644)
	s := checkStep(c, 9)
	write(t, runtime, `{"version":"2.35.0","commit":"def"}`, 0o644)
	if err := s.lines[0].mend(); err == nil || exists(file) {
		t.Fatal("changed source was accepted")
	}
	s = checkStep(c, 9)
	write(t, file, `{"version":"2.36.0","commit":"ghi"}`, 0o644)
	if err := s.lines[0].mend(); err == nil {
		t.Fatal("overwrote a concurrent installation record")
	}
	var record map[string]any
	if !readJSON(file, &record) || record["commit"] != "ghi" {
		t.Fatal("concurrent installation record was lost")
	}
}

func TestVersionTrackingLinkedCheckout(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	e, c := fixture(t)
	repo := e.RuntimeDir
	write(t, filepath.Join(repo, "setup"), "#!/bin/sh\n", 0o755)
	write(t, filepath.Join(repo, "VERSION"), "2.34.0\n", 0o644)
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "fixture"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git: %v %s", err, out)
		}
	}
	// A different checkout must never be used to invent the installed commit.
	e.RepoRoot = repo
	e.RuntimeDir = filepath.Join(e.Home, "copied-runtime")
	write(t, filepath.Join(e.RuntimeDir, "shell.qml"), "", 0o644)
	want(t, "unidentified copy", checkStep(c, 9), StatusFail)
	e.RuntimeDir = repo
	// The ignored runtime record and a complete user record can both be stale.
	write(t, filepath.Join(repo, "version.json"), `{"version":"1.0.0","commit":"obsolete"}`, 0644)
	file := filepath.Join(e.ConfDir, "version.json")
	write(t, file, `{"version":"1.0.0","commit":"obsolete","installedAt":"keep-date","custom":false}`, 0644)
	want(t, "stale linked identity", checkStep(c, 9), StatusFixable)
	if r := mendStep(c, 9); r.Status != StatusFixed {
		t.Fatalf("linked checkout not repaired: %+v", r)
	}
	v := e.Version()
	head, err := exec.Command("git", "-C", repo, "rev-parse", "--short", "HEAD").Output()
	if err != nil || v.Field("commit") != strings.TrimSpace(string(head)) || v.Field("version") != "2.34.0" || v.InstallMode() != "repo-link" || v.UpdateStrategy() != "repo-setup" {
		t.Fatalf("wrong linked identity: %+v", v)
	}
	var restored map[string]any
	if !readJSON(file, &restored) || restored["installedAt"] != "keep-date" || restored["custom"] != false {
		t.Fatal("user metadata was lost")
	}
	want(t, "linked repair repeats", checkStep(c, 9), StatusPass)
	write(t, file, `{"version":"1.0.0","commit":"obsolete"}`, 0644)
	pending := checkStep(c, 9)
	write(t, filepath.Join(repo, "VERSION"), "3.0.0\n", 0644)
	if err := pending.lines[0].mend(); err == nil {
		t.Fatal("accepted a changed linked version")
	}
}

func TestWallpapers(t *testing.T) {
	e, c := fixture(t)
	t.Setenv("PATH", t.TempDir()) // no xdg-user-dir: Pictures under the fake HOME
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	c.procs = func() []process { return nil }
	want(t, "no dir", checkStep(c, 22), StatusPass)
	dir := filepath.Join(e.Home, "Pictures", "Wallpapers")
	good := filepath.Join(dir, "a.png")
	write(t, good, "png", 0o644)
	want(t, "healthy", checkStep(c, 22), StatusPass)

	write(t, filepath.Join(dir, "b.JPG"), "", 0o644)
	write(t, filepath.Join(e.ConfDir, "config.json"), `{"background": {"wallpaperPath": "file:///gone.jpg", "parallax": {"zoom": 1.07},
		"wallpapersByMonitor": [{"monitor": "DP-1", "path": "/gone.mp4"}, {"monitor": "DP-2", "path": "`+good+`"}]}}`, 0o644)
	want(t, "empty and lost", checkStep(c, 22), StatusFixable)
	if r := mendStep(c, 22); r.Status != StatusFixed {
		t.Errorf("mended: %v", r)
	}
	cfg := c.config()
	if got := digString(cfg, "background.wallpaperPath"); got != good {
		t.Errorf("wallpaper is %q", got)
	}
	if left := dig(cfg, "background.wallpapersByMonitor").([]any); len(left) != 1 || digString(left[0], "monitor") != "DP-2" {
		t.Errorf("screens %v", left)
	}
	if dig(cfg, "background.parallax.zoom") != 1.07 {
		t.Errorf("another setting changed: %v", cfg)
	}
	if exists(filepath.Join(dir, "b.JPG")) {
		t.Error("the empty picture is still there")
	}
	want(t, "again", checkStep(c, 22), StatusPass)
}

func TestAnotherWallpaperProgramIsRetired(t *testing.T) {
	e, c := fixture(t)
	startup := filepath.Join(e.ConfigHome, "niri", "config.d", "50-startup.kdl")
	write(t, startup, "spawn-at-startup \"inir\" \"x\"\n  spawn-at-startup \"/usr/bin/swaybg\" \"-i\" \"a.png\"\nspawn-sh-at-startup \"swaybg -i b\"\n", 0o644)
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go cmd.Wait()
	c.procs = func() []process {
		if !alive(cmd.Process.Pid) {
			return nil
		}
		return []process{{cmd.Process.Pid, "swaybg", []string{"swaybg"}}}
	}
	t.Setenv("PATH", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	if r := mendStep(c, 22); r.Status != StatusFixed {
		t.Fatalf("%v", r)
	}
	data, _ := os.ReadFile(startup)
	if got := string(data); got != "spawn-at-startup \"inir\" \"x\"\n  /-spawn-at-startup \"/usr/bin/swaybg\" \"-i\" \"a.png\"\n/-spawn-sh-at-startup \"swaybg -i b\"\n" {
		t.Errorf("startup is now %q", got)
	}
	if alive(cmd.Process.Pid) {
		t.Error("still running")
	}
	if kept, _ := filepath.Glob(startup + ".bak-*"); len(kept) == 0 {
		t.Error("no copy of the startup file")
	}

	write(t, filepath.Join(e.ConfDir, "config.json"), `{"enabledPanels": ["iiBar"]}`, 0o644)
	c.procs = func() []process { return []process{{1, "swaybg", nil}} }
	want(t, "the person's own background", checkStep(c, 22), StatusPass)
}

func TestARepairThatFailsIsAFailure(t *testing.T) {
	_, c := fixture(t)
	st := Step{N: 1, ID: "x", Title: "Checking x", check: func(_ *checker, s *step) {
		s.mend("broken", "Fixed x", func() error { return errors.New("no way") })
	}}
	r := c.repair(st, c.look(st), Options{})
	if r.Status != StatusFail || len(r.Lines) != 2 || r.Lines[0].Level != LevelFail || r.Lines[1].Text != "no way" {
		t.Errorf("%v", r)
	}
	st.Fixer = true
	st.check = func(_ *checker, s *step) { s.fixable("missing", "Installed") }
	if r := c.repair(st, c.look(st), Options{}); r.Status != StatusFail {
		t.Errorf("without a bash doctor: %v", r)
	}
	for _, l := range c.repair(st, c.look(st), Options{}).Lines {
		if l.Level == LevelFixable {
			t.Errorf("still offers to fix it: %v", l)
		}
	}
}

func TestNiriIncludesComeBack(t *testing.T) {
	e, c := fixture(t)
	t.Setenv("PATH", t.TempDir())
	write(t, filepath.Join(e.ConfigHome, "niri", "config.kdl"), "include \"config.d/70-binds.kdl\"\n", 0o644)
	write(t, filepath.Join(e.RuntimeDir, "defaults", "niri", "config.d", "70-binds.kdl"), "binds {\n    Mod+Space { spawn \"inir\" \"overview\" \"toggle\"; }\n}\n", 0o644)
	if r := mendStep(c, 24); r.Status != StatusFixed {
		t.Fatalf("%v", r)
	}
	s := checkStep(c, 24)
	want(t, "restored", s, StatusPass)
	for _, l := range s.lines {
		if l.Level == LevelWarn {
			t.Errorf("keys not seen: %v", l)
		}
	}
}

func TestOtherShells(t *testing.T) {
	e, c := fixture(t)
	t.Setenv("PATH", t.TempDir())
	c.procs = func() []process {
		return []process{{1, "qs", []string{"qs", "-p", e.RuntimeDir}}, {2, "qs", []string{"qs", "-c", "notes"}}}
	}
	want(t, "ours and a small window", checkStep(c, 21), StatusPass)
	c.procs = func() []process { return []process{{1, "qs", []string{"qs", "-c", "noctalia-shell"}}} }
	want(t, "noctalia", checkStep(c, 21), StatusFixable)
	c.procs = func() []process { return []process{{1, "waybar", nil}} }
	want(t, "waybar", checkStep(c, 21), StatusFixable)
	write(t, filepath.Join(e.ConfDir, "config.json"), `{"enabledPanels": ["iiBackground"]}`, 0o644)
	want(t, "waybar, the shell's bar off", checkStep(c, 21), StatusPass)
	c.procs = func() []process { return []process{{1, "mako", nil}} }
	want(t, "mako", checkStep(c, 20), StatusFixable)
}

func TestFind(t *testing.T) {
	for word, n := range map[string]int{"wallpaper": 22, "Wallpapers": 22, "sound": 26, "keys": 24, "password": 16, "waybar": 21} {
		if got := Find(word); !slices.Contains(got, n) {
			t.Errorf("%s finds %v", word, got)
		}
	}
	if got := Find("zzz"); len(got) != 0 {
		t.Errorf("zzz finds %v", got)
	}
}

func TestEnvironmentProfiles(t *testing.T) {
	e, c := fixture(t)
	write(t, filepath.Join(e.Home, ".bashrc"), "# nothing\n", 0o644)
	s := checkStep(c, 23)
	want(t, "bashrc without the iNiR block", s, StatusFixable)
	write(t, filepath.Join(e.Home, ".bashrc"), "# iNiR environment\n# end iNiR\n", 0o644)
	want(t, "set", checkStep(c, 23), StatusPass)
	write(t, filepath.Join(e.ConfigHome, "environment.d", "quickshell-mem.conf"), "MALLOC_ARENA_MAX=2\n", 0o644)
	want(t, "legacy allocator", checkStep(c, 23), StatusFixable)
}

func TestLegacyNiriStartup(t *testing.T) {
	e, c := fixture(t)
	write(t, filepath.Join(e.ConfigHome, "niri", "config.kdl"), "spawn-at-startup \"qs\" \"-c\" \"ii\"\n", 0o644)
	if !c.legacyNiriStartup() {
		t.Error("qs -c ii not seen")
	}
	write(t, filepath.Join(e.ConfigHome, "niri", "config.kdl"), "spawn-at-startup \"inir\" \"run\"\n", 0o644)
	if c.legacyNiriStartup() {
		t.Error("inir run is not the legacy line")
	}
}

func TestDenoVersion(t *testing.T) {
	dir := t.TempDir()
	for v, ok := range map[string]bool{"2.3.0": true, "2.10.1": true, "2.2.9": false, "1.46.3": false, "3.0.0": true} {
		bin := filepath.Join(dir, "deno-"+v)
		write(t, bin, "#!/bin/sh\necho 'deno "+v+" (stable, release)'\n", 0o755)
		if got := denoCompatible(bin); got != ok {
			t.Errorf("deno %s: %v", v, got)
		}
	}
}

func TestCriticalFilesFamilies(t *testing.T) {
	e, c := fixture(t)
	want(t, "default family", checkStep(c, 4), StatusPass)
	write(t, filepath.Join(e.ConfDir, "config.json"), `{"panelFamily": "iris"}`, 0o644)
	want(t, "family missing", checkStep(c, 4), StatusFail)
	c.jq = false // bash can't read the family without jq
	want(t, "family unknown", checkStep(c, 4), StatusPass)
	c.jq = true
	write(t, filepath.Join(e.RuntimeDir, "modules", "iris", "plugin.json"), "{}", 0o644)
	want(t, "family installed", checkStep(c, 4), StatusPass)
	os.Symlink(filepath.Join(e.DataHome, "inir", "plugins", "gone"), filepath.Join(e.RuntimeDir, "modules", "gone"))
	want(t, "link broken", checkStep(c, 4), StatusFail)
}

func TestOwnRuntime(t *testing.T) {
	e, c := fixture(t)
	runtime := filepath.Join(e.DataHome, "inir", "runtime")
	write(t, filepath.Join(runtime, "0.1.0", "bin", "qs"), "#!/bin/sh\nexit 0\n", 0o755)
	if err := os.Symlink("0.1.0", filepath.Join(runtime, "current")); err != nil {
		t.Fatal(err)
	}
	want(t, "starts", checkStep(c, 15), StatusPass)
	want(t, "polkit", checkStep(c, 16), StatusPass)
	// the Web Apps tab turned on: Qt WebEngine is wanted over qs-rs 0.1.0
	write(t, filepath.Join(e.RepoRoot, "shell.qml"), "", 0o644)
	write(t, filepath.Join(e.RuntimeDir, "sdata", "prebuilt.json"), `{"parts":{"qs-rs":{"dest":"runtime","version":"0.1.0","sha256":"cd"},"qs-rs-webengine":{"dest":"runtime","with":"qs-rs","when":"sidebar.plugins.enable","title":"Qt WebEngine","sha256":"ab"}}}`, 0o644)
	write(t, filepath.Join(e.ConfDir, "config.json"), `{"sidebar":{"plugins":{"enable":true}}}`, 0o644)
	write(t, filepath.Join(runtime, "0.1.0", ".sha256"), "cd\n", 0o644)
	want(t, "add-on missing", checkStep(c, 15), StatusFixable)
	write(t, filepath.Join(runtime, "0.1.0", ".qs-rs-webengine.sha256"), "ab\n", 0o644)
	want(t, "add-on marker alone", checkStep(c, 15), StatusFixable)
	for _, file := range []string{"qml/QtWebEngine/qmldir", "qml/QtWebChannel/qmldir", "lib/libQt6WebEngineCore.so.6", "libexec/qt.conf", "resources/qtwebengine_resources.pak"} {
		write(t, filepath.Join(runtime, "0.1.0", file), "fixture", 0o644)
	}
	write(t, filepath.Join(runtime, "0.1.0", "libexec/QtWebEngineProcess"), "#!/bin/sh\nexit 0\n", 0o755)
	want(t, "add-on in", checkStep(c, 15), StatusPass)
	// A complete inactive pin must not hide missing WebEngine in the runtime
	// actually in use, nor trigger downloading over a development generation.
	write(t, filepath.Join(runtime, "dev", "bin", "qs"), "#!/bin/sh\nexit 0\n", 0755)
	if err := os.Remove(filepath.Join(runtime, "current")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("dev", filepath.Join(runtime, "current")); err != nil {
		t.Fatal(err)
	}
	addons := c.pendingAddons()
	if len(addons) != 1 || addons[0].repairable {
		t.Fatalf("inactive pin diagnosis: %+v", addons)
	}
	if hasNativeRepair(c.look(Steps[14])) {
		t.Fatal("attempted to repair development runtime")
	}
	if err := os.Remove(filepath.Join(runtime, "current")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("0.1.0", filepath.Join(runtime, "current")); err != nil {
		t.Fatal(err)
	}

	write(t, filepath.Join(runtime, "0.1.0", "bin", "qs"), "#!/bin/sh\nexit 1\n", 0o755)
	want(t, "won't start", checkStep(c, 15), StatusFixable)
	os.RemoveAll(filepath.Join(runtime, "0.1.0"))
	want(t, "gone", checkStep(c, 15), StatusFixable)
}

func TestAccelHooks(t *testing.T) {
	e, c := fixture(t)
	if !c.accelHooksOK() {
		t.Fatal("nothing installed")
	}
	accel := filepath.Join(e.DataHome, "inir", "accel")
	bin := filepath.Join(accel, "current", "inir-accel")
	write(t, filepath.Join(accel, "0.1.0", "inir-accel"), "", 0o755)
	if err := os.Symlink("0.1.0", filepath.Join(accel, "current")); err != nil {
		t.Fatal(err)
	}
	gen := filepath.Join(e.StateHome, "quickshell", "user", "generated", "bin")
	os.MkdirAll(gen, 0o755)
	if c.accelHooksOK() {
		t.Fatal("accel there, no hooks")
	}
	var hooks []string
	for _, g := range accelGo {
		hooks = append(hooks, filepath.Join(gen, g))
	}
	for _, h := range hooks {
		os.Symlink(bin, h)
	}
	if !c.accelHooksOK() {
		t.Fatal("hooks set")
	}
	os.Remove(filepath.Join(accel, "current"))
	if c.accelHooksOK() {
		t.Fatal("accel gone, hooks left")
	}
}

func TestConfiguredFontsFromFamilies(t *testing.T) {
	e, _ := fixture(t)
	write(t, filepath.Join(e.RuntimeDir, "modules", "iris", "plugin.json"), `{"settings":{"font":{"key":"iris.appearance.fontFamily","fallback":"Geist"}}}`, 0o644)
	write(t, filepath.Join(e.RuntimeDir, "modules", "waffle", "plugin.json"), `{"settings":{"font":{"key":"waffles.theming.font.family","fallback":"Noto Sans"}}}`, 0o644)
	cfg := filepath.Join(e.ConfDir, "config.json")
	write(t, cfg, `{"appearance":{"typography":{"mainFont":"Roboto Flex"}},"iris":{"appearance":{"fontFamily":""}},"waffles":{"theming":{"font":{"family":"Segoe"}}}}`, 0o644)
	// iRiS has no font set: the one it falls back to is the one it shows
	if got := strings.Join(configuredFonts(cfg, e.RuntimeDir), ","); got != "Geist,Roboto Flex,Segoe" {
		t.Fatalf("got %q", got)
	}
	// a key whose path hits a string or a false, and a broken manifest, cost only their own family
	write(t, filepath.Join(e.RuntimeDir, "modules", "broken", "plugin.json"), `{`, 0o644)
	write(t, cfg, `{"appearance":{"typography":{"mainFont":"Roboto Flex"}},"iris":"x","waffles":{"theming":{"font":{"family":false}}}}`, 0o644)
	if got := strings.Join(configuredFonts(cfg, e.RuntimeDir), ","); got != "Geist,Noto Sans,Roboto Flex" {
		t.Fatalf("got %q", got)
	}
}

func TestCompositorChoiceReadsThePick(t *testing.T) {
	dir := t.TempDir()
	if got := CompositorChoice(dir); got != "" {
		t.Fatalf("no file: %q", got)
	}
	for in, want := range map[string]string{"niri\n": "niri", "both": "both", "jay\n": "jay", "hyprland\n": "hyprland", "kde\n": ""} {
		os.WriteFile(filepath.Join(dir, "compositor"), []byte(in), 0o644)
		if got := CompositorChoice(dir); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestHyprlandWantedKeepsAPersonsOwnConfig(t *testing.T) {
	conf, home := t.TempDir(), t.TempDir()
	if !HyprlandWanted(conf, home) {
		t.Fatal("no hyprland.lua: iNiR sets itself up")
	}
	os.MkdirAll(filepath.Join(home, "hypr"), 0o755)
	write := func(text string) { os.WriteFile(filepath.Join(home, "hypr", "hyprland.lua"), []byte(text), 0o644) }
	for text, want := range map[string]bool{
		"-- ───\n-- iNiR — Hyprland configuration (Hyprland 0.55 or newer: Lua config)\n": true,
		"-- generated\nautogenerated = true\n":                                            true,
		"hl.config({ general = { layout = \"dwindle\" } })\n":                             false,
	} {
		write(text)
		if got := HyprlandWanted(conf, home); got != want {
			t.Errorf("HyprlandWanted(%q) = %v, want %v", text, got, want)
		}
	}
	write("-- iNiR — Hyprland configuration\n")
	os.WriteFile(filepath.Join(conf, "hyprland-off"), []byte("off\n"), 0o644)
	if HyprlandWanted(conf, home) {
		t.Error("turned off with 'inir compositor remove hyprland': not wanted")
	}
}

func TestNativeFilesystemRepairs(t *testing.T) {
	e, c := fixture(t)
	e.SetupDir = e.RuntimeDir
	// An installed modern setup must not be invoked for native repairs.
	marker := filepath.Join(e.Home, "bash-called")
	write(t, filepath.Join(e.SetupDir, "sdata/lib/doctor.sh"), "_doctor_wants() { :; }\n", 0o644)
	write(t, filepath.Join(e.SetupDir, "setup"), "#!/bin/sh\ntouch '"+marker+"'\nexit 1\n", 0o755)
	script := filepath.Join(e.RuntimeDir, "scripts", "private.sh")
	write(t, script, "#!/bin/sh\n", 0o600)
	external := filepath.Join(e.Home, "external.sh")
	write(t, external, "", 0o644)
	if err := os.Symlink(external, filepath.Join(e.RuntimeDir, "scripts", "linked.sh")); err != nil {
		t.Fatal(err)
	}
	// Only the chosen repairs run; a second run is a no-op.
	r := Run(e, Options{Fix: true, Yes: true, Only: []int{5, 8}})
	if !r.OK() || len(r.Steps) != 2 || r.Steps[0].Status != StatusFixed || r.Steps[1].Status != StatusFixed {
		t.Fatalf("native repairs: %+v", r)
	}
	if exists(marker) {
		t.Fatal("native repair invoked Bash")
	}
	for path, want := range map[string]os.FileMode{script: 0o700, external: 0o644} {
		st, err := os.Stat(path)
		if err != nil || st.Mode().Perm() != want {
			t.Fatalf("unexpected permission change: %s %v %v", path, st, err)
		}
	}
	want(t, "script repaired", checkStep(c, 5), StatusPass)
	want(t, "directories repaired", checkStep(c, 8), StatusPass)
	r = Run(e, Options{Fix: true, Yes: true, Only: []int{5, 8}})
	if !r.OK() || r.Summary.Fixed != 0 || exists(marker) {
		t.Fatalf("not idempotent: %+v", r)
	}
}

func TestScriptRepairRefusesReplacedFile(t *testing.T) {
	e, c := fixture(t)
	script := filepath.Join(e.RuntimeDir, "scripts", "bad.sh")
	write(t, script, "old", 0o644)
	st := checkStep(c, 5)
	want(t, "initial", st, StatusFixable)
	if err := os.Rename(script, script+".old"); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(e.Home, "external.sh")
	write(t, external, "new", 0o644)
	if err := os.Symlink(external, script); err != nil {
		t.Fatal(err)
	}
	if err := st.lines[0].mend(); err == nil {
		t.Fatal("followed a replaced script link")
	}
	info, err := os.Stat(external)
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatal("changed the external file")
	}
	if err := os.Remove(script); err != nil {
		t.Fatal(err)
	}
	write(t, script, "replacement", 0o644)
	if err := st.lines[0].mend(); err == nil {
		t.Fatal("changed a different inode")
	}
}

func TestNativeRepairFailureAndPackageOwnership(t *testing.T) {
	e, c := fixture(t)
	write(t, filepath.Join(e.CacheHome, "quickshell"), "not a directory", 0o600)
	if r := mendStep(c, 8); r.Status != StatusFail {
		t.Fatalf("directory obstruction reported repaired: %+v", r)
	}
	script := filepath.Join(e.RuntimeDir, "scripts", "bad.sh")
	write(t, script, "", 0o644)
	write(t, filepath.Join(e.RuntimeDir, "version.json"), `{"installMode":"package-managed","updateStrategy":"package-manager"}`, 0o644)
	st := checkStep(c, 5)
	want(t, "externally managed script", st, StatusFail)
	for _, l := range st.lines {
		if l.mend != nil {
			t.Fatal("offered to chmod a package-managed script")
		}
	}
}

func TestRepairMustResolveProblem(t *testing.T) {
	e, c := fixture(t)
	st := Step{N: 5, ID: "x", Title: "Checking x", check: func(_ *checker, s *step) {
		s.mend("still broken", "Fixed x", func() error { return nil })
	}}
	r := c.repair(st, c.look(st), Options{})
	if r.Status != StatusFail || slices.ContainsFunc(r.Lines, func(l Line) bool { return l.Level == LevelFixed }) {
		t.Fatalf("successful no-op was reported fixed: %+v", r)
	}
	// Old Bash repairs must also be checked rather than trusted.
	e.SetupDir = e.RuntimeDir
	write(t, filepath.Join(e.SetupDir, "sdata/lib/doctor.sh"), "_doctor_wants() { :; }\n", 0o644)
	st.Fixer = true
	st.check = func(_ *checker, s *step) { s.fixable("still broken", "Fixed x") }
	for _, status := range []string{"fixed", "pass"} {
		write(t, filepath.Join(e.SetupDir, "setup"), "#!/bin/sh\nfor arg; do case \"$arg\" in --report=*) printf '5 "+status+"\\n' > \"${arg#--report=}\";; esac; done\n", 0o755)
		r = c.repair(st, c.look(st), Options{})
		if r.Status != StatusFail || slices.ContainsFunc(r.Lines, func(l Line) bool { return l.Level == LevelFixed }) {
			t.Fatalf("Bash %s masked unresolved repair: %+v", status, r)
		}
	}
}

func TestSelectiveRepairsNeverRunLegacyWholeDoctor(t *testing.T) {
	e, _ := fixture(t)
	e.SetupDir = e.RuntimeDir
	marker := filepath.Join(e.Home, "whole-doctor")
	write(t, filepath.Join(e.SetupDir, "setup"), "#!/bin/sh\ntouch '"+marker+"'\n", 0o755)
	r := Run(e, Options{Fix: true, Only: []int{8}})
	if !r.OK() || r.Steps[0].Status != StatusFixed || exists(marker) {
		t.Fatalf("native repair on old setup: %+v", r)
	}
	// A selected step that still needs Bash must fail safely, not run the
	// entire legacy doctor under an unrecognized --only flag.
	r = Run(e, Options{Fix: true, Only: []int{10}})
	if r.OK() || exists(marker) {
		t.Fatalf("legacy repair exceeded the selected scope: %+v", r)
	}
}

func TestUnresolvedFixableReportFailsInBothModes(t *testing.T) {
	for _, mode := range []string{"check", "fix"} {
		r := &Report{Mode: mode, Steps: []StepResult{{Status: StatusFixable}}}
		if r.OK() {
			t.Fatalf("%s reported unresolved repairs as success", mode)
		}
	}
}

func TestSupportedCompositorUnitsInstalledGeneration(t *testing.T) {
	candidates := []string{"niri.service", "umbriel.service", "hyprland-session.target"}
	old := "[Unit]\nPartOf=niri.service umbriel.service\nAfter=niri.service umbriel.service\n[Service]\n# After=hyprland-session.target\n"
	got := supportedCompositorUnits(candidates, old)
	if strings.Join(got, " ") != "niri.service umbriel.service" {
		t.Fatalf("old service wants: %v", got)
	}
	current := "[Unit]\nPartOf=" + strings.Join(candidates, " ") + "\nAfter=" + strings.Join(candidates, " ") + "\n"
	if got := supportedCompositorUnits(candidates, current); strings.Join(got, " ") != strings.Join(candidates, " ") {
		t.Fatalf("current service wants: %v", got)
	}
}

func TestABIRecipeRelease(t *testing.T) {
	recipe := "pkgver=0.3.2\npkgrel=1\n"
	for v, rel := range map[string]string{"0.3.2-2": "2.1", "0.3.2-2.1": "2.2", "0.3.1-4": "1", "broken": "1"} {
		if got := bumpRecipe(recipe, v); got != "pkgver=0.3.2\npkgrel="+rel+"\n" {
			t.Fatal(v, got)
		}
	}
}
