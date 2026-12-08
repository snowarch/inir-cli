package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func runitFixture(t *testing.T) Runit {
	t.Helper()
	d := t.TempDir()
	r := Runit{Dir: filepath.Join(d, "service", "inir"), Launcher: filepath.Join(d, "bin", "inir")}
	unitWrite(t, r.Launcher, "#!/bin/sh\nexec sleep 600\n")
	unitWrite(t, filepath.Join(r.Dir, "run"), "#!/bin/sh\nexec '"+r.Launcher+"' run --session\n")
	for _, p := range []string{r.Launcher, filepath.Join(r.Dir, "run")} {
		if err := os.Chmod(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func TestRunitOwnership(t *testing.T) {
	r := runitFixture(t)
	if err := r.ownedRun(); err != nil {
		t.Fatal(err)
	}
	unitWrite(t, filepath.Join(r.Dir, "run"), "#!/bin/sh\nexec custom\n")
	if _, err := r.Remove(); err == nil {
		t.Fatal("modified service removed")
	}
	if _, err := os.Stat(r.Dir); err != nil {
		t.Fatal(err)
	}
	r.Dir = filepath.Join(filepath.Dir(r.Dir), "missing")
	if archive, err := r.Remove(); err != nil || archive != "" {
		t.Fatalf("missing removal: %q, %v", archive, err)
	}
}

func TestRunitFailedControl(t *testing.T) {
	r := runitFixture(t)
	bin := filepath.Join(t.TempDir(), "bin")
	sv := filepath.Join(bin, "sv")
	unitWrite(t, sv, "#!/bin/sh\ncase \"$3\" in status) printf 'run: service: (pid 123) 1s\\n';; *) exit 1;; esac\n")
	if err := os.Chmod(sv, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if err := r.SetEnabled(false); err == nil {
		t.Fatal("failed stop reported success")
	}
	if _, err := os.Lstat(filepath.Join(r.Dir, "down")); !os.IsNotExist(err) {
		t.Fatal("failed disable left marker")
	}
	unitWrite(t, filepath.Join(r.Dir, "down"), "personal")
	if err := r.SetEnabled(true); err == nil || !strings.Contains(err.Error(), "personal down marker") {
		t.Fatalf("personal marker: %v", err)
	}
	if got := unitRead(t, filepath.Join(r.Dir, "down")); got != "personal" {
		t.Fatal("personal marker lost")
	}
}

// A real supervisor, not mocked sv output. Run with runsvdir/runsv/sv in PATH.
func TestRunitSupervisor(t *testing.T) {
	for _, name := range []string{"sv", "runsv", "runsvdir"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s unavailable", name)
		}
	}
	r := runitFixture(t)
	parent := filepath.Dir(r.Dir)
	t.Setenv("WAYLAND_DISPLAY", "wayland-runit-fixture")
	t.Setenv("XDG_CURRENT_DESKTOP", "niri")
	t.Setenv("INIR_RUNTIME_DIR", parent)
	unitWrite(t, filepath.Join(r.Dir, "personal.conf"), "preserve me")
	start := func() *exec.Cmd {
		cmd := exec.Command("runsvdir", parent)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Signal(syscall.SIGHUP); _, _ = cmd.Process.Wait() })
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
			if _, err := r.Status(); err == nil {
				return cmd
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("supervisor unavailable")
		return nil
	}
	stop := func(cmd *exec.Cmd) {
		if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		_ = cmd.Wait()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
			if _, err := r.Status(); err != nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("supervisor still present")
	}
	t.Setenv("INIR_RUNIT_TEST_SESSION", "original")
	cmd := start()
	env, err := r.Environment()
	if err != nil || env.Get("INIR_RUNIT_TEST_SESSION") != "original" {
		t.Fatalf("supervisor env: %v %v", env.Get("INIR_RUNIT_TEST_SESSION"), err)
	}
	t.Setenv("INIR_RUNIT_TEST_SESSION", "caller")
	env, err = r.Environment()
	if err != nil || env.Get("INIR_RUNIT_TEST_SESSION") != "original" {
		t.Fatalf("caller environment substituted: %v %v", env.Get("INIR_RUNIT_TEST_SESSION"), err)
	}
	if _, err := r.Control("start"); err != nil {
		t.Fatal(err)
	}
	pid, err := r.MainPID()
	if err != nil || pid <= 0 {
		t.Fatalf("start: %d %v", pid, err)
	}
	if _, err := r.Control("restart"); err != nil {
		t.Fatal(err)
	}
	newPID, err := r.MainPID()
	if err != nil || newPID <= 0 || newPID == pid {
		t.Fatalf("restart: %d -> %d %v", pid, newPID, err)
	}
	if err := r.SetEnabled(false); err != nil {
		t.Fatal(err)
	}
	if pid, err := r.MainPID(); err != nil || pid != 0 {
		t.Fatalf("disable: %d %v", pid, err)
	}
	env, err = r.Environment()
	if err != nil || env.Get("INIR_RUNIT_TEST_SESSION") != "original" {
		t.Fatalf("stopped child env: %v %v", env.Get("INIR_RUNIT_TEST_SESSION"), err)
	}
	stop(cmd)
	if _, err := r.Environment(); err == nil {
		t.Fatal("absent supervisor accepted")
	}
	cmd = start()
	if pid, err := r.MainPID(); err != nil || pid != 0 {
		t.Fatalf("disabled service started after supervisor restart: %d %v", pid, err)
	}
	if err := r.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if pid, err := r.MainPID(); err != nil || pid <= 0 {
		t.Fatalf("enable: %d %v", pid, err)
	}
	archive, err := r.Remove()
	if err != nil {
		t.Fatal(err)
	}
	if got := unitRead(t, filepath.Join(archive, "personal.conf")); got != "preserve me" {
		t.Fatal("personal file lost")
	}
	if _, err := os.Stat(r.Dir); !os.IsNotExist(err) {
		t.Fatal("service still visible to runsvdir")
	}
	if archive2, err := r.Remove(); err != nil || archive2 != "" {
		t.Fatalf("second removal: %s %v", archive2, err)
	}
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
}

func TestRunitStatusPID(t *testing.T) {
	for _, tc := range []struct {
		status string
		want   int
		bad    bool
	}{
		{"run: /tmp/inir: (pid 101) 1s; run: log: (pid 202) 2s", 101, false},
		{"down: /tmp/inir: 1s; run: log: (pid 202) 2s", 0, false},
		{"finish: /tmp/inir: (pid 101) 1s", 0, true},
		{"run: /tmp/inir: unknown; run: log: (pid 202) 2s", 0, true},
	} {
		got, err := runitStatusPID(tc.status)
		if got != tc.want || (err != nil) != tc.bad {
			t.Errorf("%q: %d %v", tc.status, got, err)
		}
	}
}

func TestRunitTurnstileEnvironment(t *testing.T) {
	for _, name := range []string{"sv", "runsvdir", "runsv", "chpst"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s unavailable", name)
		}
	}
	r := runitFixture(t)
	dir := t.TempDir()
	t.Setenv("TURNSTILE_ENV_DIR", dir)
	t.Setenv("WAYLAND_DISPLAY", "stale")
	unitWrite(t, filepath.Join(dir, "WAYLAND_DISPLAY"), "wayland-probe\n")
	unitWrite(t, filepath.Join(r.Dir, "run"), "#!/bin/sh\nexec chpst -e \"$TURNSTILE_ENV_DIR\" /usr/bin/env QS_DISABLE_POLKIT=1 '"+r.Launcher+"' run --session\n")
	cmd := exec.Command("runsvdir", filepath.Dir(r.Dir))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Signal(syscall.SIGHUP); _ = cmd.Wait() }()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if _, err := r.Status(); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer r.Control("stop")
	env, err := r.Environment()
	if err != nil || env.Get("WAYLAND_DISPLAY") != "wayland-probe" {
		t.Fatalf("envdir: %q %v", env.Get("WAYLAND_DISPLAY"), err)
	}
	unitWrite(t, filepath.Join(dir, "WAYLAND_DISPLAY"), "wayland-new\n")
	env, err = r.Environment()
	if err != nil || env.Get("WAYLAND_DISPLAY") != "wayland-new" {
		t.Fatalf("updated envdir: %q %v", env.Get("WAYLAND_DISPLAY"), err)
	}
}
