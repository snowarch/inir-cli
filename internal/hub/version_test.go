package hub

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestNiHiLVersionReset(t *testing.T) {
	e := transactionEnv(t)
	oldOfficial, oldPre := Official, Prerelease
	t.Cleanup(func() { Official, Prerelease = oldOfficial, oldPre })
	Official, Prerelease = filepath.Join(t.TempDir(), "stable"), filepath.Join(t.TempDir(), "pre")
	offer := func(source, version string, epoch int, min string) {
		t.Helper()
		native := Item{"id": "nihil", "kind": "family", "version": version}
		item := Item{"id": "nihil", "kind": "family", "version": version, "provides": "modules/nihil",
			"minInir": min, "permissions": []string{}, "changes": []any{Item{"version": version, "notes": []string{"New release"}}}}
		if epoch != 0 {
			native["versionEpoch"], item["versionEpoch"] = epoch, epoch
		}
		b, _ := json.Marshal(native)
		data, hash := packageFixture(t, map[string]string{"plugin.json": string(b), "file": version})
		pkg := "nihil-" + version + ".tar.gz"
		item["package"], item["sha256"] = pkg, hash
		writeFixture(t, filepath.Join(source, pkg), string(data))
		doc, _ := json.Marshal(Item{"schema": 1, "items": []Item{item}})
		writeFixture(t, filepath.Join(source, "index.json"), string(doc))
	}
	offer(Official, "4.9.5", 0, "3.1.2")
	offer(Prerelease, "4.9.6", 0, "3.1.2")
	e.Sources = []string{Official, Prerelease}
	ids := []string{"nihil"}
	if _, err := e.Install(ids); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(e.State, "installed.json"))
	checkpoint := filepath.Join(t.TempDir(), "checkpoint")
	if err := e.Checkpoint(checkpoint); err != nil {
		t.Fatal(err)
	}
	offer(Prerelease, "1.4.0", 1, "3.2.1")
	if _, err := e.Update(ids); Code(err) != ExitIncompatible {
		t.Fatalf("old base accepted reset: %v", err)
	}
	assertFixture(t, filepath.Join(e.State, "installed.json"), string(before))
	e.Version = "3.2.1"
	items, _ := e.Catalogue(0)
	items = e.Annotate(items)
	if len(items) != 1 || str(items[0], "version") != "1.4.0" || items[0]["update"] != true || len(items[0]["news"].([]any)) != 1 {
		t.Fatalf("reset not offered: %v", items)
	}
	_, token, err := e.FetchPrepared(ids, e.Version)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.InstallPrepared(ids, token); err != nil {
		t.Fatal(err)
	}
	if r := e.records()["nihil"]; r.Version != "1.4.0" || r.VersionEpoch != 1 {
		t.Fatalf("bad record: %+v", r)
	}
	assertFixture(t, filepath.Join(e.target("family", "nihil"), "file"), "1.4.0")
	// New numbering is monotonic in its own epoch.
	offer(Prerelease, "1.4.1", 1, "3.2.1")
	if _, err = e.Update(ids); err != nil {
		t.Fatal(err)
	}
	if r := e.records()["nihil"]; r.Version != "1.4.1" || r.VersionEpoch != 1 {
		t.Fatal(r)
	}
	// Switching channel intentionally returns to the old stable series.
	e.Sources = []string{Official}
	if _, err = e.Update(ids); err != nil {
		t.Fatal(err)
	}
	if r := e.records()["nihil"]; r.Version != "4.9.5" || r.VersionEpoch != 0 {
		t.Fatal(r)
	}
	if err = e.RestoreCheckpoint(checkpoint); err != nil {
		t.Fatal(err)
	}
	assertFixture(t, filepath.Join(e.State, "installed.json"), string(before))
	assertFixture(t, filepath.Join(e.target("family", "nihil"), "file"), "4.9.6")
	// After stable promotion, a fresh install carries the genuine lower version.
	offer(Official, "1.4.1", 1, "3.2.1")
	fresh := transactionEnv(t)
	fresh.Version = "3.2.1"
	fresh.Sources = []string{Official}
	if _, err = fresh.Install(ids); err != nil {
		t.Fatal(err)
	}
	if r := fresh.records()["nihil"]; r.Version != "1.4.1" || r.VersionEpoch != 1 {
		t.Fatal(r)
	}
}

func TestVersionEpochReserved(t *testing.T) {
	for _, tc := range []struct {
		id, kind, version, min, source string
		epoch                          any
		valid                          bool
	}{
		{"nihil", "family", "1.4.0", "3.2.1", Official, 1, true},
		{"nihil", "family", "1.4.0", "3.2.0", Official, 1, false},
		{"nihil", "family", "1.3.0", "3.2.1", Official, 1, false},
		{"nihil", "family", "2.0.0", "3.2.1", Official, 1, false},
		{"nihil", "family", "1.4.0", "3.2.1", "file:///third-party", 1, false},
		{"iris", "family", "1.4.0", "3.2.1", Official, 1, false},
		{"nihil", "widget", "1.4.0", "3.2.1", Official, 1, false},
		{"nihil", "family", "1.4.0", "3.2.1", Official, 2, false},
		{"nihil", "family", "1.4.0", "3.2.1", Official, "1", false},
	} {
		i := Item{"id": tc.id, "kind": tc.kind, "version": tc.version, "minInir": tc.min, "versionEpoch": tc.epoch}
		if validCatalogueEpoch(i, tc.source) != tc.valid {
			t.Errorf("%+v", tc)
		}
	}
}
