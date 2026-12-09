package installer

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func snapshotWrite(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func snapshotFixture(t *testing.T) snapshotOptions {
	t.Helper()
	if _, err := exec.LookPath("rsync"); err != nil {
		t.Skip("rsync unavailable")
	}
	base := t.TempDir()
	o := snapshotOptions{Dir: filepath.Join(base, "snapshots"), ConfigHome: filepath.Join(base, "config"),
		StateHome: filepath.Join(base, "state"), DataHome: filepath.Join(base, "data"),
		Pins: filepath.Join(base, "pins.json"), CLI: filepath.Join(base, "previous-cli"),
		Keep: 2, Expect: "absent", Metadata: snapshotMetadata{Before: "abcdef1", Version: "3.2.0", Reason: "update"}}
	o.Profile = filepath.Join(o.ConfigHome, "inir")
	for _, pair := range [][2]string{
		{"HOME", base}, {"XDG_CONFIG_HOME", o.ConfigHome}, {"XDG_STATE_HOME", o.StateHome}, {"XDG_DATA_HOME", o.DataHome},
		{"XDG_CACHE_HOME", filepath.Join(base, "cache")}, {"INIR_RUNTIME_DIR", ""}, {"INIR_HUB_SOURCES", filepath.Join(base, "unused-source")},
	} {
		t.Setenv(pair[0], pair[1])
	}
	runtime := filepath.Join(o.ConfigHome, "quickshell", "inir")
	snapshotWrite(t, filepath.Join(runtime, "shell.qml"), "runtime", 0644)
	snapshotWrite(t, filepath.Join(runtime, "scripts", "inir"), "launcher", 0755)
	snapshotWrite(t, filepath.Join(o.Profile, "config.json"), "{\"personal\":true}", 0600)
	snapshotWrite(t, filepath.Join(o.Profile, "version.json"), "{\"version\":\"3.2.0\",\"commit\":\"abcdef1\"}", 0600)
	snapshotWrite(t, filepath.Join(o.Profile, "version"), "3.2.0\n", 0600)
	snapshotWrite(t, filepath.Join(o.ConfigHome, "niri", "config.d", "own.kdl"), "mine", 0644)
	snapshotWrite(t, filepath.Join(o.StateHome, "quickshell", "user", "desktop-items.json"), "[]", 0600)
	snapshotWrite(t, o.CLI, "previous executable", 0755)
	snapshotWrite(t, o.Pins, `{"parts":{"qs-rs":{"dest":"runtime"},"inir-accel":{"dest":"accel"},"inir-files":{"dest":"files"}}}`, 0644)
	snapshotWrite(t, filepath.Join(o.DataHome, "inir", "runtime", "old", "bin", "qs"), "fixture", 0755)
	if err := os.Symlink("old", filepath.Join(o.DataHome, "inir", "runtime", "current")); err != nil {
		t.Fatal(err)
	}
	return o
}

func TestSnapshotPublicationAndRetention(t *testing.T) {
	o := snapshotFixture(t)
	if err := os.MkdirAll(o.Dir, 0700); err != nil {
		t.Fatal(err)
	}
	// Non-owned and malformed snapshots are never deleted.
	snapshotWrite(t, filepath.Join(o.Dir, "personal", "snapshot.json"), `{"version_before":"mine"}`, 0600)
	snapshotWrite(t, filepath.Join(o.Dir, "20200101-000000-abcdef1", "snapshot.json"), `{"id":"wrong","version_before":"old"}`, 0600)
	if err := os.Symlink("personal", filepath.Join(o.Dir, "linked")); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i := 0; i < 3; i++ {
		id, err := createSnapshot(context.Background(), o, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	for _, name := range []string{ids[1], ids[2], "personal", "linked", "20200101-000000-abcdef1"} {
		if _, err := os.Lstat(filepath.Join(o.Dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(filepath.Join(o.Dir, ids[0])); !os.IsNotExist(err) {
		t.Fatalf("old generated snapshot retained: %v", err)
	}
	dir := filepath.Join(o.Dir, ids[2])
	for name, want := range map[string]string{"inir/shell.qml": "runtime", "config.json": "{\"personal\":true}", "inir-cli": "previous executable", "installed-version-legacy": "3.2.0\n", "niri-config.d/own.kdl": "mine", "desktop-items.json": "[]", "prebuilt-links": "accel \nfiles \nruntime old\n"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(data) != want {
			t.Fatalf("%s: %q %v", name, data, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "snapshot.json"))
	var meta snapshotMetadata
	if err != nil || json.Unmarshal(data, &meta) != nil || meta.Schema != 2 || meta.ID != ids[2] || meta.After != "pending" {
		t.Fatalf("metadata: %s %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "hub", "checkpoint.json")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(o.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	items, err := snapshots(root)
	if err != nil || len(items) != 3 || items[0].name != ids[2] || items[1].name != ids[1] {
		t.Fatalf("list: %+v %v", items, err)
	}
	snapshotWrite(t, o.CLI, "new executable", 0755)
	if data, err := os.ReadFile(filepath.Join(dir, "inir-cli")); err != nil || string(data) != "previous executable" {
		t.Fatal("snapshot followed mutable executable")
	}
}

func TestSnapshotRefusesIncompleteBaseline(t *testing.T) {
	o := snapshotFixture(t)
	assertNoSnapshot := func() {
		t.Helper()
		entries, err := os.ReadDir(o.Dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.Name() != ".snapshot.lock" {
				t.Fatalf("partial snapshot: %s", entry.Name())
			}
		}
	}
	o.Expect = "not-the-current-registry"
	if _, err := createSnapshot(context.Background(), o, io.Discard); err == nil {
		t.Fatal("stale registry accepted")
	}
	assertNoSnapshot()
	o.Expect = "absent"
	if err := os.Remove(filepath.Join(o.DataHome, "inir", "runtime", "old", "bin", "qs")); err != nil {
		t.Fatal(err)
	}
	if _, err := createSnapshot(context.Background(), o, io.Discard); err == nil {
		t.Fatal("unrestorable engine accepted")
	}
	assertNoSnapshot()
}

func TestSnapshotLeaseAndMissingList(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	lease, err := snapshotLease(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if f, err := snapshotLease(ctx, root); err == nil {
		f.Close()
		t.Fatal("concurrent lease acquired")
	}
	var out, stderr bytes.Buffer
	if code := SnapshotCommand(context.Background(), []string{"list", filepath.Join(dir, "missing")}, &out, &stderr); code != 0 || out.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("list: %d %s %s", code, &out, &stderr)
	}
}
