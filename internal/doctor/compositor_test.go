package doctor

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/snowarch/inir-cli/internal/session"
)

func listenTestSocket(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
}

func niriFixture(t *testing.T) (*checker, string, session.Env) {
	t.Helper()
	e, c := fixture(t)
	dir, err := os.MkdirTemp("", "inir-niri-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	e.RuntimeHome = dir
	raw := session.Env{}
	e.processGetenv = raw.Get
	e.resolved = session.Env{"NIRI_SOCKET": "/gone", "WAYLAND_DISPLAY": "wayland-stale"}
	e.Getenv = func(key string) string {
		if v := raw.Get(key); v != "" {
			return v
		}
		return e.resolved.Get(key)
	}
	listenTestSocket(t, filepath.Join(dir, "systemd/private"))
	listenTestSocket(t, filepath.Join(dir, "wayland-1"))
	listenTestSocket(t, filepath.Join(dir, "niri.wayland-1.123.sock"))
	write(t, filepath.Join(dir, "pid"), "123\n", 0600)
	write(t, filepath.Join(dir, "environment"), "XDG_CURRENT_DESKTOP=niri\nWAYLAND_DISPLAY=wayland-stale\nNIRI_SOCKET=/gone\n", 0600)
	bin := filepath.Join(dir, "bin")
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("INIR_TEST_MANAGER", dir)
	write(t, filepath.Join(bin, "systemctl"), `#!/bin/sh
set -eu
d="$INIR_TEST_MANAGER"
case "$1:$2" in
--user:show-environment) cat "$d/environment";;
--user:show)
	[ "$3" = niri.service ]
	printf 'ActiveState=active\nMainPID=%s\n' "$(cat "$d/pid")";;
--user:set-environment)
	shift 2
	printf '%s\n' "$@" >> "$d/mutations"
	[ ! -f "$d/ignore-write" ] || exit 0
	printf 'XDG_CURRENT_DESKTOP=niri\n%s\n' "$@" > "$d/environment";;
*) exit 1;;
esac
`, 0700)
	write(t, filepath.Join(bin, "niri"), `#!/bin/sh
set -eu
[ ! -f "$INIR_TEST_MANAGER/no-ipc" ]
[ "$*" = 'msg -j outputs' ]
[ -S "$NIRI_SOCKET" ]
[ -S "$XDG_RUNTIME_DIR/$WAYLAND_DISPLAY" ]
case "$NIRI_SOCKET" in
"$XDG_RUNTIME_DIR/niri.$WAYLAND_DISPLAY."*.sock) printf '{}\n';;
*) exit 1;;
esac
`, 0700)
	write(t, filepath.Join(bin, "hyprctl"), "#!/bin/sh\nprintf '[]\\n'\n", 0700)
	return c, dir, raw
}

func TestNiriSessionRepair(t *testing.T) {
	c, dir, _ := niriFixture(t)
	mutations := filepath.Join(dir, "mutations")
	want(t, "check", checkStep(c, 12), StatusFixable)
	if _, err := os.Stat(mutations); !os.IsNotExist(err) {
		t.Fatal("check modified the manager")
	}
	if r := mendStep(c, 12); r.Status != StatusFixed {
		t.Fatalf("repair: %+v", r)
	}
	sock := filepath.Join(dir, "niri.wayland-1.123.sock")
	expected := "NIRI_SOCKET=" + sock + "\nWAYLAND_DISPLAY=wayland-1\n"
	data, err := os.ReadFile(mutations)
	if err != nil || string(data) != expected {
		t.Fatalf("mutations: %q (%v)", data, err)
	}
	if c.e.Getenv("NIRI_SOCKET") != sock || c.e.Getenv("WAYLAND_DISPLAY") != "wayland-1" {
		t.Fatal("later steps see stale session")
	}
	if r := mendStep(c, 12); r.Status != StatusPass {
		t.Fatalf("repeat: %+v", r)
	}
	data, _ = os.ReadFile(mutations)
	if string(data) != expected {
		t.Fatal("repeat modified the manager")
	}
}

func TestNiriSessionRepairGuards(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, string, session.Env)
		status  Status
	}{
		{"nested", func(t *testing.T, dir string, raw session.Env) {
			raw["XDG_CURRENT_DESKTOP"], raw["WAYLAND_DISPLAY"] = "niri", "wayland-2"
			raw["NIRI_SOCKET"] = filepath.Join(dir, "niri.wayland-2.456.sock")
			listenTestSocket(t, filepath.Join(dir, "wayland-2"))
			listenTestSocket(t, raw["NIRI_SOCKET"])
		}, StatusPass},
		{"hyprland", func(t *testing.T, dir string, raw session.Env) {
			raw["XDG_CURRENT_DESKTOP"], raw["HYPRLAND_INSTANCE_SIGNATURE"] = "Hyprland", "test"
		}, StatusPass},
		{"rin", func(t *testing.T, dir string, raw session.Env) {
			raw["RIN_SOCKET"] = filepath.Join(dir, "rin.sock")
		}, StatusFail},
		{"ambiguous", func(t *testing.T, dir string, raw session.Env) {
			listenTestSocket(t, filepath.Join(dir, "wayland-2"))
			listenTestSocket(t, filepath.Join(dir, "niri.wayland-2.123.sock"))
		}, StatusFail},
		{"different display", func(t *testing.T, dir string, raw session.Env) {
			raw["XDG_CURRENT_DESKTOP"], raw["WAYLAND_DISPLAY"] = "niri", "wayland-2"
		}, StatusFail},
		{"unresponsive IPC", func(t *testing.T, dir string, raw session.Env) {
			write(t, filepath.Join(dir, "no-ipc"), "", 0600)
		}, StatusFail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, dir, raw := niriFixture(t)
			tc.prepare(t, dir, raw)
			if r := mendStep(c, 12); r.Status != tc.status {
				t.Fatalf("result: %+v", r)
			}
			if _, err := os.Stat(filepath.Join(dir, "mutations")); !os.IsNotExist(err) {
				t.Fatal("unexpected manager mutation")
			}
		})
	}
}

func TestNiriSessionRepairPostconditions(t *testing.T) {
	t.Run("service changed", func(t *testing.T) {
		c, dir, _ := niriFixture(t)
		s := checkStep(c, 12)
		want(t, "check", s, StatusFixable)
		listenTestSocket(t, filepath.Join(dir, "niri.wayland-1.456.sock"))
		write(t, filepath.Join(dir, "pid"), "456\n", 0600)
		if err := s.lines[0].mend(); err == nil {
			t.Fatal("repaired a different service instance")
		}
		if _, err := os.Stat(filepath.Join(dir, "mutations")); !os.IsNotExist(err) {
			t.Fatal("unexpected manager mutation")
		}
	})
	t.Run("manager ignores write", func(t *testing.T) {
		c, dir, _ := niriFixture(t)
		write(t, filepath.Join(dir, "ignore-write"), "", 0600)
		if r := mendStep(c, 12); r.Status != StatusFail {
			t.Fatalf("unrepaired environment: %+v", r)
		}
	})
}
