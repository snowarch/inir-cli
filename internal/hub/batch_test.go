package hub

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func stagedPair(t *testing.T, e *Env) ([]transaction, map[string]Record) {
	t.Helper()
	records := map[string]Record{}
	kind, _ := KindOf("component")
	var entries []transaction
	for _, id := range []string{"first-panel", "second-panel"} {
		target := e.target(kind.Name, id)
		writeFixture(t, filepath.Join(target, "file"), "old-"+id)
		if err := os.Symlink(target, filepath.Join(e.Shell, "modules", id)); err != nil {
			t.Fatal(err)
		}
		records[id] = Record{Kind: kind.Name, Version: "1.0.0", Provides: "modules/" + id}
		tmp, err := os.MkdirTemp(filepath.Dir(target), ".hub-"+id+"-")
		if err != nil {
			t.Fatal(err)
		}
		writeFixture(t, filepath.Join(tmp, "item", "file"), "new-"+id)
		after := Record{Kind: kind.Name, Version: "1.0.1", Provides: "modules/" + id}
		tx, err := e.describeTransaction(id, kind, tmp, records, &after)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, tx)
	}
	if err := e.saveRecords(records); err != nil {
		t.Fatal(err)
	}
	return entries, records
}

func TestBatchRecovery(t *testing.T) {
	for _, mode := range []string{"journal", "first-backup", "first-swap", "first-link", "second-backup", "second-swap", "all-files", "commit", "persist-failure", "second-swap-failure"} {
		t.Run(mode, func(t *testing.T) {
			e := transactionEnv(t)
			entries, records := stagedPair(t, e)
			before, err := os.ReadFile(filepath.Join(e.State, "installed.json"))
			if err != nil {
				t.Fatal(err)
			}
			if mode == "persist-failure" {
				injected := errors.New("registry write failed")
				if err = e.applyBatch(entries, records, func(map[string]Record) error { return injected }); !errors.Is(err, injected) {
					t.Fatal(err)
				}
			} else if mode == "second-swap-failure" {
				if err = os.RemoveAll(entries[1].staging()); err != nil {
					t.Fatal(err)
				}
				if err = e.applyBatch(entries, records, e.saveRecords); err == nil {
					t.Fatal("failed second swap accepted")
				}
			} else {
				data, _ := json.Marshal(entries)
				if err = writeAtomic(e.batchPath(), data); err != nil {
					t.Fatal(err)
				}
				if mode != "journal" {
					if err = os.Rename(entries[0].Target, filepath.Join(entries[0].Temp, "old")); err != nil {
						t.Fatal(err)
					}
				}
				if mode != "journal" && mode != "first-backup" {
					if err = os.Rename(entries[0].staging(), entries[0].Target); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "first-link" || mode == "second-backup" || mode == "second-swap" || mode == "all-files" || mode == "commit" {
					records[entries[0].ID] = *entries[0].After
				}
				if mode == "second-backup" || mode == "second-swap" || mode == "all-files" || mode == "commit" {
					if err = os.Rename(entries[1].Target, filepath.Join(entries[1].Temp, "old")); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "second-swap" || mode == "all-files" || mode == "commit" {
					if err = os.Rename(entries[1].staging(), entries[1].Target); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "all-files" || mode == "commit" {
					records[entries[1].ID] = *entries[1].After
				}
				if mode == "commit" {
					if err = e.saveRecords(records); err != nil {
						t.Fatal(err)
					}
				}
				// Reopening the lock models a new process after interruption.
				unlock, err := e.lock()
				if err != nil {
					t.Fatal(err)
				}
				unlock()
			}
			want, version := "old-", "1.0.0"
			if mode == "commit" {
				want, version = "new-", "1.0.1"
			} else {
				assertFixture(t, filepath.Join(e.State, "installed.json"), string(before))
			}
			for _, tx := range entries {
				assertFixture(t, filepath.Join(tx.Target, "file"), want+tx.ID)
				if e.records()[tx.ID].Version != version || exists(tx.Temp) {
					t.Fatalf("unrecovered %s", tx.ID)
				}
				if dest, err := os.Readlink(tx.Link); err != nil || dest != tx.Target {
					t.Fatalf("link: %s %v", dest, err)
				}
			}
			if exists(e.batchPath()) {
				t.Fatal("batch journal retained")
			}
		})
	}
}

func TestBatchPreflightAndPreparedPlan(t *testing.T) {
	e := transactionEnv(t)
	source := filepath.Join(t.TempDir(), "source")
	e.Sources = []string{source}
	offer := func(version string, bad bool, reach bool) {
		t.Helper()
		items := []Item{}
		for _, id := range []string{"first-panel", "second-panel"} {
			nativeVersion := version
			if bad && id == "second-panel" {
				nativeVersion = "9.9.9"
			}
			data, hash := packageFixture(t, map[string]string{"plugin.json": `{"id":"` + id + `","kind":"component","version":"` + nativeVersion + `"}`, "file": version})
			pkg := id + "-" + version + ".tar.gz"
			writeFixture(t, filepath.Join(source, pkg), string(data))
			permissions := []string{}
			if reach && id == "second-panel" {
				permissions = []string{"network"}
			}
			items = append(items, Item{"id": id, "kind": "component", "version": version, "provides": "modules/" + id, "package": pkg, "sha256": hash, "permissions": permissions})
		}
		b, _ := json.Marshal(map[string]any{"schema": 1, "items": items})
		writeFixture(t, filepath.Join(source, "index.json"), string(b))
	}
	ids := []string{"first-panel", "second-panel"}
	offer("1.0.0", false, false)
	if _, err := e.Install(ids); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(e.State, "installed.json"))
	checkOld := func() {
		t.Helper()
		for _, id := range ids {
			assertFixture(t, filepath.Join(e.target("component", id), "file"), "1.0.0")
		}
		assertFixture(t, filepath.Join(e.State, "installed.json"), string(before))
	}
	offer("1.0.1", true, false)
	if _, err := e.Update(ids); Code(err) != ExitIntegrity {
		t.Fatalf("invalid second package was accepted: %v", err)
	}
	checkOld()
	if _, _, err := e.FetchPrepared(ids, e.Version); Code(err) != ExitIntegrity {
		t.Fatalf("fetch accepted bad manifest: %v", err)
	}
	offer("1.0.2", false, false)
	_, token, err := e.FetchPrepared(ids, e.Version)
	if err != nil {
		t.Fatal(err)
	}
	offer("1.0.3", false, false)
	if _, err = e.InstallPrepared(ids, token); Code(err) != ExitIntegrity {
		t.Fatalf("changed candidate accepted: %v", err)
	}
	checkOld()
	_, token, err = e.FetchPrepared(ids, e.Version)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, e.packageCache(Item{"id": "second-panel", "version": "1.0.3"}), "corrupted")
	if _, err = e.InstallPrepared(ids, token); Code(err) != ExitIntegrity {
		t.Fatalf("corrupt cached payload accepted: %v", err)
	}
	checkOld()
	_, token, err = e.FetchPrepared(ids, e.Version)
	if err != nil {
		t.Fatal(err)
	}
	e.Version = "3.2.1"
	if _, err = e.InstallPrepared(ids, token); Code(err) != ExitIntegrity {
		t.Fatalf("wrong base accepted: %v", err)
	}
	e.Version = "3.2.0"
	if _, err = e.InstallPrepared(ids, token); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		assertFixture(t, filepath.Join(e.target("component", id), "file"), "1.0.3")
	}
	// A relink after base sync must not update the installed record or fetch different bytes.
	if err = os.Remove(filepath.Join(e.Shell, "modules", ids[0])); err != nil {
		t.Fatal(err)
	}
	_, token, err = e.FetchPrepared(ids, e.Version)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.InstallPrepared(ids, token); err != nil {
		t.Fatal(err)
	}
	if dest, err := os.Readlink(filepath.Join(e.Shell, "modules", ids[0])); err != nil || dest != e.target("component", ids[0]) {
		t.Fatalf("relink failed: %s %v", dest, err)
	}
}
