package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestStoppedServiceLogUsesInstalledPayload(t *testing.T) {
	d := t.TempDir()
	payload := filepath.Join(d, "payload")
	if err := os.MkdirAll(payload, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payload, "shell.qml"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(d, "runtime-link")
	if err := os.Symlink(payload, alias); err != nil {
		t.Fatal(err)
	}
	qs := filepath.Join(d, "qs")
	if err := os.WriteFile(qs, nil, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("INIR_QS_BIN", qs)
	t.Setenv("XDG_RUNTIME_DIR", d)
	name, args, env, err := fullServiceLog(0, []string{"", filepath.Join(d, "missing"), alias}, d)
	if err != nil || name != qs || env != nil || !slices.Equal(args, []string{"log", "--path", payload, "--rules", "*=true"}) {
		t.Fatalf("%s %v %v %v", name, args, env, err)
	}
	if _, _, _, err := fullServiceLog(12345, []string{alias}, d); err == nil {
		t.Fatal("unowned PID accepted")
	}
	if _, _, _, err := fullServiceLog(0, []string{filepath.Join(d, "missing")}, d); err == nil {
		t.Fatal("missing payload accepted")
	}
}

// Invalid flags must never reach the legacy destructive service command.
func TestServiceRejectsUnexpectedArguments(t *testing.T) {
	for _, action := range []string{"install", "enable", "disable", "start", "stop", "restart", "uninstall", "remove"} {
		if code, handled := runService([]string{action, "--dry-run"}); !handled || code == 0 {
			t.Fatalf("%s: %d %v", action, code, handled)
		}
	}
}
