package hub

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestReachReviewPolicy(t *testing.T) {
	baseline := Record{Kind: "component", Version: "1.0.0", Reach: &Reach{Permissions: []string{"network"}, Hosts: []string{"example.net"}}}
	item := Item{"id": "my-panel", "kind": "component", "version": "1.0.1", "sha256": "candidate", "source": "https://other.example/index.json", "permissions": []any{"network"}, "hosts": []any{"api.example.net"}}
	if reviewReach(item, baseline) != nil {
		t.Fatal("narrowing a host is not expansion")
	}
	item["hosts"] = []any{"other.net"}
	review := reviewReach(item, baseline)
	if review == nil || review.Reason != "expanded" || len(review.Hosts) != 1 || review.Token == "" {
		t.Fatalf("missing host expansion: %+v", review)
	}
	baseline.Reach = nil
	if r := reviewReach(item, baseline); r == nil || r.Reason != "unknown-baseline" {
		t.Fatalf("legacy baseline treated as known: %+v", r)
	}
	delete(item, "permissions")
	if r := reviewReach(item, baseline); r == nil || r.Reason != "unknown-candidate" || r.Token != "" {
		t.Fatalf("invalid declaration approved: %+v", r)
	}
	item["kind"], item["id"], item["source"] = "family", "nihil", Official
	if reviewReach(item, baseline) != nil {
		t.Fatal("official platform family should use base update policy")
	}
	item["source"] = "https://other.example/index.json"
	if reviewReach(item, baseline) == nil {
		t.Fatal("third-party family exempted")
	}
	item["kind"], item["id"], item["permissions"], item["hosts"], item["url"] = "webapp", "my-app", []any{}, []any{}, "https://example.net/new"
	baseline.Reach = &Reach{URL: "https://example.net/old"}
	if r := reviewReach(item, baseline); r == nil || r.URL != "https://example.net/new" {
		t.Fatalf("changed webapp destination missed: %+v", r)
	}
}

func TestReachConsentTransaction(t *testing.T) {
	e := transactionEnv(t)
	id := "my-panel"
	source := filepath.Join(t.TempDir(), "source")
	e.Sources = []string{source}
	settings := filepath.Join(e.ConfigHome, "inir", "config.json")
	writeFixture(t, settings, `{"panelFamily":"iris","unknown":false}`)
	offer := func(version string, permissions, hosts []string) {
		t.Helper()
		data, hash := packageFixture(t, map[string]string{"plugin.json": `{"id":"my-panel","kind":"component","version":"` + version + `"}`, "Panel.qml": version})
		writeFixture(t, filepath.Join(source, "package.tar.gz"), string(data))
		item := Item{"id": id, "kind": "component", "version": version, "provides": "modules/" + id, "package": "package.tar.gz", "sha256": hash, "permissions": permissions, "hosts": hosts}
		b, err := json.Marshal(map[string]any{"schema": 1, "name": "fixture", "items": []Item{item}})
		if err != nil {
			t.Fatal(err)
		}
		writeFixture(t, filepath.Join(source, "index.json"), string(b))
		if result := e.syncSource(source); result.Error != "" {
			t.Fatal(result.Error)
		}
	}
	offer("1.0.0", []string{"network"}, []string{"api.example.net"})
	if _, err := e.Install([]string{id}); err != nil {
		t.Fatal(err)
	}
	r := e.records()[id]
	if r.Reach == nil || len(r.Reach.Permissions) != 1 || r.Reach.Hosts[0] != "api.example.net" {
		t.Fatalf("baseline not persisted: %+v", r)
	}
	installed := filepath.Join(e.State, "installed.json")
	before, err := os.ReadFile(installed)
	if err != nil {
		t.Fatal(err)
	}
	offer("1.0.1", []string{"network", "files"}, []string{"example.net"})
	if _, err := e.Fetch([]string{id}, ""); Code(err) != ExitConsent {
		t.Fatalf("fetch failed open: %v", err)
	}
	if _, err := e.Update(nil); Code(err) != ExitConsent {
		t.Fatalf("bulk update failed open: %v", err)
	}
	assertFixture(t, installed, string(before))
	assertFixture(t, filepath.Join(e.target("component", id), "Panel.qml"), "1.0.0")
	raw, _ := e.Catalogue(0)
	review := e.Annotate(raw)[0]["reachReview"].(*ReachReview)
	e.ReachApprovals = map[string]bool{review.Token: true}
	offer("1.0.2", []string{"network", "files"}, []string{"example.net"})
	if _, err := e.Update([]string{id}); Code(err) != ExitConsent {
		t.Fatalf("stale token accepted: %v", err)
	}
	raw, _ = e.Catalogue(0)
	review = e.Annotate(raw)[0]["reachReview"].(*ReachReview)
	e.ReachApprovals = map[string]bool{review.Token: true}
	if _, err := e.Update([]string{id}); err != nil {
		t.Fatal(err)
	}
	if r = e.records()[id]; r.Version != "1.0.2" || len(r.Reach.Permissions) != 2 || r.Reach.Hosts[0] != "example.net" {
		t.Fatalf("approved baseline not saved: %+v", r)
	}
	e.ReachApprovals = nil
	offer("1.0.3", []string{"network"}, []string{"api.example.net"})
	if _, err := e.Update(nil); err != nil {
		t.Fatalf("narrowing blocked: %v", err)
	}
	assertFixture(t, settings, `{"panelFamily":"iris","unknown":false}`)
}

func TestUnavailableSourceCannotInstallCachedCandidate(t *testing.T) {
	e := transactionEnv(t)
	id := "my-panel"
	source := filepath.Join(t.TempDir(), "source")
	e.Sources = []string{source}
	offer := func(version string) {
		t.Helper()
		data, hash := packageFixture(t, map[string]string{"plugin.json": `{"id":"my-panel","kind":"component","version":"` + version + `"}`, "Panel.qml": version})
		writeFixture(t, filepath.Join(source, "package.tar.gz"), string(data))
		item := Item{"id": id, "kind": "component", "version": version, "provides": "modules/" + id, "package": "package.tar.gz", "sha256": hash, "permissions": []string{}}
		b, err := json.Marshal(map[string]any{"schema": 1, "name": "fixture", "items": []Item{item}})
		if err != nil {
			t.Fatal(err)
		}
		writeFixture(t, filepath.Join(source, "index.json"), string(b))
	}
	offer("1.0.0")
	if _, err := e.Install([]string{id}); err != nil {
		t.Fatal(err)
	}
	offer("1.0.1")
	if _, err := e.Fetch([]string{id}, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(source, "index.json"), filepath.Join(source, "saved.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Update([]string{id}); Code(err) != ExitNetwork {
		t.Fatalf("cached update was allowed: %v", err)
	}
	raw, states := e.Catalogue(Cached)
	if len(states) != 1 || states[0].Error == "" || raw[0]["sourceOffline"] != true {
		t.Fatalf("cached status lost the source failure: %v %v", raw, states)
	}
	assertFixture(t, filepath.Join(e.target("component", id), "Panel.qml"), "1.0.0")
	if err := os.Rename(filepath.Join(source, "saved.json"), filepath.Join(source, "index.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Update([]string{id}); err != nil {
		t.Fatal(err)
	}
	assertFixture(t, filepath.Join(e.target("component", id), "Panel.qml"), "1.0.1")
}

func TestBulkUpdateLeavesReviewPending(t *testing.T) {
	e := transactionEnv(t)
	source := filepath.Join(t.TempDir(), "source")
	e.Sources = []string{source}
	offer := func(version string, expanded bool) {
		t.Helper()
		var items []Item
		for _, id := range []string{"safe-panel", "review-panel"} {
			permissions := []string{}
			if id == "review-panel" && expanded {
				permissions = []string{"files"}
			}
			data, hash := packageFixture(t, map[string]string{"plugin.json": `{"id":"` + id + `","kind":"component","version":"` + version + `"}`, "Panel.qml": version})
			pkg := id + "-" + version + ".tar.gz"
			writeFixture(t, filepath.Join(source, pkg), string(data))
			items = append(items, Item{"id": id, "kind": "component", "version": version, "provides": "modules/" + id, "package": pkg, "sha256": hash, "permissions": permissions})
		}
		b, err := json.Marshal(map[string]any{"schema": 1, "name": "fixture", "items": items})
		if err != nil {
			t.Fatal(err)
		}
		writeFixture(t, filepath.Join(source, "index.json"), string(b))
	}
	offer("1.0.0", false)
	if _, err := e.Install([]string{"safe-panel", "review-panel"}); err != nil {
		t.Fatal(err)
	}
	offer("1.0.1", true)
	results, err := e.Update(nil)
	if Code(err) != ExitConsent || len(results) != 1 || results[0].ID != "safe-panel" {
		t.Fatalf("unexpected bulk result: %v %v", results, err)
	}
	assertFixture(t, filepath.Join(e.target("component", "safe-panel"), "Panel.qml"), "1.0.1")
	assertFixture(t, filepath.Join(e.target("component", "review-panel"), "Panel.qml"), "1.0.0")
	raw, _ := e.Catalogue(0)
	item, _ := find("review-panel", e.Annotate(raw))
	token := item["reachReview"].(*ReachReview).Token
	e.ReachApprovals = map[string]bool{token: true}
	offer("1.0.2", false)
	if _, err := e.Update([]string{"review-panel"}); Code(err) != ExitConsent {
		t.Fatalf("a changed candidate no longer requiring review was approved: %v", err)
	}
	e.ReachApprovals = nil
	if _, err := e.Update([]string{"review-panel"}); err != nil {
		t.Fatal(err)
	}
	assertFixture(t, filepath.Join(e.target("component", "review-panel"), "Panel.qml"), "1.0.2")
}
