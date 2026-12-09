package hub

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func widgetFixture(t *testing.T, id, version string) map[string]string {
	t.Helper()
	return map[string]string{
		"widget.json": `{"name":"` + id + `","version":"` + version + `","main":"Main.qml","service":"Service.qml"}`,
		"Main.qml":    "import QtQuick\nItem {}\n",
		"Service.qml": "import QtQuick\nQtObject {}\n",
	}
}

func writeWidget(t *testing.T, e *Env, id, version string) {
	t.Helper()
	for name, body := range widgetFixture(t, id, version) {
		writeFixture(t, filepath.Join(e.widgetsDir(), id, name), body)
	}
}

func indexWidget(t *testing.T, e *Env, id, version string) {
	t.Helper()
	if len(e.Sources) == 0 {
		e.Sources = []string{t.TempDir()}
	}
	source := e.Sources[0]
	data, hash := packageFixture(t, widgetFixture(t, id, version))
	writeFixture(t, filepath.Join(source, "widget.tar.gz"), string(data))
	b, err := json.Marshal(map[string]any{"schema": 1, "name": "fixture", "items": []Item{{"id": id, "kind": "widget", "version": version, "package": "widget.tar.gz", "sha256": hash, "permissions": []any{}}}})
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(source, "index.json"), string(b))
	if result := e.syncSource(source); result.Error != "" {
		t.Fatal(result.Error)
	}
}

func TestWidgetLifecycle(t *testing.T) {
	e := transactionEnv(t)
	runtime := t.TempDir()
	if err := os.Chmod(runtime, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	pid := strconv.Itoa(os.Getpid())
	config := filepath.Join(e.ConfigHome, "inir", "config.json")
	const userConfig = `{"background":{"widgets":{"custom":{"my-widget":{"enable":false,"x":0,"label":"","extra":{"mine":true}}}}},"iris":{"bar":{"rightModules":["custom:my-widget"]}}}`
	writeFixture(t, config, userConfig)
	writeWidget(t, e, "local-widget", "1.0")
	indexWidget(t, e, "my-widget", "1.0.0")
	if _, err := e.Install([]string{"my-widget"}); err != nil {
		t.Fatal(err)
	}
	scan := func(session string, force bool) map[string]widgetEntry {
		t.Helper()
		r, err := e.ScanWidgets(pid, session, force)
		if err != nil || len(r.Issues) != 0 {
			t.Fatalf("scan: %+v %v", r, err)
		}
		out := map[string]widgetEntry{}
		for _, item := range r.Entries {
			out[item.ID] = item
		}
		return out
	}
	first := scan("1", false)
	if len(first) != 2 || !first["my-widget"].Managed || first["local-widget"].Managed {
		t.Fatal(first)
	}
	second := scan("2", false)
	if first["my-widget"].Load == second["my-widget"].Load {
		t.Fatal("engines share a URL")
	}
	for range 3 {
		got := scan("1", false)
		if got["my-widget"].Load != first["my-widget"].Load || got["local-widget"].Load != first["local-widget"].Load {
			t.Fatal("unchanged widget reloaded")
		}
	}
	indexWidget(t, e, "my-widget", "1.1.0")
	if _, err := e.Update(nil); err != nil {
		t.Fatal(err)
	}
	updated := scan("1", false)
	if updated["my-widget"].Load == first["my-widget"].Load || updated["local-widget"].Load != first["local-widget"].Load {
		t.Fatal("update invalidated wrong widget")
	}
	assertFixture(t, filepath.Join(updated["my-widget"].Load, "widget.json"), widgetFixture(t, "my-widget", "1.1.0")["widget.json"])
	if _, err := e.UndoPrevious(); err != nil {
		t.Fatal(err)
	}
	restored := scan("1", false)
	if restored["my-widget"].Load == updated["my-widget"].Load || restored["my-widget"].Load == first["my-widget"].Load || restored["local-widget"].Load != first["local-widget"].Load {
		t.Fatal("rollback reused retired URL")
	}
	forced := scan("1", true)
	if forced["local-widget"].Load == first["local-widget"].Load {
		t.Fatal("manual reload did not invalidate source")
	}
	if _, err := os.Stat(second["my-widget"].Load); err != nil {
		t.Fatal("other engine lost its load path", err)
	}
	if _, err := e.RemoveWidget("my-widget"); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.records()["my-widget"]; ok {
		t.Fatal("managed removal left registry entry")
	}
	if _, ok := scan("1", false)["my-widget"]; ok {
		t.Fatal("removed widget still present")
	}
	if _, err := e.Install([]string{"my-widget"}); err != nil {
		t.Fatal(err)
	}
	again := scan("1", false)
	if again["my-widget"].Load == updated["my-widget"].Load {
		t.Fatal("reinstall reused retired URL")
	}
	assertFixture(t, config, userConfig)
}

func TestLocalWidgetMutation(t *testing.T) {
	e := transactionEnv(t)
	manifest := `{"name":"Local","version":"1.0","main":"Local.qml"}`
	source := "import QtQuick\nItem {}\n"
	face := filepath.Join(t.TempDir(), "Face.qml")
	writeFixture(t, face, source)
	for _, id := range []string{"../escape", "bad.name", "x;touch", "constructor", "2invalid"} {
		if err := e.CreateWidget(id, manifest, source, nil); err == nil {
			t.Fatalf("accepted %q", id)
		}
	}
	if err := e.CreateWidget("local", manifest, source, []string{face}); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(e.widgetsDir(), "local")
	assertFixture(t, filepath.Join(target, "Local.qml"), source)
	assertFixture(t, filepath.Join(target, "Face.qml"), source)
	if err := e.CreateWidget("local", manifest, "different", nil); err == nil {
		t.Fatal("overwrote existing widget")
	}
	assertFixture(t, filepath.Join(target, "Local.qml"), source)
	if err := e.CreateWidget("failed", manifest, source, []string{face, face}); err == nil || exists(filepath.Join(e.widgetsDir(), "failed")) {
		t.Fatal("partial scaffold published")
	}
	if err := e.CreateWidget("failed", `{"main":"../escape.qml"}`, source, nil); err == nil {
		t.Fatal("unsafe main path")
	}
	if err := e.CreateWidget("failed", manifest, source, []string{filepath.Join(t.TempDir(), "missing.qml")}); err == nil || exists(filepath.Join(e.widgetsDir(), "failed")) {
		t.Fatal("missing face published")
	}
	result, err := e.RemoveWidget("local")
	if err != nil || result.Managed || result.Undo == "" || exists(target) {
		t.Fatalf("remove %+v %v", result, err)
	}
	if err = e.CreateWidget("local", manifest, "replacement", nil); err != nil {
		t.Fatal(err)
	}
	if err = e.FinishWidgetRemoval("local", result.Undo, true); err == nil {
		t.Fatal("undo clobbered replacement")
	}
	assertFixture(t, filepath.Join(target, "Local.qml"), "replacement")
	assertFixture(t, filepath.Join(e.widgetsDir(), result.Undo, "widget", "Local.qml"), source)
	replacement, err := e.RemoveWidget("local")
	if err != nil {
		t.Fatal(err)
	}
	if err = e.FinishWidgetRemoval("local", result.Undo, true); err != nil {
		t.Fatal(err)
	}
	assertFixture(t, filepath.Join(target, "Local.qml"), source)
	if err = e.FinishWidgetRemoval("other", replacement.Undo, false); err == nil {
		t.Fatal("discard accepted wrong identity")
	}
	if err = e.FinishWidgetRemoval("local", replacement.Undo, false); err != nil {
		t.Fatal(err)
	}
	example := t.TempDir()
	writeFixture(t, filepath.Join(example, "widget.json"), manifest)
	writeFixture(t, filepath.Join(example, "Local.qml"), source)
	if err = e.InstallExampleWidget(example); err != nil {
		t.Fatal(err)
	}
	if err = e.InstallExampleWidget(example); err == nil {
		t.Fatal("example overwrote existing folder")
	}
	dirs, err := os.ReadDir(e.widgetsDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if strings.HasPrefix(d.Name(), ".local-") {
			t.Fatal("left temporary widget", d.Name())
		}
	}
}

func TestWidgetScanFailureAndLegacyNames(t *testing.T) {
	e := transactionEnv(t)
	runtime := t.TempDir()
	if err := os.Chmod(runtime, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	pid := strconv.Itoa(os.Getpid())
	writeWidget(t, e, "Local_1", "1.0")
	writeFixture(t, filepath.Join(e.widgetsDir(), ".local-create-123", "widget.json"), `{}`)
	writeFixture(t, filepath.Join(e.widgetsDir(), "bad", "widget.json"), "{")
	first, err := e.ScanWidgets(pid, "1", false)
	if err != nil || len(first.Entries) != 1 || len(first.Issues) != 1 {
		t.Fatalf("scan: %+v %v", first, err)
	}
	old := first.Entries[0].Load
	state := filepath.Join(filepath.Dir(filepath.Dir(old)), "state.json")
	before, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(e.State, "installed.json"), "{")
	if _, err = e.ScanWidgets(pid, "1", true); err == nil {
		t.Fatal("invalid registry accepted")
	}
	assertFixture(t, state, string(before))
	if _, err = os.Stat(old); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(e.State, "installed.json")); err != nil {
		t.Fatal(err)
	}
	base := filepath.Dir(filepath.Dir(filepath.Dir(old)))
	dead := filepath.Join(base, "p999999999-1-1")
	if err = os.Mkdir(dead, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = e.ScanWidgets(pid, "1", false); err != nil {
		t.Fatal(err)
	}
	if exists(dead) {
		t.Fatal("stale dead loader not cleaned")
	}
	if _, err = e.ScanWidgets("../1", "1", false); err == nil {
		t.Fatal("unsafe session")
	}
}
