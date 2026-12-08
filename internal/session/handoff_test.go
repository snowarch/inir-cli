package session

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTurnstileHandoff(t *testing.T) {
	d := t.TempDir()
	prevRoot := root
	root = d
	defer func() { root = prevRoot }()
	run := filepath.Join(d, "run")
	if err := os.MkdirAll(run, 0700); err != nil {
		t.Fatal(err)
	}
	socket, err := net.Listen("unix", filepath.Join(run, "probe"))
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	bin := filepath.Join(d, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	publish := filepath.Join(bin, "turnstile-update-runit-env")
	if err := os.WriteFile(publish, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$PROBE/keys\"\nenv > \"$PROBE/published\"\nexit \"${PROBE_FAIL:-0}\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	sv := filepath.Join(bin, "sv")
	if err := os.WriteFile(sv, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" >> \"$PROBE/sv\"\ncase \"$3\" in status) if [ -e \"$PROBE/restarted\" ]; then echo 'run: fixture: (pid 222) 1s';else echo 'run: fixture: (pid 111) 1s';fi;; restart) touch \"$PROBE/restarted\";; esac\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("PROBE", d)
	e := NewEnv(os.Environ())
	e["HOME"] = d
	e["XDG_CONFIG_HOME"] = filepath.Join(d, "config")
	e["XDG_RUNTIME_DIR"] = run
	e["WAYLAND_DISPLAY"] = "probe"
	e["DBUS_SESSION_BUS_ADDRESS"] = "unix:path=" + run + "/bus"
	e["NIRI_SOCKET"] = filepath.Join(run, "niri.sock")
	e.Unset("UMBRIEL_SOCKET", "RIN_SOCKET", "HYPRLAND_INSTANCE_SIGNATURE")
	service := filepath.Join(e["XDG_CONFIG_HOME"], "service/inir")
	if err := os.MkdirAll(service, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(service, "run"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	down := filepath.Join(service, "down")
	if err := os.WriteFile(down, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := Handoff(e, "turnstile"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(d, "published"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"WAYLAND_DISPLAY=probe\n", "UMBRIEL_SOCKET=\n", "RIN_SOCKET=\n", "HYPRLAND_INSTANCE_SIGNATURE=\n"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("missing %q", want)
		}
	}
	if _, err := os.Stat(filepath.Join(d, "sv")); !os.IsNotExist(err) {
		t.Fatal("disabled service restarted")
	}
	if err := os.Remove(down); err != nil {
		t.Fatal(err)
	}
	e["PROBE_FAIL"] = "1"
	if err := Handoff(e, "turnstile"); err == nil {
		t.Fatal("failed environment publication accepted")
	}
	if _, err := os.Stat(filepath.Join(d, "sv")); !os.IsNotExist(err) {
		t.Fatal("failed publication restarted service")
	}
	e["PROBE_FAIL"] = "0"
	if err := Handoff(e, "turnstile"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(d, "restarted")); err != nil {
		t.Fatal(err)
	}
	e["WAYLAND_DISPLAY"] = "absent"
	if err := Handoff(e, "turnstile"); err == nil {
		t.Fatal("missing display accepted")
	}
}
