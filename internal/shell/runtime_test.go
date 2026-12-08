package shell

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLaunchRuntimeHonorsNextRuntime(t *testing.T) {
	d := t.TempDir()
	pinned := filepath.Join(d, "inir/runtime/current/bin/qs")
	if err := os.MkdirAll(filepath.Dir(pinned), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pinned, nil, 0755); err != nil {
		t.Fatal(err)
	}
	override := filepath.Join(d, "candidate")
	if err := os.WriteFile(override, nil, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("INIR_QS_BIN", override)
	lookup := func(string) string { return "/usr/bin/qs" }
	if got := LaunchRuntime(d, lookup); got != override {
		t.Fatal(got)
	}
	t.Setenv("INIR_QS_BIN", "")
	if got := LaunchRuntime(d, lookup); got != pinned {
		t.Fatal(got)
	}
}
