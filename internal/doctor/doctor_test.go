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
	write(t, filepath.Join(e.RuntimeDir, ".inir-manifest"), "", 0o644)
	want(t, "manifest there", checkStep(c, 10), StatusPass)
}

func TestVersionTracking(t *testing.T) {
	e, c := fixture(t)
	want(t, "missing", checkStep(c, 9), StatusFixable)
	write(t, filepath.Join(e.ConfDir, "version.json"), `{"version": "2.34.0"}`, 0o644)
	s := checkStep(c, 9)
	want(t, "incomplete", s, StatusFixable)
	if s.lines[0].Fix != "Repaired incomplete version tracking" {
		t.Errorf("fix text %q", s.lines[0].Fix)
	}
	write(t, filepath.Join(e.ConfDir, "version.json"), `{"version": "2.34.0", "commit": "abc"}`, 0o644)
	want(t, "complete", checkStep(c, 9), StatusPass)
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
	write(t, filepath.Join(e.RepoRoot, "sdata", "prebuilt.json"), `{"parts":{"qs-rs":{"dest":"runtime","version":"0.1.0","sha256":"cd"},"qs-rs-webengine":{"dest":"runtime","with":"qs-rs","when":"sidebar.plugins.enable","title":"Qt WebEngine","sha256":"ab"}}}`, 0o644)
	write(t, filepath.Join(e.ConfDir, "config.json"), `{"sidebar":{"plugins":{"enable":true}}}`, 0o644)
	write(t, filepath.Join(runtime, "0.1.0", ".sha256"), "cd\n", 0o644)
	want(t, "add-on missing", checkStep(c, 15), StatusFixable)
	write(t, filepath.Join(runtime, "0.1.0", ".qs-rs-webengine.sha256"), "ab\n", 0o644)
	want(t, "add-on in", checkStep(c, 15), StatusPass)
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
