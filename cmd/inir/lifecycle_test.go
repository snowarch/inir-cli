package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/snowarch/inir-cli/internal/session"
)

func TestLifecycleFlags(t *testing.T) {
	for _, tc := range []struct {
		verb                  string
		args                  []string
		ok, foreground, quiet bool
		dir                   string
	}{
		{"run", nil, true, true, false, ""},
		{"run", []string{"--daemon", "-c", "/tmp/c"}, true, false, false, "/tmp/c"},
		{"run", []string{"--debug", "--daemon", "-c", "/tmp/c"}, true, true, false, "/tmp/c"},
		{"stop", []string{"--debug"}, false, false, false, ""},
		{"restart", []string{"-q", "--config", "/tmp/c"}, true, false, true, "/tmp/c"},
		{"stop", []string{"--daemon"}, false, false, false, ""},
		{"start", []string{"-c"}, false, false, false, ""},
		{"run", []string{"--session"}, false, true, false, ""},
	} {
		got, ok := parseLifecycle(tc.verb, tc.args)
		if ok != tc.ok || (ok && (got.foreground != tc.foreground || got.quiet != tc.quiet || got.dir != tc.dir)) {
			t.Fatalf("%s %v: %+v %v", tc.verb, tc.args, got, ok)
		}
	}
}
func TestLifecycleExplicitPayload(t *testing.T) {
	d := t.TempDir()
	for _, name := range []string{"one", "two"} {
		dir := filepath.Join(d, name)
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "shell.qml"), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	one, two := filepath.Join(d, "one"), filepath.Join(d, "two")
	if got, err := lifecycleDir(two, "wayland-99", []string{one}); err != nil || got != two {
		t.Fatalf("%s %v", got, err)
	}
	if _, err := lifecycleDir(filepath.Join(d, "missing"), "wayland-99", []string{one}); err == nil {
		t.Fatal("invalid explicit payload silently redirected")
	}
	if got, err := lifecycleDir("", "wayland-99", []string{one, two}); err != nil || got != one {
		t.Fatalf("%s %v", got, err)
	}
}
func TestServiceWanted(t *testing.T) {
	if serviceWanted(map[string]string{"WantedBy": "graphical-session.target default.target"}) {
		t.Fatal("legacy desktop-wide wiring")
	}
	if !serviceWanted(map[string]string{"WantedBy": "default.target niri.service"}) {
		t.Fatal("missed managed compositor")
	}
}

func TestRunitSessionIdentity(t *testing.T) {
	e := session.Env{"XDG_RUNTIME_DIR": "/tmp/runtime-a", "WAYLAND_DISPLAY": "wayland-1", "XDG_CURRENT_DESKTOP": "niri", "NIRI_SOCKET": "/tmp/niri-a"}
	for _, tc := range []struct{ key, value string }{{"XDG_RUNTIME_DIR", "/tmp/runtime-b"}, {"WAYLAND_DISPLAY", "wayland-2"}, {"XDG_CURRENT_DESKTOP", "jay"}, {"NIRI_SOCKET", "/tmp/niri-b"}} {
		m := session.NewEnv(e.List())
		m[tc.key] = tc.value
		if runitSameSession(e, m) {
			t.Errorf("accepted mismatched %s", tc.key)
		}
	}
	if !runitSameSession(e, session.NewEnv(e.List())) {
		t.Fatal("rejected same session")
	}
}
