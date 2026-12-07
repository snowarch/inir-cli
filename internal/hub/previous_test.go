package hub

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestPreviousUpdateOfflineAndGuarded(t *testing.T) {
	e := transactionEnv(t)
	source := filepath.Join(t.TempDir(), "source")
	e.Sources = []string{source}
	ids := []string{"first-panel", "second-panel"}
	offer := func(version string) {
		t.Helper()
		var items []Item
		for _, id := range ids {
			data, hash := packageFixture(t, map[string]string{"plugin.json": `{"id":"` + id + `","kind":"component","version":"` + version + `"}`, "file": version})
			pkg := id + "-" + version + ".tar.gz"
			writeFixture(t, filepath.Join(source, pkg), string(data))
			items = append(items, Item{"id": id, "kind": "component", "version": version, "provides": "modules/" + id, "package": pkg, "sha256": hash, "permissions": []string{}})
		}
		b, _ := json.Marshal(map[string]any{"schema": 1, "items": items})
		writeFixture(t, filepath.Join(source, "index.json"), string(b))
	}
	offer("1.0.0")
	if _, err := e.Install(ids); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(e.State, "installed.json"))
	offer("1.0.1")
	if _, err := e.Update(ids); err != nil {
		t.Fatal(err)
	}
	p, err := e.previous()
	if err != nil || len(p.Entries) != 2 {
		t.Fatalf("previous generation: %+v %v", p, err)
	}
	for _, entry := range p.Entries {
		assertFixture(t, filepath.Join(entry.Transaction.Temp, "old", "file"), "1.0.0")
	}
	// Changing the base must not restore packages built for a different runtime.
	e.Version = "3.3.0"
	if _, err = e.UndoPrevious(); Code(err) != ExitIncompatible {
		t.Fatalf("wrong base accepted: %v", err)
	}
	e.Version = "3.2.0"
	// Detect corruption before mutating anything.
	first := p.Entries[0].Transaction
	writeFixture(t, filepath.Join(first.Temp, "old", "file"), "damaged")
	if _, err = e.UndoPrevious(); Code(err) != ExitIntegrity {
		t.Fatalf("corruption accepted: %v", err)
	}
	writeFixture(t, filepath.Join(first.Temp, "old", "file"), "1.0.0")
	for _, id := range ids {
		assertFixture(t, filepath.Join(e.target("component", id), "file"), "1.0.1")
	}
	if err = os.Rename(source, source+"-offline"); err != nil {
		t.Fatal(err)
	}
	if _, err = e.UndoPrevious(); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		assertFixture(t, filepath.Join(e.target("component", id), "file"), "1.0.0")
	}
	assertFixture(t, filepath.Join(e.State, "installed.json"), string(before))
	if _, err = e.UndoPrevious(); Code(err) != ExitConflict {
		t.Fatalf("stale previous update accepted: %v", err)
	}
}

func TestCheckpointRejectsConcurrentRegistry(t *testing.T) {
	e := transactionEnv(t)
	p := filepath.Join(t.TempDir(), "checkpoint")
	if err := e.Checkpoint(p); err != nil {
		t.Fatal(err)
	}
	e.ExpectedRegistry = e.RegistryToken
	if e.ExpectedRegistry != "absent" {
		t.Fatal(e.ExpectedRegistry)
	}
	if err := e.saveRecords(map[string]Record{}); err != nil {
		t.Fatal(err)
	}
	if err := e.RestoreCheckpoint(p); Code(err) != ExitConflict {
		t.Fatalf("changed registry accepted: %v", err)
	}
	e.ExpectedRegistry = ""
	if err := e.RestoreCheckpoint(p); err != nil {
		t.Fatal(err)
	}
	if e.RegistryToken != "absent" || exists(filepath.Join(e.State, "installed.json")) {
		t.Fatal("absent registry not restored")
	}
}

func TestPreparedRetainsHeldComponentWithoutGrantingConsent(t *testing.T) {
	e := transactionEnv(t)
	source := filepath.Join(t.TempDir(), "source")
	e.Sources = []string{source}
	id := "held-panel"
	offer := func(version string, permissions []string) {
		t.Helper()
		data, hash := packageFixture(t, map[string]string{"plugin.json": `{"id":"held-panel","kind":"component","version":"` + version + `","minInir":"3.0.0"}`, "payload": version})
		writeFixture(t, filepath.Join(source, "item.tar.gz"), string(data))
		b, _ := json.Marshal(map[string]any{"schema": 1, "items": []Item{{"id": id, "kind": "component", "version": version, "provides": "modules/" + id, "package": "item.tar.gz", "sha256": hash, "permissions": permissions}}})
		writeFixture(t, filepath.Join(source, "index.json"), string(b))
	}
	offer("1.0.0", []string{})
	if _, err := e.Install([]string{id}); err != nil {
		t.Fatal(err)
	}
	registry, _ := os.ReadFile(filepath.Join(e.State, "installed.json"))
	offer("1.0.1", []string{"network"})
	if _, _, err := e.FetchPrepared([]string{id}, e.Version); Code(err) != ExitConsent {
		t.Fatalf("ordinary fetch bypassed review: %v", err)
	}
	e.PreserveHeld = true
	results, token, err := e.FetchPrepared([]string{id}, e.Version)
	if err != nil || len(results) != 1 || results[0].Version != "1.0.0" {
		t.Fatalf("could not retain: %v %v", results, err)
	}
	target := filepath.Join(e.target("component", id), "payload")
	writeFixture(t, target, "changed")
	if _, err = e.InstallPrepared([]string{id}, token); Code(err) != ExitIntegrity {
		t.Fatalf("changed installed copy accepted: %v", err)
	}
	writeFixture(t, target, "1.0.0")
	if _, err = e.InstallPrepared([]string{id}, token); err != nil {
		t.Fatal(err)
	}
	assertFixture(t, target, "1.0.0")
	assertFixture(t, filepath.Join(e.State, "installed.json"), string(registry))
	if _, err = e.Update([]string{id}); Code(err) != ExitConsent {
		t.Fatalf("ordinary update bypassed consent: %v", err)
	}
}
