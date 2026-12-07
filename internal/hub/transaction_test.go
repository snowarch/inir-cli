package hub

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func transactionEnv(t *testing.T) *Env {
	t.Helper()
	d := t.TempDir()
	e := &Env{ConfigHome: filepath.Join(d, "config"), State: filepath.Join(d, "state"), Cache: filepath.Join(d, "cache"), Plugins: filepath.Join(d, "plugins"), Shell: filepath.Join(d, "shell"), Version: "3.2.0"}
	if err := os.MkdirAll(filepath.Join(e.Shell, "modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	return e
}

func writeFixture(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertFixture(t *testing.T, path, want string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil || string(b) != want {
		t.Fatalf("%s: got %q, %v; want %q", path, b, err, want)
	}
}

func packageFixture(t *testing.T, files map[string]string) ([]byte, string) {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for name, data := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Size: int64(len(data)), Mode: 0o644, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(b.Bytes())
	return b.Bytes(), hex.EncodeToString(hash[:])
}

func TestHubTransactionInstallUpdateRemove(t *testing.T) {
	e := transactionEnv(t)
	id := "my-panel"
	source := filepath.Join(t.TempDir(), "source")
	e.Sources = []string{source}
	settings := filepath.Join(e.ConfigHome, "inir", "config.json")
	options := filepath.Join(e.ConfigHome, "inir", "plugins", id+".json")
	const config = `{"panelFamily":"iris","unknown":{"chosen":false},"theme":"custom"}`
	const own = `{"position":0,"enabled":false,"name":""}`
	writeFixture(t, settings, config)
	writeFixture(t, options, own)
	index := func(version, native string, validChecksum bool) {
		data, hash := packageFixture(t, map[string]string{"plugin.json": native, "Panel.qml": version})
		if !validChecksum {
			hash = "bad"
		}
		writeFixture(t, filepath.Join(source, "package.tar.gz"), string(data))
		b, err := json.Marshal(map[string]any{"schema": 1, "name": "fixture", "items": []Item{{"id": id, "kind": "component", "version": version, "provides": "modules/" + id, "package": "package.tar.gz", "sha256": hash, "permissions": []any{}}}})
		if err != nil {
			t.Fatal(err)
		}
		writeFixture(t, filepath.Join(source, "index.json"), string(b))
		if result := e.syncSource(source); result.Error != "" {
			t.Fatal(result.Error)
		}
	}
	native := func(version string) string { return `{"id":"my-panel","kind":"component","version":"` + version + `"}` }
	index("1.0.0", native("1.0.0"), true)
	if _, err := e.Install([]string{id}); err != nil {
		t.Fatal(err)
	}
	target := e.target("component", id)
	link := filepath.Join(e.Shell, "modules", id)
	assertFixture(t, filepath.Join(target, "Panel.qml"), "1.0.0")
	assertVersion := func(version string) {
		t.Helper()
		if r := e.records()[id]; r.Version != version || r.Source != source {
			t.Fatalf("unexpected record: %+v", r)
		}
		if dest, err := os.Readlink(link); err != nil || dest != target {
			t.Fatalf("unexpected link: %s %v", dest, err)
		}
	}
	assertVersion("1.0.0")
	for _, tc := range []struct {
		native   string
		checksum bool
	}{{native("9.0.0"), true}, {native("1.1.0"), false}, {`{"id":"other-panel","kind":"component","version":"1.1.0"}`, true}} {
		index("1.1.0", tc.native, tc.checksum)
		if _, err := e.Update(nil); Code(err) != ExitIntegrity {
			t.Fatalf("invalid package accepted: %v", err)
		}
		assertFixture(t, filepath.Join(target, "Panel.qml"), "1.0.0")
		assertVersion("1.0.0")
	}
	index("1.1.0", native("1.1.0"), true)
	if _, err := e.Update(nil); err != nil {
		t.Fatal(err)
	}
	assertFixture(t, filepath.Join(target, "Panel.qml"), "1.1.0")
	assertVersion("1.1.0")
	if _, err := e.Remove([]string{id}); err != nil {
		t.Fatal(err)
	}
	if exists(target) || exists(link) || len(e.records()) != 0 || exists(e.transactionPath()) {
		t.Fatal("removal did not complete")
	}
	assertFixture(t, settings, config)
	assertFixture(t, options, own)
}

func TestHubTransactionRecovery(t *testing.T) {
	for _, mode := range []string{"before-swap", "after-backup", "after-install", "after-commit", "save-failure", "remove-failure", "fresh-failure"} {
		t.Run(mode, func(t *testing.T) {
			e := transactionEnv(t)
			id := "my-panel"
			kind, _ := KindOf("component")
			target := e.target(kind.Name, id)
			link := filepath.Join(e.Shell, "modules", id)
			records := map[string]Record{}
			if mode != "fresh-failure" {
				writeFixture(t, filepath.Join(target, "file"), "previous")
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
				records[id] = Record{Kind: kind.Name, Version: "1.0.0", Provides: "modules/" + id}
				if err := e.saveRecords(records); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				t.Fatal(err)
			}
			tmp, err := os.MkdirTemp(filepath.Dir(target), ".hub-"+id+"-")
			if err != nil {
				t.Fatal(err)
			}
			after := &Record{Kind: kind.Name, Version: "1.1.0", Provides: "modules/" + id, Requires: []string{}}
			if mode == "remove-failure" {
				after = nil
			} else {
				writeFixture(t, filepath.Join(tmp, "item", "file"), "candidate")
			}
			tx, err := e.beginTransaction(id, kind, tmp, records, after)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "save-failure" || mode == "remove-failure" || mode == "fresh-failure" {
				failure := errors.New("injected record write failure")
				if err := e.applyTransaction(tx, records, func(map[string]Record) error { return failure }); !errors.Is(err, failure) {
					t.Fatalf("unexpected persistence result: %v", err)
				}
			} else {
				if mode != "before-swap" {
					if err := os.Rename(target, filepath.Join(tmp, "old")); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "after-install" || mode == "after-commit" {
					if err := os.Rename(tx.staging(), target); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "after-commit" {
					records[id] = *after
					if err := e.saveRecords(records); err != nil {
						t.Fatal(err)
					}
				}
				unlock, err := e.lock()
				if err != nil {
					t.Fatal(err)
				}
				unlock()
			}
			if exists(e.transactionPath()) || exists(tmp) {
				t.Fatal("transaction was not recovered")
			}
			if mode == "fresh-failure" {
				if exists(target) || exists(link) || len(e.records()) != 0 {
					t.Fatal("failed first install left files or a record")
				}
				return
			}
			want, version := "previous", "1.0.0"
			if mode == "after-commit" {
				want, version = "candidate", "1.1.0"
			}
			assertFixture(t, filepath.Join(target, "file"), want)
			if e.records()[id].Version != version {
				t.Fatal("package and installed record disagree")
			}
			if dest, err := os.Readlink(link); err != nil || dest != target {
				t.Fatalf("managed link not restored: %s %v", dest, err)
			}
		})
	}
}

func TestHubSourceIdentityAndCorruptRecords(t *testing.T) {
	e := transactionEnv(t)
	id := "my-panel"
	first, second := filepath.Join(t.TempDir(), "first"), filepath.Join(t.TempDir(), "second")
	for _, src := range []string{first, second} {
		writeFixture(t, filepath.Join(src, "index.json"), `{"schema":1,"items":[{"id":"my-panel","kind":"component","version":"1.1.0","provides":"modules/my-panel","package":"unused"}]}`)
	}
	writeFixture(t, filepath.Join(e.target("component", id), "file"), "previous")
	if err := e.saveRecords(map[string]Record{id: {Kind: "component", Version: "1.0.0", Source: second, Provides: "modules/" + id, Authors: []string{"alice"}, Page: "https://github.com/alice/hub/tree/main/components/my-panel"}}); err != nil {
		t.Fatal(err)
	}
	e.Sources = []string{first, second}
	raw, _ := e.Catalogue(0)
	if len(raw) != 1 || str(raw[0], "source") != second {
		t.Fatalf("installed source lost to same id: %v", raw)
	}
	e.Sources = []string{first}
	raw, _ = e.Catalogue(0)
	items := e.Annotate(raw)
	if len(items) != 1 || items[0]["orphan"] != true || items[0]["update"] != false {
		t.Fatalf("removed source was silently substituted: %v", items)
	}
	if got, ok := items[0]["authors"].([]string); !ok || len(got) != 1 || got[0] != "alice" || str(items[0], "page") != "https://github.com/alice/hub/tree/main/components/my-panel" {
		t.Fatalf("installed attribution was lost: %v", items[0])
	}
	if _, err := e.Update(nil); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(e.State, "installed.json")
	const invalid = `{"schema":1,"items":{"my-panel":{"kind":"component","version":"1.0.0"},"broken":{"version":"bad"}}}`
	writeFixture(t, path, invalid)
	if _, err := e.Remove([]string{id}); Code(err) != ExitIntegrity {
		t.Fatalf("corrupt record accepted: %v", err)
	}
	assertFixture(t, path, invalid)
	assertFixture(t, filepath.Join(e.target("component", id), "file"), "previous")
}
