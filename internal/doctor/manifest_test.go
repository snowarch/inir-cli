package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManifestRepair(t *testing.T) {
	e, c := fixture(t)
	path := filepath.Join(e.RuntimeDir, ".inir-manifest")
	helper := filepath.Join(e.RuntimeDir, "sdata/lib/runtime-payload.sh")
	entry := "shell.qml:" + strings.Repeat("a", 64) + "\n"
	write(t, helper, `runtime_payload() { [ "$1" = manifest ] && [ "$2" = --root ] && [ -f "$3/shell.qml" ] && printf '%s\n' 'shell.qml:`+strings.Repeat("a", 64)+`'; }`, 0o644)
	want(t, "missing", checkStep(c, 10), StatusFixable)
	if exists(path) {
		t.Fatal("check-only created manifest")
	}
	if r := mendStep(c, 10); r.Status != StatusFixed {
		t.Fatal(r)
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.HasPrefix(string(data), "# inir-manifest v2\n") || !strings.Contains(string(data), "# commit: unknown\n") || !strings.HasSuffix(string(data), entry) {
		t.Fatalf("invalid manifest: %s (%v)", data, err)
	}
	want(t, "repeated", checkStep(c, 10), StatusPass)
	if r := mendStep(c, 10); r.Status != StatusPass {
		t.Fatal(r)
	}
	again, _ := os.ReadFile(path)
	if string(again) != string(data) {
		t.Fatal("existing manifest rewritten")
	}
}

func TestManifestFailureAndNoOverwrite(t *testing.T) {
	for _, tc := range []struct {
		name, body string
	}{
		{"failed helper", "runtime_payload() { printf 'partial\\n'; return 1; }"},
		{"empty output", "runtime_payload() { :; }"},
		{"missing shell hash", "runtime_payload() { echo 'shell.qml:'; }"},
		{"concurrent publication", `runtime_payload() { printf 'existing\n' > "$3/.inir-manifest"; printf '%s\n' 'shell.qml:` + strings.Repeat("a", 64) + `'; }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, c := fixture(t)
			path := filepath.Join(e.RuntimeDir, ".inir-manifest")
			write(t, filepath.Join(e.RuntimeDir, "sdata/lib/runtime-payload.sh"), tc.body, 0o644)
			if r := mendStep(c, 10); r.Status != StatusFail {
				t.Fatal(r)
			}
			if tc.name == "concurrent publication" {
				data, _ := os.ReadFile(path)
				if string(data) != "existing\n" {
					t.Fatal("concurrent manifest overwritten")
				}
			} else if exists(path) {
				t.Fatal("failed repair published a manifest")
			}
			if leftovers, _ := filepath.Glob(path + ".*"); len(leftovers) != 0 {
				t.Fatal(leftovers)
			}
		})
	}
}

func TestManifestOwnership(t *testing.T) {
	e, c := fixture(t)
	path := filepath.Join(e.RuntimeDir, ".inir-manifest")
	external := filepath.Join(e.Home, "outside")
	write(t, external, "mine\n", 0o644)
	if err := os.Symlink(external, path); err != nil {
		t.Fatal(err)
	}
	want(t, "symlink", checkStep(c, 10), StatusFail)
	if r := mendStep(c, 10); r.Status != StatusFail {
		t.Fatal(r)
	}
	if b, _ := os.ReadFile(external); string(b) != "mine\n" {
		t.Fatal("external file changed")
	}
	write(t, filepath.Join(e.RuntimeDir, "version.json"), `{"version":"3.2.0","commit":"abc","installMode":"package-managed"}`, 0o644)
	want(t, "package-managed", checkStep(c, 10), StatusPass)
}
