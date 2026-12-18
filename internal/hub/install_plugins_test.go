package hub

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestInstallerPluginSelection(t *testing.T) {
	e := transactionEnv(t)
	tree := t.TempDir()
	writeFixture(t, filepath.Join(e.ConfigHome, "illogical-impulse", "config.json"), `{"iris":{"design":"worn"}}`)
	writeFixture(t, filepath.Join(e.ConfigHome, "inir", "config.json"), `{"iris":{"design":"not-worn"}}`)
	writeFixture(t, filepath.Join(e.Shell, "modules", "iris", "plugin.json"), `{"wears":["iris.design"]}`)
	writeFixture(t, filepath.Join(e.Shell, "modules", "legacy", "Panel.qml"), "legacy")
	writeFixture(t, filepath.Join(tree, "modules", "in-tree", "Panel.qml"), "base")
	if err := os.Symlink(filepath.Join(e.Shell, "modules", "legacy"), filepath.Join(e.Shell, "modules", "linked")); err != nil {
		t.Fatal(err)
	}
	worn, err := e.wornPlugins(e.Shell)
	if err != nil || !worn["worn"] || worn["not-worn"] {
		t.Fatalf("worn: %v, %v", worn, err)
	}
	item := func(id, kind, installed string) Item {
		return Item{"id": id, "kind": kind, "installed": installed, "provides": "modules/" + id, "source": Official}
	}
	items := []Item{item("iris", "family", ""), item("ii", "family", ""), item("installed", "component", "1.0.0"), item("worn", "design", ""), item("not-worn", "design", ""), item("legacy", "component", ""), item("linked", "component", ""), item("in-tree", "family", "")}
	items[2]["reachReview"] = &ReachReview{Reason: "expanded"}
	ids, err := requiredPlugins(items, nil, worn, e.Shell, tree)
	if err != nil || !slices.Equal(ids, []string{"ii", "installed", "iris", "legacy", "worn"}) {
		t.Fatalf("selection: %v, %v", ids, err)
	}
	for _, flag := range []string{"orphan", "sourceOffline"} {
		items[0][flag] = true
		if _, err := requiredPlugins(items, nil, worn, e.Shell, tree); err == nil || !strings.Contains(err.Error(), "iris:") {
			t.Fatalf("required %s accepted: %v", flag, err)
		}
		delete(items[0], flag)
	}
	items[3]["reachReview"] = &ReachReview{Reason: "expanded"}
	if _, err := requiredPlugins(items, nil, worn, e.Shell, tree); err == nil || !strings.Contains(err.Error(), "permission review required (expanded)") {
		t.Fatalf("held design accepted: %v", err)
	}
	delete(items[3], "reachReview")
	if _, err := requiredPlugins(items, []Source{{Source: Official, Error: "offline"}}, worn, e.Shell, tree); err == nil {
		t.Fatal("offline official catalogue accepted")
	}
	writeFixture(t, filepath.Join(e.ConfigHome, "illogical-impulse", "config.json"), `invalid`)
	if _, err := e.wornPlugins(e.Shell); err == nil {
		t.Fatal("invalid config silently lost selections")
	}
}

func TestInstallerPluginPreparedBridge(t *testing.T) {
	e := transactionEnv(t)
	source := filepath.Join(t.TempDir(), "source")
	e.Sources = []string{source}
	data, hash := packageFixture(t, map[string]string{"plugin.json": `{"id":"fixture","kind":"family","version":"1.0.0"}`, "Panel.qml": "fixture"})
	writeFixture(t, filepath.Join(source, "fixture.tar.gz"), string(data))
	index, err := json.Marshal(map[string]any{"schema": 1, "name": "fixture", "items": []Item{{"id": "fixture", "kind": "family", "version": "1.0.0", "provides": "modules/fixture", "package": "fixture.tar.gz", "sha256": hash, "permissions": []string{}}}})
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(source, "index.json"), string(index))
	var out, stderr bytes.Buffer
	run := func(args ...string) (int, string) {
		t.Helper()
		out.Reset()
		stderr.Reset()
		return InstallerPluginsCommand(e, args, &out, &stderr), strings.TrimSpace(out.String())
	}
	if code, result := run("needed", e.Shell, t.TempDir()); code != 0 || result != "fixture" {
		t.Fatalf("needed %d %q: %s", code, result, stderr.String())
	}
	code, prepared := run("fetch", "3.2.0", "fixture")
	parts := strings.Split(prepared, "\t")
	if code != 0 || len(parts) != 2 || !installerTokenRE.MatchString(parts[0]) || !validInstallerRegistry(parts[1]) {
		t.Fatalf("fetch %d %q: %s", code, prepared, stderr.String())
	}
	if code, _ := run("install", parts[0], strings.Repeat("0", 64), "fixture"); code == 0 {
		t.Fatal("wrong registry accepted")
	}
	if code, registry := run("install", parts[0], parts[1], "fixture"); code != 0 || !validInstallerRegistry(registry) {
		t.Fatalf("install %d %q: %s", code, registry, stderr.String())
	}
	assertFixture(t, filepath.Join(e.Shell, "modules", "fixture", "Panel.qml"), "fixture")
}

func TestPluginListIncludesHyphenatedComponent(t *testing.T) {
	e := transactionEnv(t)
	e.Shell = t.TempDir()
	for _, id := range []string{"ii", "rest-mode-plus", "unsafe.name"} {
		writeFixture(t, filepath.Join(e.Shell, "modules", id, "plugin.json"), "{}")
	}
	if err := e.writeShellFiles(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(e.Shell, PluginList))
	if err != nil || string(b) != "ii\nrest-mode-plus\n" {
		t.Fatalf("unexpected startup list %q (%v)", b, err)
	}
}
