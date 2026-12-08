package shell

import (
	"crypto/md5"
	"encoding/hex"
	"github.com/snowarch/inir-cli/internal/testutil"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// layout writes Quickshell's runtime index for one instance "abc" of the QML file at path and returns the by-pid dir.
func layout(t *testing.T, path string) string {
	t.Helper()
	runtime := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	qs := filepath.Join(runtime, "quickshell")
	sum := md5.Sum([]byte(path))
	for _, d := range []string{"by-shell/w", "by-id/abc", "by-path", "by-pid"} {
		if err := os.MkdirAll(filepath.Join(qs, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link(t, filepath.Join(qs, "by-id", "abc"), filepath.Join(qs, "by-shell", "w", "abc"))
	link(t, filepath.Join(qs, "by-shell", "w"), filepath.Join(qs, "by-path", hex.EncodeToString(sum[:])))
	return filepath.Join(qs, "by-pid")
}

func link(t *testing.T, target, at string) {
	t.Helper()
	if err := os.Symlink(target, at); err != nil {
		t.Fatal(err)
	}
}

func TestQSFixtureChild(t *testing.T) { testutil.QSChild(t) }

func fakeQS(t *testing.T, byPid, path, id string) int {
	instance := filepath.Join(filepath.Dir(byPid), "by-id", id)
	pid := testutil.StartQS(t, instance, path, os.Getenv("WAYLAND_DISPLAY"))
	link(t, instance, filepath.Join(byPid, strconv.Itoa(pid)))
	return pid
}

func TestInstancesFindsALiveWindowByItsPath(t *testing.T) {
	byPid := layout(t, "/shell/settings.qml")
	pid := fakeQS(t, byPid, "/shell/settings.qml", "abc")
	if got := Instances("/shell/settings.qml"); len(got) != 1 || got[0] != pid {
		t.Fatalf("got %v, want [%d]", got, pid)
	}
	if got := Instances("/shell/shell.qml"); len(got) != 0 {
		t.Fatalf("another path counted: %v", got)
	}
}

func TestInstancesSkipsAPidThatIsNoQS(t *testing.T) {
	byPid := layout(t, "/shell/settings.qml")
	// This test's own pid is alive but runs no qs: a link left by a dead window whose pid went to another program.
	link(t, filepath.Join(filepath.Dir(byPid), "by-id", "abc"), filepath.Join(byPid, strconv.Itoa(os.Getpid())))
	if got := Instances("/shell/settings.qml"); len(got) != 0 {
		t.Fatalf("a process that is not qs counted: %v", got)
	}
}

func TestEnvironReadsTheStartEnvironment(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	cmd.Env = []string{"A=1", "B=two=2"}
	if err := cmd.Start(); err != nil {
		t.Skip("no sleep")
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	// Read before the child's exec, the environment is still empty.
	var env []string
	var err error
	for i := 0; i < 100 && len(env) == 0; i++ {
		time.Sleep(10 * time.Millisecond)
		if env, err = Environ(cmd.Process.Pid); err != nil {
			t.Fatal(err)
		}
	}
	if len(env) != 2 || env[0] != "A=1" || env[1] != "B=two=2" {
		t.Fatalf("got %q", env)
	}
}

func TestDisplayInstancesDoesNotCrossSessions(t *testing.T) {
	byPid := layout(t, "/shell/shell.qml")
	t.Setenv("WAYLAND_DISPLAY", "wayland-1.jay")
	pid := fakeQS(t, byPid, "/shell/shell.qml", "abc")
	if got := DisplayInstances("/shell/shell.qml", "wayland-1.jay"); len(got) != 1 || got[0] != pid {
		t.Fatalf("got %v", got)
	}
	if got := DisplayInstances("/shell/shell.qml", "wayland-1"); len(got) != 0 {
		t.Fatalf("cross-session match: %v", got)
	}
}

func TestRunningOnDisplayNeedsMatchingLiveIPC(t *testing.T) {
	dir := t.TempDir()
	byPid := layout(t, filepath.Join(dir, "shell.qml"))
	t.Setenv("WAYLAND_DISPLAY", "wayland-1.jay")
	_ = fakeQS(t, byPid, filepath.Join(dir, "shell.qml"), "abc")
	instance := filepath.Join(filepath.Dir(byPid), "by-id", "abc")
	if RunningOnDisplay(dir, "wayland-1.jay") {
		t.Fatal("process without listening IPC counted")
	}
	l, err := net.Listen("unix", filepath.Join(instance, "ipc.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if !RunningOnDisplay(dir, "wayland-1.jay") || RunningOnDisplay(dir, "wayland-1") {
		t.Fatal("wrong display scope")
	}
	l.Close()
	if RunningOnDisplay(dir, "wayland-1.jay") {
		t.Fatal("closed IPC counted")
	}
}

func TestStopDisplayLeavesForeignInstance(t *testing.T) {
	path := "/shell/shell.qml"
	byPid := layout(t, path)
	t.Setenv("WAYLAND_DISPLAY", "wayland-1")
	first := fakeQS(t, byPid, path, "abc")
	t.Setenv("WAYLAND_DISPLAY", "wayland-2")
	second := fakeQS(t, byPid, path, "def")
	_ = first
	if err := StopDisplay(path, "wayland-1"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100 && len(DisplayInstances(path, "wayland-1")) > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if len(DisplayInstances(path, "wayland-1")) != 0 {
		t.Fatal("target instance still alive")
	}
	if got := DisplayInstances(path, "wayland-2"); len(got) != 1 || got[0] != second {
		t.Fatalf("foreign instance changed: %v", got)
	}
	if err := StopDisplay(path, ""); err == nil {
		t.Fatal("accepted empty display")
	}
}

func TestInstancesRejectsSameShellIDDifferentPayload(t *testing.T) {
	path := "/shell/shell.qml"
	byPid := layout(t, path)
	t.Setenv("WAYLAND_DISPLAY", "wayland-1")
	good := fakeQS(t, byPid, path, "abc")
	foreign := fakeQS(t, byPid, "/other/shell.qml", "def")
	link(t, filepath.Join(filepath.Dir(byPid), "by-id", "def"), filepath.Join(filepath.Dir(byPid), "by-shell", "w", "def"))
	if got := Instances(path); len(got) != 1 || got[0] != good {
		t.Fatalf("cross-payload match: %v", got)
	}
	if err := StopDisplay(path, "wayland-1"); err != nil {
		t.Fatal(err)
	}
	if got := Instances("/other/shell.qml"); len(got) != 1 || got[0] != foreign {
		t.Fatalf("foreign payload was affected: %v", got)
	}
}

func TestInstancesRejectsStalePIDLink(t *testing.T) {
	path := "/shell/shell.qml"
	byPid := layout(t, path)
	t.Setenv("WAYLAND_DISPLAY", "wayland-1")
	real := fakeQS(t, byPid, path, "abc")
	foreign := fakeQS(t, byPid, "/foreign/shell.qml", "def")
	// A stale by-pid entry points a different live process at the old lock.
	stale := filepath.Join(byPid, strconv.Itoa(foreign))
	if err := os.Remove(stale); err != nil {
		t.Fatal(err)
	}
	link(t, filepath.Join(filepath.Dir(byPid), "by-id", "abc"), stale)
	if got := Instances(path); len(got) != 1 || got[0] != real {
		t.Fatalf("stale PID accepted: %v", got)
	}
}

func TestDisplayInstancesUsesLockedRuntimeDisplay(t *testing.T) {
	path := "/shell/shell.qml"
	byPid := layout(t, path)
	t.Setenv("WAYLAND_DISPLAY", "foreign")
	t.Setenv("INIR_TEST_QS_DISPLAY", "wayland-1")
	t.Setenv("INIR_TEST_QS_NO_PROC_ENV", "1")
	pid := fakeQS(t, byPid, path, "abc")
	if got := DisplayInstances(path, "wayland-1"); len(got) != 1 || got[0] != pid {
		t.Fatalf("locked display not recognized: %v", got)
	}
	if got := DisplayInstances(path, "foreign"); len(got) != 0 {
		t.Fatalf("environment overrode locked display: %v", got)
	}
	if err := StopDisplay(path, "wayland-1"); err != nil {
		t.Fatal(err)
	}
}
