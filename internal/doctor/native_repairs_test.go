package doctor

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestNativeThemeRepair(t *testing.T) {
	for _, mode := range []string{"success", "no-output", "error", "qt-disabled"} {
		t.Run(mode, func(t *testing.T) {
			e, c := fixture(t)
			wall := filepath.Join(e.Home, "wall paper.jpg")
			write(t, wall, "image", 0600)
			cfg := map[string]any{"background": map[string]string{"wallpaperPath": wall}, "appearance": map[string]any{"wallpaperTheming": map[string]bool{"enableQtApps": mode != "qt-disabled"}}}
			data, _ := json.Marshal(cfg)
			write(t, filepath.Join(e.ConfDir, "config.json"), string(data), 0600)
			write(t, filepath.Join(e.ConfigHome, "matugen", "templates.json"), "{}", 0600)
			accel := filepath.Join(e.DataHome, "inir", "accel", "current", "inir-accel")
			body := `#!/bin/sh
set -eu
[ "$#" = 9 ]
[ "$1" = material-colors ] && [ "$2" = --path ] && [ "$3" = "$HOME/wall paper.jpg" ]
[ "$4" = --mode ] && [ "$5" = dark ] && [ "$6" = --json-output ]
[ "$8" = --render-templates ] && [ "$9" = "$XDG_CONFIG_HOME/matugen" ]
printf '%s\n' "$@" > "$HOME/accel-called"
`
			if mode == "error" {
				body += "exit 7\n"
			} else if mode != "no-output" {
				body += "printf '{}\\n' > \"$7\"\n"
			}
			write(t, accel, body, 0700)
			write(t, filepath.Join(e.RuntimeDir, "scripts/colors/apply-gtk-theme.sh"), `#!/bin/sh
set -eu
[ -f "$XDG_STATE_HOME/quickshell/user/generated/colors.json" ]
mkdir -p "$XDG_DATA_HOME/color-schemes"
printf 'colors\n' > "$XDG_DATA_HOME/color-schemes/Darkly.colors"
`, 0700)
			e.SetupDir = filepath.Join(e.Home, "setup-root")
			write(t, filepath.Join(e.SetupDir, "setup"), "#!/bin/sh\ntouch \"$HOME/legacy-called\"; exit 1\n", 0700)
			want(t, "check", checkStep(c, 18), StatusFixable)
			if exists(filepath.Join(e.Home, "accel-called")) {
				t.Fatal("check mutated state")
			}
			r := mendStep(c, 18)
			if mode == "error" || mode == "no-output" {
				if r.Status != StatusFail || exists(filepath.Join(e.DataHome, "color-schemes/Darkly.colors")) {
					t.Fatalf("failed generation: %+v", r)
				}
			} else {
				if r.Status != StatusFixed || mendStep(c, 18).Status != StatusPass {
					t.Fatalf("repair: %+v", r)
				}
				if exists(filepath.Join(e.DataHome, "color-schemes/Darkly.colors")) != (mode != "qt-disabled") {
					t.Fatal("Qt app theming consent not respected")
				}
			}
			if !exists(filepath.Join(e.Home, "accel-called")) || exists(filepath.Join(e.Home, "legacy-called")) {
				t.Fatal("wrong repair route")
			}
		})
	}
}

func TestNativeMissingShellRepair(t *testing.T) {
	for _, mode := range []string{"success", "failed", "no-ipc"} {
		t.Run(mode, func(t *testing.T) {
			c, dir, raw := niriFixture(t)
			e := c.e
			raw["XDG_CURRENT_DESKTOP"], raw["WAYLAND_DISPLAY"] = "niri", "wayland-1"
			raw["NIRI_SOCKET"] = filepath.Join(dir, "niri.wayland-1.123.sock")
			t.Setenv("XDG_RUNTIME_DIR", dir)
			t.Setenv("INIR_TEST_SHELL", dir)
			qs := filepath.Join(dir, "bin", "qs")
			sleep, err := exec.LookPath("sleep")
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(sleep)
			if err != nil {
				t.Fatal(err)
			}
			write(t, qs, string(data), 0700)
			proc := exec.Command(qs, "30")
			proc.Env = append(os.Environ(), "WAYLAND_DISPLAY=wayland-1")
			if err := proc.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { proc.Process.Kill(); proc.Wait() })
			t.Setenv("INIR_TEST_SHELL_PID", strconv.Itoa(proc.Process.Pid))
			root := filepath.Join(dir, "quickshell")
			for _, p := range []string{"by-id/abc", "by-pid", "by-path", "by-shell/inir"} {
				if err := os.MkdirAll(filepath.Join(root, p), 0700); err != nil {
					t.Fatal(err)
				}
			}
			sum := md5.Sum([]byte(filepath.Join(e.RuntimeDir, "shell.qml")))
			if err := os.Symlink(filepath.Join(root, "by-shell/inir"), filepath.Join(root, "by-path", hex.EncodeToString(sum[:]))); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(root, "by-id/abc"), filepath.Join(root, "by-shell/inir/abc")); err != nil {
				t.Fatal(err)
			}
			listenTestSocket(t, filepath.Join(root, "by-id/abc/ipc.sock"))
			launcher := filepath.Join(e.BinHome, "inir")
			body := `#!/bin/sh
set -eu
[ "$1" = start ] && [ "$2" = -c ] && [ "$WAYLAND_DISPLAY" = wayland-1 ]
printf '%s\n' "$@" >> "$INIR_TEST_SHELL/launches"
`
			if mode == "failed" {
				body += "exit 2\n"
			} else {
				body += "ln -s \"$INIR_TEST_SHELL/quickshell/by-id/abc\" \"$INIR_TEST_SHELL/quickshell/by-pid/$INIR_TEST_SHELL_PID\"\n"
			}
			write(t, launcher, body, 0700)
			if mode == "no-ipc" {
				write(t, filepath.Join(dir, "no-ipc"), "", 0600)
			}
			want(t, "check", checkStep(c, 17), StatusFixable)
			if exists(filepath.Join(dir, "launches")) {
				t.Fatal("check started a shell")
			}
			r := mendStep(c, 17)
			if mode == "success" {
				if r.Status != StatusFixed || mendStep(c, 17).Status != StatusPass {
					t.Fatalf("repair: %+v", r)
				}
				got, _ := os.ReadFile(filepath.Join(dir, "launches"))
				if strings.Count(string(got), "start\n") != 1 {
					t.Fatal("duplicate start")
				}
			} else if r.Status != StatusFail {
				t.Fatalf("expected failure: %+v", r)
			}
			if mode == "no-ipc" && exists(filepath.Join(dir, "launches")) {
				t.Fatal("started without compositor IPC")
			}
		})
	}
}

func TestNativeQtPlatformThemeRepair(t *testing.T) {
	for _, mode := range []string{"main", "modular", "unused-modular", "changed"} {
		t.Run(mode, func(t *testing.T) {
			e, c := fixture(t)
			main := filepath.Join(e.ConfigHome, "niri/config.kdl")
			modular := filepath.Join(e.ConfigHome, "niri/config.d/40-environment.kdl")
			const original = "environment {\n    QT_QPA_PLATFORMTHEME \"qt6ct\" // old\n    // QT_QPA_PLATFORMTHEME \"qt6ct\"\n    OTHER \"qt6ct\"\n}\n"
			path := main
			if mode == "modular" {
				write(t, main, "include \"config.d/40-environment.kdl\" // managed\n", 0600)
				path = modular
			} else if mode == "unused-modular" {
				write(t, modular, original, 0600)
			}
			write(t, path, original, 0600)
			s := &step{}
			c.qtPlatformTheme(s)
			want(t, "check", s, StatusFixable)
			if backups, _ := filepath.Glob(path + ".bak-*"); len(backups) != 0 {
				t.Fatal("check wrote backup")
			}
			if mode == "changed" {
				write(t, path, original+"// new user edit\n", 0600)
				if err := s.lines[0].mend(); err == nil {
					t.Fatal("overwrote concurrent user edit")
				}
				return
			}
			if err := s.lines[0].mend(); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != strings.Replace(original, `QT_QPA_PLATFORMTHEME "qt6ct" // old`, `QT_QPA_PLATFORMTHEME "kde" // old`, 1) {
				t.Fatalf("config: %s (%v)", got, err)
			}
			if mode == "unused-modular" {
				got, _ := os.ReadFile(modular)
				if string(got) != original {
					t.Fatal("edited inactive include")
				}
			}
			s = &step{}
			c.qtPlatformTheme(s)
			want(t, "repeat", s, StatusPass)
		})
	}
}

func TestNativeEnvironmentRepair(t *testing.T) {
	e, c := fixture(t)
	profile := filepath.Join(e.Home, ".bashrc")
	target := filepath.Join(e.Home, "dotfiles", "bashrc")
	const initial = "# my dotfiles\nexport MY_VAR=hello\nsource ~/.local/share/iNiR-env.sh\n# mentions iNiR-env.sh for history\n"
	write(t, target, initial, 0600)
	if err := os.Symlink(target, profile); err != nil {
		t.Fatal(err)
	}
	zsh := filepath.Join(e.Home, ".zshrc")
	write(t, zsh, "# zsh config\n", 0640)
	conf := filepath.Join(e.ConfigHome, "environment.d/quickshell-mem.conf")
	write(t, conf, "# Quickshell/iNiR memory optimization\nMALLOC_ARENA_MAX=2\nMALLOC_MMAP_THRESHOLD_=131072\nMALLOC_TRIM_THRESHOLD_=1234\nOTHER=1\n", 0600)
	t.Setenv("MALLOC_ARENA_MAX", "2")
	t.Setenv("MALLOC_MMAP_THRESHOLD_", "524288")
	e.Getenv = os.Getenv
	want(t, "check", checkStep(c, 23), StatusFixable)
	if got, _ := os.ReadFile(target); string(got) != initial {
		t.Fatal("check changed profile")
	}
	if r := mendStep(c, 23); r.Status != StatusFixed {
		t.Fatalf("repair: %+v", r)
	}
	if r := mendStep(c, 23); r.Status != StatusPass {
		t.Fatalf("repeat: %+v", r)
	}
	got, _ := os.ReadFile(target)
	if !strings.Contains(string(got), "export MY_VAR=hello\n# mentions iNiR-env.sh for history") || strings.Contains(string(got), "source ~/.local/share/iNiR-env.sh") || strings.Count(string(got), "# iNiR environment") != 1 || !strings.Contains(string(got), "starship init bash") {
		t.Fatalf("profile: %s", got)
	}
	if !isSymlink(profile) {
		t.Fatal("dotfile symlink replaced")
	}
	if st, _ := os.Stat(target); st.Mode().Perm() != 0600 {
		t.Fatal("profile mode changed")
	}
	if got, _ := os.ReadFile(zsh); !strings.Contains(string(got), "starship init zsh") {
		t.Fatal("zsh block incorrect")
	}
	if got, _ := os.ReadFile(conf); string(got) != "MALLOC_TRIM_THRESHOLD_=1234\nOTHER=1\n" {
		t.Fatalf("allocator config: %s", got)
	}
	if os.Getenv("MALLOC_ARENA_MAX") != "" || os.Getenv("MALLOC_MMAP_THRESHOLD_") != "524288" {
		t.Fatal("wrong process variables cleared")
	}
}

func TestNativeAllocatorManager(t *testing.T) {
	for _, mode := range []string{"success", "ignored", "changed"} {
		t.Run(mode, func(t *testing.T) {
			e, c := fixture(t)
			yes := true
			c.usableUserSystemd = &yes
			dir := filepath.Join(e.Home, "manager")
			file := filepath.Join(dir, "environment")
			write(t, file, "MALLOC_ARENA_MAX=2\nMALLOC_MMAP_THRESHOLD_=9999\nOTHER=preserved\n", 0600)
			bin := filepath.Join(dir, "bin")
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			t.Setenv("INIR_TEST_MANAGER", dir)
			write(t, filepath.Join(bin, "systemctl"), `#!/bin/sh
set -eu
d="$INIR_TEST_MANAGER"
case "$1:$2" in
--user:show-environment) cat "$d/environment";;
--user:unset-environment)
  printf '%s\n' "$3" >> "$d/mutations"
  [ ! -f "$d/ignore" ] || exit 0
  sed -i "/^$3=/d" "$d/environment";;
*) exit 1;;
esac
`, 0700)
			s := checkStep(c, 23)
			want(t, "check", s, StatusFixable)
			if exists(filepath.Join(dir, "mutations")) {
				t.Fatal("check changed manager")
			}
			if mode == "changed" {
				write(t, file, "MALLOC_ARENA_MAX=8\nOTHER=preserved\n", 0600)
				if err := s.lines[0].mend(); err != nil || exists(filepath.Join(dir, "mutations")) {
					t.Fatal("changed value was overwritten")
				}
				return
			}
			if mode == "ignored" {
				write(t, filepath.Join(dir, "ignore"), "", 0600)
			}
			r := mendStep(c, 23)
			if mode == "ignored" {
				if r.Status != StatusFail {
					t.Fatalf("ignored update: %+v", r)
				}
				return
			}
			if r.Status != StatusFixed || mendStep(c, 23).Status != StatusPass {
				t.Fatalf("repair: %+v", r)
			}
			if got, _ := os.ReadFile(file); string(got) != "MALLOC_MMAP_THRESHOLD_=9999\nOTHER=preserved\n" {
				t.Fatalf("manager environment: %q", got)
			}
		})
	}
}
