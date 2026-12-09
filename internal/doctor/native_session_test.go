package doctor

import (
	"os"
	"path/filepath"
	"testing"
)

func sessionManagerFixture(t *testing.T) (*checker, string) {
	t.Helper()
	e, c := fixture(t)
	yes := true
	c.usableUserSystemd = &yes
	c.procs = func() []process { return nil }
	dir := filepath.Join(e.Home, "manager")
	bin := filepath.Join(dir, "bin")
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("INIR_TEST_MANAGER", dir)
	e.Getenv = func(key string) string {
		return map[string]string{"WAYLAND_DISPLAY": "wayland-test", "XDG_CURRENT_DESKTOP": "niri"}[key]
	}
	write(t, filepath.Join(dir, "environment"), "", 0600)
	write(t, filepath.Join(bin, "systemctl"), `#!/bin/sh
set -eu
d="$INIR_TEST_MANAGER"
case "$1:$2" in
--user:show-environment)
  [ ! -f "$d/query-fail" ] || exit 45
  cat "$d/environment";;
--user:list-units) [ ! -f "$d/query-fail" ] || exit 45;;
--user:show) printf 'LoadState=loaded\nActiveState=inactive\n';;
--user:set-environment)
  shift 2
  printf '%s\n' "$@" >> "$d/mutations"
  [ ! -f "$d/ignored" ] || exit 0
  printf '%s\n' "$@" > "$d/environment";;
--user:enable|--user:restart|--user:reset-failed)
  printf '%s\n' "$*" >> "$d/mutations"
  [ ! -f "$d/control-fail" ] || exit 49
  [ ! -f "$d/ignored" ] || exit 0
  touch "$d/active";;
--user:is-active) [ -f "$d/active" ];;
*) exit 1;;
esac
`, 0700)
	write(t, filepath.Join(bin, "dbus-update-activation-environment"), "#!/bin/sh\n[ ! -f \"$INIR_TEST_MANAGER/dbus-fail\" ]\n", 0700)
	return c, dir
}

func TestSessionEnvironmentPostconditions(t *testing.T) {
	for _, mode := range []string{"success", "ignored", "dbus-fail", "concurrent", "foreign", "query-fail"} {
		t.Run(mode, func(t *testing.T) {
			c, dir := sessionManagerFixture(t)
			if mode == "foreign" {
				write(t, filepath.Join(dir, "environment"), "WAYLAND_DISPLAY=wayland-other\n", 0600)
			}
			if mode == "query-fail" {
				write(t, filepath.Join(dir, mode), "", 0600)
			}
			s := &step{}
			c.sessionEnvironment(s)
			if exists(filepath.Join(dir, "mutations")) {
				t.Fatal("check changed services")
			}
			if mode == "foreign" {
				if len(s.lines) != 1 || s.lines[0].Level != LevelWarn || s.lines[0].mend != nil {
					t.Fatal("foreign session offered a repair")
				}
				return
			}
			if mode == "query-fail" {
				want(t, "query failure", s, StatusFail)
				return
			}
			want(t, "missing environment", s, StatusFixable)
			if mode == "concurrent" {
				write(t, filepath.Join(dir, "environment"), "WAYLAND_DISPLAY=changed\n", 0600)
			} else if mode != "success" {
				write(t, filepath.Join(dir, mode), "", 0600)
			}
			err := s.lines[0].mend()
			if mode != "success" {
				if err == nil {
					t.Fatal("reported an ineffective repair as successful")
				}
				if mode == "concurrent" && exists(filepath.Join(dir, "mutations")) {
					t.Fatal("overwrote concurrent session")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			s = &step{}
			c.sessionEnvironment(s)
			if len(s.lines) != 0 {
				t.Fatalf("repeat: %+v", s.lines)
			}
		})
	}
}

func TestSessionQueriesAndServiceRepairs(t *testing.T) {
	c, dir := sessionManagerFixture(t)
	write(t, filepath.Join(dir, "query-fail"), "", 0600)
	want(t, "failed query", checkStep(c, 26), StatusFail)
	if exists(filepath.Join(dir, "mutations")) {
		t.Fatal("check modified services")
	}
	if err := os.Remove(filepath.Join(dir, "query-fail")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "ignored"), "", 0600)
	s := &step{}
	c.soundServer(s)
	want(t, "sound", s, StatusFixable)
	if err := s.lines[0].mend(); err == nil {
		t.Fatal("accepted successful enable with no active services")
	}
	if err := restartUnit("xdg-document-portal.service"); err == nil {
		t.Fatal("accepted service that stopped again")
	}
	if err := os.Remove(filepath.Join(dir, "ignored")); err != nil {
		t.Fatal(err)
	}
	if err := restartUnit("xdg-document-portal.service"); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "control-fail"), "", 0600)
	if err := restartUnit("xdg-document-portal.service"); err == nil {
		t.Fatal("ignored failed service control")
	}
}
