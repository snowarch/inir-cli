package doctor

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func manifestPolicy(t *testing.T, root string) {
	t.Helper()
	write(t, filepath.Join(root, "sdata/runtime-root-files.txt"), "shell.qml\n", 0o644)
	write(t, filepath.Join(root, "sdata/runtime-payload-dirs.txt"), "modules\nservices\nsdata\n", 0o644)
	write(t, filepath.Join(root, "sdata/runtime-exclusions.json"), `{"excludedNames":[],"excludedNamePrefixes":[],"excludedNameSuffixes":[],"excludedPaths":[],"excludedDirectorySuffixes":{}}`, 0o644)
}

func TestManifestRepair(t *testing.T) {
	e, c := fixture(t)
	path := filepath.Join(e.RuntimeDir, ".inir-manifest")
	helper := filepath.Join(e.RuntimeDir, "sdata/lib/runtime-payload.sh")
	entry := fmt.Sprintf("shell.qml:%x\n", sha256.Sum256(nil))
	manifestPolicy(t, e.RuntimeDir)
	write(t, helper, "exit 99\n", 0o644)
	want(t, "missing", checkStep(c, 10), StatusFixable)
	if exists(path) {
		t.Fatal("check-only created manifest")
	}
	if r := mendStep(c, 10); r.Status != StatusFixed {
		t.Fatal(r)
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.HasPrefix(string(data), "# inir-manifest v2\n") || !strings.Contains(string(data), "# commit: unknown\n") || !strings.Contains(string(data), entry) {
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
	for _, kind := range []string{"missing policy", "invalid policy", "empty list", "unsafe link", "existing manifest"} {
		t.Run(kind, func(t *testing.T) {
			e, c := fixture(t)
			path := filepath.Join(e.RuntimeDir, ".inir-manifest")
			if kind != "missing policy" {
				manifestPolicy(t, e.RuntimeDir)
			}
			switch kind {
			case "invalid policy":
				write(t, filepath.Join(e.RuntimeDir, "sdata/runtime-exclusions.json"), "{}", 0o644)
			case "empty list":
				write(t, filepath.Join(e.RuntimeDir, "sdata/runtime-root-files.txt"), "", 0o644)
			case "unsafe link":
				if err := os.Symlink(e.Home, filepath.Join(e.RuntimeDir, "services/escape")); err != nil {
					t.Fatal(err)
				}
			case "existing manifest":
				write(t, path, "existing\n", 0o644)
			}
			if err := c.createManifest(e.RuntimeDir, realpath(e.RuntimeDir)); err == nil {
				t.Fatal("invalid repair succeeded")
			}
			if kind == "existing manifest" {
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

func TestManifestPreservesRegisteredPluginLinks(t *testing.T) {
	for _, kind := range []string{"registered", "unregistered", "foreign target", "invalid registry"} {
		t.Run(kind, func(t *testing.T) {
			e, c := fixture(t)
			manifestPolicy(t, e.RuntimeDir)
			plugin := filepath.Join(e.DataHome, "inir", "plugins", "sample")
			if kind == "foreign target" {
				plugin = filepath.Join(e.Home, "foreign")
			}
			write(t, filepath.Join(plugin, "Main.qml"), "plugin\n", 0o644)
			if err := os.Symlink(plugin, filepath.Join(e.RuntimeDir, "modules/sample")); err != nil {
				t.Fatal(err)
			}
			if kind != "unregistered" {
				registry := `{"schema":1,"items":{"sample":{"kind":"component","version":"1.0.0","provides":"modules/sample"}}}`
				if kind == "invalid registry" {
					registry = `{}`
				}
				write(t, filepath.Join(e.StateHome, "inir/hub/installed.json"), registry, 0o644)
			}
			err := c.createManifest(e.RuntimeDir, realpath(e.RuntimeDir))
			if kind == "registered" {
				if err != nil {
					t.Fatal(err)
				}
				data, _ := os.ReadFile(filepath.Join(e.RuntimeDir, ".inir-manifest"))
				if strings.Contains(string(data), "modules/sample") {
					t.Fatal("plugin became part of the base manifest")
				}
			} else if err == nil {
				t.Fatal("unknown plugin link accepted")
			}
			data, _ := os.ReadFile(filepath.Join(plugin, "Main.qml"))
			if string(data) != "plugin\n" {
				t.Fatal("plugin content changed")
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
