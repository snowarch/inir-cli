package payload

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func maintenanceFixture(t *testing.T) (*Tree, string, string) {
	t.Helper()
	tree, src := fixture(t)
	dest := filepath.Join(filepath.Dir(src), "installed")
	if err := os.MkdirAll(dest, 0755); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(dest, ".inir-manifest")
	if err := tree.WriteInstalledManifest(context.Background(), manifest); err != nil {
		t.Fatal(err)
	}
	return tree, dest, manifest
}

func TestNativeManifestAndOrphans(t *testing.T) {
	ctx := context.Background()
	tree, dest, manifest := maintenanceFixture(t)
	before, _ := os.Stat(manifest)
	want, _ := os.ReadFile(manifest)
	if err := tree.WriteInstalledManifest(ctx, manifest); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(manifest)
	if !sameEntry(before, after) {
		t.Fatal("unchanged manifest rewritten")
	}
	body, err := tree.Manifest(ctx, nil)
	if err != nil || !bytes.HasSuffix(want, body) {
		t.Fatalf("manifest parity: %v", err)
	}
	for _, name := range []string{"Obsolete.qml", "scripts/source-only.sh", "scripts/old/sub/file.sh"} {
		put(t, dest, name, "obsolete")
	}
	for _, name := range []string{"shell.qml", "scripts/run.sh", "modules/AGENTS.md", "assets/optional/item.txt", "assets/packs/image.png", "scripts/__pycache__/keep.pyc", "personal.txt"} {
		put(t, dest, name, "keep")
	}
	personal := filepath.Join(filepath.Dir(dest), "personal")
	put(t, personal, "private.qml", "personal")
	if err := os.Symlink(personal, filepath.Join(dest, "modules/plugin")); err != nil {
		t.Fatal(err)
	}
	var list bytes.Buffer
	if err := tree.MaintainOrphans(ctx, dest, manifest, false, &list); err != nil {
		t.Fatal(err)
	}
	if list.String() != "Obsolete.qml\nscripts/old/sub/file.sh\nscripts/source-only.sh\n" {
		t.Fatalf("orphans: %q", list.String())
	}
	for _, name := range strings.Fields(list.String()) {
		if _, err := os.Stat(filepath.Join(dest, name)); err != nil {
			t.Fatal(err)
		}
	}
	var removed bytes.Buffer
	if err := tree.MaintainOrphans(ctx, dest, manifest, true, &removed); err != nil {
		t.Fatal(err)
	}
	if removed.String() != list.String() {
		t.Fatalf("clean differed from dry run: %s", removed.String())
	}
	for _, name := range strings.Fields(removed.String()) {
		if _, err := os.Stat(filepath.Join(dest, name)); !os.IsNotExist(err) {
			t.Fatalf("obsolete file retained: %s", name)
		}
	}
	for _, name := range []string{"shell.qml", "scripts/run.sh", "modules/AGENTS.md", "assets/optional/item.txt", "assets/packs/image.png", "scripts/__pycache__/keep.pyc", "personal.txt", "modules/plugin/private.qml"} {
		if _, err := os.Stat(filepath.Join(dest, name)); err != nil {
			t.Fatalf("removed non-orphan: %s", name)
		}
	}
	if _, err := os.Stat(filepath.Join(dest, "scripts/old")); !os.IsNotExist(err) {
		t.Fatal("empty retired directory retained")
	}
	if err := tree.MaintainOrphans(ctx, dest, manifest, true, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestManifestRefusesUnsafeMaintenance(t *testing.T) {
	ctx := context.Background()
	for _, scenario := range []string{"partial", "duplicate", "symlink", "source-change", "linked-target"} {
		t.Run(scenario, func(t *testing.T) {
			tree, dest, manifest := maintenanceFixture(t)
			put(t, dest, "Obsolete.qml", "preserve on refusal")
			switch scenario {
			case "partial":
				put(t, dest, ".inir-manifest", "shell.qml:\n")
			case "duplicate":
				f, err := os.OpenFile(manifest, os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.WriteString("shell.qml:\n"); err != nil {
					t.Fatal(err)
				}
				f.Close()
			case "symlink":
				personal := filepath.Join(filepath.Dir(dest), "personal")
				put(t, filepath.Dir(dest), "personal", "do not overwrite")
				if err := os.Remove(manifest); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(personal, manifest); err != nil {
					t.Fatal(err)
				}
				if err := tree.WriteInstalledManifest(ctx, manifest); err == nil {
					t.Fatal("symlink manifest accepted")
				}
				if got, _ := os.ReadFile(personal); string(got) != "do not overwrite" {
					t.Fatal("personal target overwritten")
				}
			case "source-change":
				put(t, tree.name, "New.qml", "new")
			case "linked-target":
				real := dest + ".real"
				if err := os.Rename(dest, real); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(real, dest); err != nil {
					t.Fatal(err)
				}
			}
			if err := tree.MaintainOrphans(ctx, dest, manifest, true, io.Discard); err == nil {
				t.Fatal("unsafe maintenance accepted")
			}
			if got, _ := os.ReadFile(filepath.Join(dest, "Obsolete.qml")); string(got) != "preserve on refusal" {
				t.Fatal("removed data before validation")
			}
		})
	}
}

func TestManifestReplacementRefusesConcurrentWrite(t *testing.T) {
	_, dest, manifest := maintenanceFixture(t)
	root, err := os.OpenRoot(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := publishManifest(root, ".inir-manifest", "abcdef1", []byte("shell.qml:\n"), true, func() error {
		put(t, dest, ".inir-manifest", "concurrent write\n")
		return nil
	}); err == nil {
		t.Fatal("concurrent replacement accepted")
	}
	if got, _ := os.ReadFile(manifest); string(got) != "concurrent write\n" {
		t.Fatal("concurrent record overwritten")
	}
	if temp, _ := filepath.Glob(filepath.Join(dest, ".inir-manifest.*")); len(temp) != 0 {
		t.Fatal(temp)
	}
}

func TestReconcileSharesSourceGeneration(t *testing.T) {
	ctx := context.Background()
	tree, dest, manifest := maintenanceFixture(t)
	put(t, tree.name, "New.qml", "new")
	put(t, dest, "Obsolete.qml", "obsolete")
	var removed bytes.Buffer
	if err := tree.ReconcileInstalled(ctx, dest, &removed); err != nil {
		t.Fatal(err)
	}
	if removed.String() != "Obsolete.qml\n" {
		t.Fatal(removed.String())
	}
	if data, err := os.ReadFile(manifest); err != nil || !bytes.Contains(data, []byte("New.qml:")) {
		t.Fatalf("new generation not recorded: %v", err)
	}
	if err := tree.MaintainOrphans(ctx, dest, manifest, false, io.Discard); err != nil {
		t.Fatal(err)
	}
}
