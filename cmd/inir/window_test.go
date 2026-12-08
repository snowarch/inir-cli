package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

func TestWindowReservation(t *testing.T) {
	run := t.TempDir()
	lock, err := windowLock(run, "/payload/settings.qml", "wayland-1")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if other, err := windowLock(run, "/payload/settings.qml", "wayland-1"); !errors.Is(err, syscall.EWOULDBLOCK) {
		if other != nil {
			other.Close()
		}
		t.Fatalf("duplicate lock: %v", err)
	}
	for _, pair := range [][2]string{{"/payload/settings.qml", "wayland-2"}, {"/other/settings.qml", "wayland-1"}} {
		other, err := windowLock(run, pair[0], pair[1])
		if err != nil {
			t.Fatal(err)
		}
		other.Close()
	}
	if busy, err := windowPending(lock); busy || err != nil {
		t.Fatalf("initial reservation: %v %v", busy, err)
	}
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	if err := reserveWindow(lock, cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	lock.Close()
	lock, err = windowLock(run, "/payload/settings.qml", "wayland-1")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if busy, err := windowPending(lock); !busy || err != nil {
		t.Fatalf("lost reservation: %v %v", busy, err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if busy, err := windowPending(lock); busy || err != nil {
		t.Fatalf("stale reservation: %v %v", busy, err)
	}
	if err := lock.Truncate(0); err != nil {
		t.Fatal(err)
	}
	if _, err := lock.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := lock.WriteString("1 invalid-start-time\n"); err != nil {
		t.Fatal(err)
	}
	if busy, err := windowPending(lock); busy || err != nil {
		t.Fatalf("reused pid: %v %v", busy, err)
	}
}

func TestShellLinksDoNotRetargetEachOther(t *testing.T) {
	run := t.TempDir()
	a := filepath.Join(run, "runtime-a", "qs")
	b := filepath.Join(run, "runtime-b", "qs")
	for _, p := range []string{a, b} {
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0700); err != nil {
			t.Fatal(err)
		}
	}
	first := shellExecBin(a, run)
	second := shellExecBin(b, run)
	if first == second {
		t.Fatal("runtime launch links collide")
	}
	for _, pair := range [][2]string{{first, a}, {second, b}} {
		if got, err := os.Readlink(pair[0]); err != nil || got != pair[1] {
			t.Fatalf("%s %v", got, err)
		}
	}
}
