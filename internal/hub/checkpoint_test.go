package hub

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckpointRestoresManagedKinds(t *testing.T) {
	e := transactionEnv(t)
	records := map[string]Record{}
	items := map[string]string{"first-panel": "component", "test-widget": "widget", "test-theme": "theme", "test-app": "webapp", "test-iris": "iris-theme", "test-design": "design", "test-family": "family"}
	for id, kind := range items {
		target := e.target(kind, id)
		k, _ := KindOf(kind)
		if kind == "theme" || kind == "iris-theme" {
			writeFixture(t, target, "old-"+id)
		} else {
			writeFixture(t, filepath.Join(target, "payload"), "old-"+id)
		}
		records[id] = Record{Kind: kind, Version: "1.0.0", Path: target}
		if k.Plugin {
			records[id] = Record{Kind: kind, Version: "1.0.0", Path: target, Provides: "modules/" + id}
			if err := os.Symlink(target, filepath.Join(e.Shell, "modules", id)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := e.saveRecords(records); err != nil {
		t.Fatal(err)
	}
	oldRegistry, _ := os.ReadFile(filepath.Join(e.State, "installed.json"))
	config := filepath.Join(e.ConfigHome, "inir", "config.json")
	local := filepath.Join(e.ConfigHome, "inir", "widgets", "own-widget", "payload")
	writeFixture(t, config, `{"false":false,"zero":0,"empty":"","unknown":true}`)
	writeFixture(t, local, "mine")
	dest := filepath.Join(t.TempDir(), "checkpoint")
	if err := e.Checkpoint(dest); err != nil {
		t.Fatal(err)
	}
	// Simulate a base update with changed items, a removal and a new item.
	for id, r := range records {
		if r.Kind == "theme" || r.Kind == "iris-theme" {
			writeFixture(t, r.Path, "new-"+id)
		} else {
			writeFixture(t, filepath.Join(r.Path, "payload"), "new-"+id)
		}
		r.Version = "1.0.1"
		records[id] = r
	}
	delete(records, "test-app")
	if err := os.RemoveAll(e.target("webapp", "test-app")); err != nil {
		t.Fatal(err)
	}
	newTarget := e.target("widget", "new-widget")
	writeFixture(t, filepath.Join(newTarget, "payload"), "new")
	records["new-widget"] = Record{Kind: "widget", Version: "1.0.0", Path: newTarget}
	if err := e.saveRecords(records); err != nil {
		t.Fatal(err)
	}
	if err := e.RestoreCheckpoint(dest); err != nil {
		t.Fatal(err)
	}
	assertFixture(t, filepath.Join(e.State, "installed.json"), string(oldRegistry))
	for id, kind := range items {
		target := e.target(kind, id)
		if kind != "theme" && kind != "iris-theme" {
			target = filepath.Join(target, "payload")
		}
		assertFixture(t, target, "old-"+id)
	}
	if exists(newTarget) {
		t.Fatal("newly installed managed item was not removed")
	}
	assertFixture(t, config, `{"false":false,"zero":0,"empty":"","unknown":true}`)
	assertFixture(t, local, "mine")
	if err := e.RestoreCheckpoint(dest); err != nil {
		t.Fatal("repeated restore:", err)
	}
}

func TestCheckpointRejectsCorruptionAndLocalOverride(t *testing.T) {
	e := transactionEnv(t)
	entries, records := stagedPair(t, e)
	for _, tx := range entries {
		if err := os.RemoveAll(tx.Temp); err != nil {
			t.Fatal(err)
		}
	}
	dest := filepath.Join(t.TempDir(), "checkpoint")
	if err := e.Checkpoint(dest); err != nil {
		t.Fatal(err)
	}
	for id, r := range records {
		r.Version = "1.0.1"
		records[id] = r
		writeFixture(t, filepath.Join(e.target(r.Kind, id), "file"), "new-"+id)
	}
	if err := e.saveRecords(records); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(e.State, "installed.json"))
	damaged := filepath.Join(dest, entries[1].ID, "file")
	writeFixture(t, damaged, "damaged")
	if err := e.RestoreCheckpoint(dest); Code(err) != ExitIntegrity {
		t.Fatalf("corrupt backup accepted: %v", err)
	}
	writeFixture(t, damaged, "old-"+entries[1].ID)
	if err := os.Remove(entries[1].Link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), entries[1].Link); err != nil {
		t.Fatal(err)
	}
	if err := e.RestoreCheckpoint(dest); Code(err) != ExitConflict {
		t.Fatalf("local link was accepted: %v", err)
	}
	assertFixture(t, filepath.Join(e.State, "installed.json"), string(before))
	for _, tx := range entries {
		assertFixture(t, filepath.Join(tx.Target, "file"), "new-"+tx.ID)
	}
}

func TestCheckpointIncompleteBackupNotPublished(t *testing.T) {
	e := transactionEnv(t)
	if err := e.saveRecords(map[string]Record{"missing-widget": {Kind: "widget", Version: "1.0.0"}}); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "checkpoint")
	if err := e.Checkpoint(dest); err == nil || exists(dest) {
		t.Fatal("partial checkpoint published")
	}
}

func TestCheckpointGuardPreservesConcurrentChanges(t *testing.T) {
	e := transactionEnv(t)
	entries, records := stagedPair(t, e)
	for _, tx := range entries {
		if err := os.RemoveAll(tx.Temp); err != nil {
			t.Fatal(err)
		}
	}
	dest := filepath.Join(t.TempDir(), "checkpoint")
	if err := e.Checkpoint(dest); err != nil {
		t.Fatal(err)
	}
	original := e.RegistryToken
	r := records[entries[0].ID]
	r.Version = "1.1.0"
	records[entries[0].ID] = r
	if err := e.saveRecords(records); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(e.State, "installed.json"))
	e.ExpectedRegistry = original
	if err := e.RestoreCheckpoint(dest); Code(err) != ExitConflict {
		t.Fatalf("concurrent changes overwritten: %v", err)
	}
	assertFixture(t, filepath.Join(e.State, "installed.json"), string(before))
	if err := e.Checkpoint(filepath.Join(t.TempDir(), "wrong")); Code(err) != ExitConflict {
		t.Fatalf("mismatched checkpoint accepted: %v", err)
	}
}

func TestPreviousUpdateRetentionAndRestore(t *testing.T) {
	e := transactionEnv(t)
	source := filepath.Join(t.TempDir(), "source")
	e.Sources = []string{source}
	offer := func(version string) {
		t.Helper()
		data, hash := packageFixture(t, map[string]string{"plugin.json": `{"id":"my-panel","kind":"component","version":"` + version + `"}`, "file": version})
		writeFixture(t, filepath.Join(source, "package.tar.gz"), string(data))
		doc := `{"schema":1,"items":[{"id":"my-panel","kind":"component","version":"` + version + `","provides":"modules/my-panel","package":"package.tar.gz","sha256":"` + hash + `","permissions":[]}]}`
		writeFixture(t, filepath.Join(source, "index.json"), doc)
	}
	offer("1.0.0")
	if _, err := e.Install([]string{"my-panel"}); err != nil {
		t.Fatal(err)
	}
	offer("1.0.1")
	if _, err := e.Update([]string{"my-panel"}); err != nil {
		t.Fatal(err)
	}
	first, err := e.previous()
	if err != nil || len(first.Entries) != 1 {
		t.Fatalf("previous generation: %v %v", first, err)
	}
	assertFixture(t, filepath.Join(first.Entries[0].Transaction.Temp, "old", "file"), "1.0.0")
	offer("1.0.2")
	if _, err := e.Update([]string{"my-panel"}); err != nil {
		t.Fatal(err)
	}
	if exists(first.Entries[0].Transaction.Temp) {
		t.Fatal("older previous generation not retired")
	}
	second, err := e.previous()
	if err != nil {
		t.Fatal(err)
	}
	assertFixture(t, filepath.Join(second.Entries[0].Transaction.Temp, "old", "file"), "1.0.1")
	e.Version = "3.3.0"
	if _, err := e.UndoPrevious(); Code(err) != ExitIncompatible {
		t.Fatalf("different base accepted: %v", err)
	}
	e.Version = "3.2.0"
	if err := os.Rename(source, source+"-offline"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.UndoPrevious(); err != nil {
		t.Fatal(err)
	}
	assertFixture(t, filepath.Join(e.target("component", "my-panel"), "file"), "1.0.1")
	if e.records()["my-panel"].Version != "1.0.1" {
		t.Fatal("restore record does not match")
	}
	if _, err := e.UndoPrevious(); Code(err) != ExitConflict {
		t.Fatalf("repeated undo after record changed: %v", err)
	}
}
