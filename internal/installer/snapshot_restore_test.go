package installer

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/snowarch/inir-cli/internal/session"
)

func restoreFixture(t *testing.T) (restoreOptions, string, string) {
	t.Helper()
	o := snapshotFixture(t)
	base := filepath.Dir(o.ConfigHome)
	runtime := filepath.Join(o.ConfigHome, "quickshell", "inir")
	launcher := filepath.Join(runtime, "scripts", "inir")
	bin := filepath.Join(base, "bin", "inir")
	unit := filepath.Join(o.ConfigHome, "systemd", "user", "inir.service")
	asset := filepath.Join(runtime, "assets", "systemd", "inir.service")
	stopLog := filepath.Join(base, "lifecycle")
	t.Setenv("RESTORE_TEST_LIFECYCLE", stopLog)
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "run"))
	t.Setenv("NIRI_SOCKET", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	beforeLauncher := "#!/bin/sh\nprintf '%s\\n' \"$1\" >>\"$RESTORE_TEST_LIFECYCLE\"\n"
	beforeAsset := "[Service]\nExecStart=/usr/bin/inir run --session\nExecStopPost=-/usr/bin/inir cleanup-orphans\n# before\n"
	snapshotWrite(t, launcher, beforeLauncher, 0755)
	snapshotWrite(t, bin, beforeLauncher, 0755)
	snapshotWrite(t, asset, beforeAsset, 0644)
	content, err := session.RenderCopyUnit(asset, bin)
	if err != nil {
		t.Fatal(err)
	}
	snapshotWrite(t, unit, string(content), 0644)
	snapshotWrite(t, o.CLI, "#!/bin/sh\necho 'inir-cli 1.0.0'\n", 0755)
	id, err := createSnapshot(context.Background(), o, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	r := restoreOptions{Dir: o.Dir, ID: id, ConfigHome: o.ConfigHome, Profile: o.Profile,
		StateHome: o.StateHome, DataHome: o.DataHome, Pins: o.Pins, BinHome: filepath.Dir(bin),
		Repo: filepath.Join(base, "checkout"), Auto: true, CLIDest: filepath.Join(o.DataHome, "inir", "cli", "inir")}
	snapshotWrite(t, launcher, beforeLauncher+"# after\n", 0755)
	snapshotWrite(t, bin, beforeLauncher+"# after\n", 0755)
	snapshotWrite(t, asset, strings.ReplaceAll(beforeAsset, "# before", "# after"), 0644)
	content, err = session.RenderCopyUnit(asset, bin)
	if err != nil {
		t.Fatal(err)
	}
	snapshotWrite(t, unit, string(content), 0644)
	snapshotWrite(t, unit+".d/personal.conf", "personal drop-in", 0644)
	snapshotWrite(t, filepath.Join(runtime, "shell.qml"), "updated runtime", 0644)
	snapshotWrite(t, filepath.Join(runtime, "new-file"), "remove", 0644)
	snapshotWrite(t, filepath.Join(o.Profile, "config.json"), "{\"personal\":false}", 0600)
	snapshotWrite(t, filepath.Join(o.Profile, "version.json"), "{\"version\":\"3.2.1\"}", 0600)
	snapshotWrite(t, filepath.Join(o.ConfigHome, "niri", "config.d", "own.kdl"), "changed", 0644)
	snapshotWrite(t, filepath.Join(o.ConfigHome, "niri", "config.d", "new.kdl"), "remove", 0644)
	snapshotWrite(t, r.CLIDest, "#!/bin/sh\necho 'inir-cli 2.0.0'\n", 0755)
	snapshotWrite(t, filepath.Join(o.DataHome, "inir", "runtime", "new", "bin", "qs"), "updated", 0755)
	link := filepath.Join(o.DataHome, "inir", "runtime", "current")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("new", link); err != nil {
		t.Fatal(err)
	}
	return r, stopLog, filepath.Join(o.Dir, id)
}

func TestNativeSnapshotRestore(t *testing.T) {
	o, lifecycle, snap := restoreFixture(t)
	if err := restoreSnapshot(context.Background(), o, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	runtime := filepath.Join(o.ConfigHome, "quickshell", "inir")
	for _, pair := range [][2]string{
		{"inir/shell.qml", filepath.Join(runtime, "shell.qml")},
		{"inir/scripts/inir", filepath.Join(o.BinHome, "inir")},
		{"config.json", filepath.Join(o.Profile, "config.json")},
		{"installed-version.json", filepath.Join(o.Profile, "version.json")},
		{"niri-config.d/own.kdl", filepath.Join(o.ConfigHome, "niri", "config.d", "own.kdl")},
		{"inir-cli", o.CLIDest},
	} {
		want, err := os.ReadFile(filepath.Join(snap, pair[0]))
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(pair[1])
		if err != nil || !bytes.Equal(want, got) {
			t.Fatalf("restored %s: %q %v", pair[1], got, err)
		}
	}
	for _, path := range []string{filepath.Join(runtime, "new-file"), filepath.Join(o.ConfigHome, "niri", "config.d", "new.kdl")} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("stale file: %s", path)
		}
	}
	if link, err := os.Readlink(filepath.Join(o.DataHome, "inir", "runtime", "current")); err != nil || link != "old" {
		t.Fatalf("runtime link: %s %v", link, err)
	}
	unit := filepath.Join(o.ConfigHome, "systemd", "user", "inir.service")
	if got, _ := os.ReadFile(unit); !bytes.Contains(got, []byte("# before")) {
		t.Fatalf("managed unit: %s", got)
	}
	if got, _ := os.ReadFile(unit + ".d/personal.conf"); string(got) != "personal drop-in" {
		t.Fatal("personal drop-in changed")
	}
	if got, _ := os.ReadFile(lifecycle); string(got) != "stop\n" {
		t.Fatalf("lifecycle: %s", got)
	}
	if stages, _ := filepath.Glob(filepath.Join(filepath.Dir(o.CLIDest), ".inir-preflight-*")); len(stages) != 0 {
		t.Fatalf("leftover CLI stages: %v", stages)
	}
	config := filepath.Join(o.Profile, "config.json")
	first, _ := os.Stat(config)
	if err := restoreSnapshot(context.Background(), o, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(config)
	if !os.SameFile(first, after) {
		t.Fatal("unchanged config unnecessarily replaced")
	}
}

func TestNativeSnapshotRestoreRefusesBeforeStop(t *testing.T) {
	for _, scenario := range []string{"checkpoint", "registry", "executable", "personal-link", "runtime-link", "package-managed", "niri-link", "engine", "version", "missing-version"} {
		t.Run(scenario, func(t *testing.T) {
			o, lifecycle, snap := restoreFixture(t)
			config := filepath.Join(o.Profile, "config.json")
			switch scenario {
			case "checkpoint":
				snapshotWrite(t, filepath.Join(snap, "hub", "checkpoint.json"), "corrupt", 0600)
			case "registry":
				o.Expect = strings.Repeat("f", 64)
			case "executable":
				snapshotWrite(t, filepath.Join(snap, "inir-cli"), "#!/bin/sh\necho broken\n", 0755)
			case "personal-link":
				personal := filepath.Join(filepath.Dir(config), "personal")
				snapshotWrite(t, personal, "preserve", 0600)
				if err := os.Remove(config); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(personal, config); err != nil {
					t.Fatal(err)
				}
			case "runtime-link":
				runtime := filepath.Join(o.ConfigHome, "quickshell", "inir")
				if err := os.Rename(runtime, runtime+".real"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(runtime+".real", runtime); err != nil {
					t.Fatal(err)
				}
			case "package-managed":
				o.Auto = false
				snapshotWrite(t, filepath.Join(o.Profile, "version.json"), `{"installMode":"package-managed"}`, 0600)
			case "niri-link":
				dir := filepath.Join(o.ConfigHome, "niri", "config.d")
				if err := os.Rename(dir, dir+".real"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(dir+".real", dir); err != nil {
					t.Fatal(err)
				}
			case "engine":
				snapshotWrite(t, filepath.Join(snap, "prebuilt-links"), "runtime missing-generation\n", 0600)
			case "version":
				snapshotWrite(t, filepath.Join(snap, "installed-version.json"), `{"version":"9.9.9","commit":"abcdef1"}`, 0600)
			case "missing-version":
				if err := os.Remove(filepath.Join(snap, "installed-version.json")); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.ReadFile(config)
			if err != nil {
				t.Fatal(err)
			}
			if err := restoreSnapshot(context.Background(), o, io.Discard, io.Discard); err == nil {
				t.Fatal("unsafe rollback accepted")
			}
			if _, err := os.Stat(lifecycle); !os.IsNotExist(err) {
				t.Fatal("shell stopped before validation")
			}
			after, err := os.ReadFile(config)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("config mutated by refused rollback")
			}
			if stages, _ := filepath.Glob(filepath.Join(filepath.Dir(o.CLIDest), ".inir-preflight-*")); len(stages) != 0 {
				t.Fatalf("leftover CLI stages: %v", stages)
			}
		})
	}
}

func TestNativeRestorePreservesPersonalLauncherAndUnit(t *testing.T) {
	o, _, _ := restoreFixture(t)
	bin := filepath.Join(o.BinHome, "inir")
	unit := filepath.Join(o.ConfigHome, "systemd", "user", "inir.service")
	snapshotWrite(t, bin, "#!/bin/sh\n# mine\n", 0755)
	snapshotWrite(t, unit, "[Service]\n# mine\n", 0644)
	if err := restoreSnapshot(context.Background(), o, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{bin, unit} {
		if got, _ := os.ReadFile(path); !bytes.Contains(got, []byte("# mine")) {
			t.Fatalf("personal file replaced: %s", path)
		}
	}
}
