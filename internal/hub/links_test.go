package hub

import (
	"os"
	"path/filepath"
	"testing"
)

func TestManagedUpdatePreservesLocalLink(t *testing.T) {
	dir := t.TempDir()
	e := &Env{Shell: filepath.Join(dir, "shell"), State: filepath.Join(dir, "state"), Plugins: filepath.Join(dir, "plugins"), Version: "3.2.0"}
	const id = "my-panel"
	provides := "modules/" + id
	at := filepath.Join(e.Shell, provides)
	want := e.target("component", id)
	local := filepath.Join(dir, "development")
	for _, p := range []string{filepath.Dir(at), want, local, e.State} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(local, at); err != nil {
		t.Fatal(err)
	}
	if err := e.saveRecords(map[string]Record{id: {Kind: "component", Version: "1.0.0", Provides: provides}}); err != nil {
		t.Fatal(err)
	}
	items := e.Annotate([]Item{{"id": id, "kind": "component", "version": "1.1.0", "provides": provides}})
	if items[0]["conflict"] != true {
		t.Errorf("local override not recognized: %v", items[0])
	}
	if _, err := e.install([]string{id}, items); Code(err) != ExitConflict {
		t.Errorf("expected conflict, got %v", err)
	}
	if got, err := os.Readlink(at); err != nil || got != local {
		t.Fatalf("local link changed: %s %v", got, err)
	}
	// A bulk update skips the protected item, rather than blocking other updates.
	catalogue := filepath.Join(dir, "catalogue")
	if err := os.MkdirAll(catalogue, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(catalogue, "index.json"), []byte(`{"schema":1,"name":"test","items":[{"id":"my-panel","kind":"component","version":"1.1.0","provides":"modules/my-panel","package":"not-needed.tar.gz"},{"id":"other-panel","kind":"component","version":"1.0.0","provides":"modules/my-panel","package":"not-needed.tar.gz"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	e.Cache = filepath.Join(dir, "cache")
	e.Sources = []string{catalogue}
	raw, _ := e.Catalogue(0)
	if len(raw) != 1 || str(raw[0], "id") != id {
		t.Fatalf("catalogue accepted another item's module path: %v", raw)
	}
	if result, err := e.Update(nil); err != nil || len(result) != 0 {
		t.Fatalf("bulk update should skip the local override: %v %v", result, err)
	}
	if err := os.Remove(at); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(want, at); err != nil {
		t.Fatal(err)
	}
	if got := e.Annotate(raw)[0]; got["conflict"] != false || got["update"] != true {
		t.Fatalf("managed link is no longer updatable: %v", got)
	}
}
