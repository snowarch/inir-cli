package prebuilt

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"
)

func runtimeArchive(t *testing.T, entries ...testEntry) []byte {
	t.Helper()
	var data bytes.Buffer
	gz := gzip.NewWriter(&data)
	tr := tar.NewWriter(gz)
	for _, entry := range entries {
		kind := entry.kind
		if kind == 0 {
			kind = tar.TypeReg
		}
		if err := tr.WriteHeader(&tar.Header{Name: entry.name, Mode: 0755, Typeflag: kind, Linkname: entry.link, Size: int64(len(entry.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tr.Write([]byte(entry.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func runtimeFixture(t *testing.T) (Options, map[string][]byte) {
	t.Helper()
	dir := t.TempDir()
	o := Options{DataHome: filepath.Join(dir, "data"), Pins: filepath.Join(dir, "pins.json"), From: filepath.Join(dir, "mirror")}
	archives := map[string][]byte{
		"runtime.tar.gz": runtimeArchive(t, testEntry{name: "bundle/bin/qs", body: "#!/bin/sh\necho fixture\n"}, testEntry{name: "bundle/lib/data", body: "runtime data"}),
		"accel.tar.gz":   runtimeArchive(t, testEntry{name: "bundle/inir-accel", body: "#!/bin/sh\nexit 0\n"}),
	}
	pins := Manifest{Parts: map[string]Part{
		"qs-rs":      {Dest: "runtime", Version: "1", File: "runtime.tar.gz", Sha256: fmtHash(archives["runtime.tar.gz"])},
		"inir-accel": {Dest: "accel", Version: "1", File: "accel.tar.gz", Sha256: fmtHash(archives["accel.tar.gz"])},
	}}
	data, _ := json.Marshal(pins)
	put(t, o.Pins, data, 0644)
	for name, data := range archives {
		put(t, filepath.Join(o.From, name), data, 0644)
	}
	for _, dest := range []string{"runtime", "accel"} {
		exe := "inir-accel"
		if dest == "runtime" {
			exe = "bin/qs"
		}
		put(t, filepath.Join(o.DataHome, "inir", dest, "old", exe), []byte("old generation"), 0755)
		if err := os.Symlink("old", filepath.Join(o.DataHome, "inir", dest, "current")); err != nil {
			t.Fatal(err)
		}
	}
	return o, archives
}

func assertCurrent(t *testing.T, o Options, want string) {
	t.Helper()
	for _, dest := range []string{"runtime", "accel"} {
		got, err := os.Readlink(filepath.Join(o.DataHome, "inir", dest, "current"))
		if err != nil || got != want {
			t.Fatalf("%s current=%q %v, want %q", dest, got, err, want)
		}
	}
}

func TestRuntimeStageActivateRepairRollback(t *testing.T) {
	o, _ := runtimeFixture(t)
	ctx := context.Background()
	if err := Fetch(ctx, o); err != nil {
		t.Fatal(err)
	}
	assertCurrent(t, o, "old")
	if err := Activate(ctx, o); err != nil {
		t.Fatal(err)
	}
	assertCurrent(t, o, "1")
	if behind, err := Behind(o); err != nil || len(behind) != 0 {
		t.Fatalf("healthy generations: %v %v", behind, err)
	}
	if err := VerifyActive(o.DataHome); err != nil {
		t.Fatal(err)
	}
	from := o.From
	o.From = filepath.Join(t.TempDir(), "offline")
	if err := Fetch(ctx, o); err != nil {
		t.Fatalf("offline repeat: %v", err)
	}
	file := filepath.Join(o.DataHome, "inir/runtime/1/lib/data")
	put(t, file, []byte("damaged"), 0755)
	if behind, err := Behind(o); err != nil || len(behind) != 1 {
		t.Fatalf("undetected damaged generation: %v %v", behind, err)
	}
	if err := VerifyActive(o.DataHome); err == nil {
		t.Fatal("Doctor integrity accepted damaged content")
	}
	if err := Activate(ctx, o); err == nil {
		t.Fatal("activation trusted a stale marker")
	}
	if err := Fetch(ctx, o); !errors.Is(err, ErrDownload) {
		t.Fatalf("offline damaged repair: %v", err)
	}
	o.From = from
	if err := Fetch(ctx, o); err == nil || !strings.Contains(err.Error(), "active") {
		t.Fatalf("moved active runtime: %v", err)
	}
	assertCurrent(t, o, "1")
	links := filepath.Join(t.TempDir(), "links")
	put(t, links, []byte("runtime old\naccel absent\n"), 0600)
	if err := RestoreLinks(ctx, o, links, false); err == nil {
		t.Fatal("accepted missing rollback target")
	}
	assertCurrent(t, o, "1")
	put(t, links, []byte("runtime old\naccel old\n"), 0600)
	if err := RestoreLinks(ctx, o, links, false); err != nil {
		t.Fatal(err)
	}
	assertCurrent(t, o, "old")
	if err := Fetch(ctx, o); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(file)
	if string(data) != "runtime data" {
		t.Fatalf("inactive repair: %s", data)
	}
	if err := Activate(ctx, o); err != nil {
		t.Fatal(err)
	}
	assertCurrent(t, o, "1")
}

func TestStagedGenerationCrashRecovery(t *testing.T) {
	for _, published := range []bool{false, true} {
		t.Run(fmt.Sprint(published), func(t *testing.T) {
			dir := t.TempDir()
			put(t, filepath.Join(dir, "1/bin/qs"), []byte("old"), 0755)
			put(t, filepath.Join(dir, ".inir-stage-test/unpacked/bin/qs"), []byte("new"), 0755)
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			before, _ := root.Stat("1")
			prepared, _ := root.Stat(".inir-stage-test/unpacked")
			pending := stagedBundle{"1", ".inir-stage-test", directoryIdentity(before), directoryIdentity(prepared)}
			data, _ := json.Marshal(pending)
			put(t, filepath.Join(dir, ".inir-stage-1.json"), data, 0600)
			if published {
				fd, err := root.Open(".")
				if err != nil {
					t.Fatal(err)
				}
				defer fd.Close()
				if err := unix.Renameat2(int(fd.Fd()), ".inir-stage-test/unpacked", int(fd.Fd()), "1", unix.RENAME_EXCHANGE); err != nil {
					t.Fatal(err)
				}
			}
			if err := recoverBundle(root, ".inir-stage-1.json"); err != nil {
				t.Fatal(err)
			}
			want := "old"
			if published {
				want = "new"
			}
			got, _ := root.ReadFile("1/bin/qs")
			if string(got) != want {
				t.Fatalf("recovered %s, want %s", got, want)
			}
			if _, err := root.Lstat(".inir-stage-test"); !os.IsNotExist(err) {
				t.Fatal("staging residue after recovery")
			}
			if err := recoverBundle(root, ".inir-stage-1.json"); err != nil {
				t.Fatal("recovery not idempotent", err)
			}
		})
	}
}

func TestRuntimeRejectsUnsafeArchiveAndPinChange(t *testing.T) {
	for _, extra := range []testEntry{
		{name: "bundle/../escape", body: "no"},
		{name: "bundle/lib/link", kind: tar.TypeSymlink, link: "../../../outside"},
		{name: "bundle/bin/qs", body: "duplicate"},
	} {
		o, _ := runtimeFixture(t)
		bad := runtimeArchive(t, testEntry{name: "bundle/bin/qs", body: "qs"}, extra)
		pins, _, _ := ReadManifest(o.Pins)
		part := pins.Parts["qs-rs"]
		part.Sha256 = fmtHash(bad)
		pins.Parts["qs-rs"] = part
		data, _ := json.Marshal(pins)
		put(t, o.Pins, data, 0644)
		put(t, filepath.Join(o.From, "runtime.tar.gz"), bad, 0644)
		if err := Fetch(context.Background(), o); err == nil {
			t.Fatalf("accepted %s", extra.name)
		}
		assertCurrent(t, o, "old")
	}
	o, archives := runtimeFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		put(t, o.Pins, []byte("{}"), 0644)
		_, _ = w.Write(archives[strings.TrimPrefix(r.URL.Path, "/")])
	}))
	defer server.Close()
	o.From = server.URL
	if err := Fetch(context.Background(), o); err == nil {
		t.Fatal("accepted changed pins")
	}
	assertCurrent(t, o, "old")
}

func TestRuntimeConcurrentFetchAndPackageStore(t *testing.T) {
	o, archives := runtimeFixture(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write(archives[strings.TrimPrefix(r.URL.Path, "/")])
	}))
	defer server.Close()
	o.From = server.URL
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if err := Fetch(context.Background(), o); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if requests.Load() != 2 {
		t.Fatalf("duplicate fetches: %d", requests.Load())
	}
	store := filepath.Join(o.DataHome, "inir")
	o.DataHome = filepath.Join(t.TempDir(), "package-data")
	o.Store = store
	if err := Fetch(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := Activate(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	assertCurrent(t, o, "1")
	if target, _ := os.Readlink(filepath.Join(o.DataHome, "inir/runtime/1")); target != filepath.Join(store, "runtime/1") {
		t.Fatal(target)
	}
	// An unavailable optional package feature cannot cause downloads into
	// the store or block activation of its otherwise usable parent runtime.
	pins, _, err := ReadManifest(o.Pins)
	if err != nil {
		t.Fatal(err)
	}
	pins.Parts["qs-rs-webengine"] = Part{Dest: "runtime", With: "qs-rs", File: "absent-addon.tar.gz", Sha256: fmtHash([]byte("addon"))}
	data, _ := json.Marshal(pins)
	put(t, o.Pins, data, 0644)
	o.Want = "qs-rs-webengine"
	var notices bytes.Buffer
	o.Out = &notices
	if err := Fetch(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := Activate(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if notices.Len() == 0 {
		t.Fatal("missing package feature was silently accepted")
	}
}

func TestRuntimeLinkRecoveryAndForeignEdits(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		t.Run(fmt.Sprint(foreign), func(t *testing.T) {
			o, _ := runtimeFixture(t)
			if err := Fetch(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			home, err := openPrebuiltHome(o)
			if err != nil {
				t.Fatal(err)
			}
			defer home.Close()
			tx := linkTransaction{Schema: 1, Changes: []linkChange{{"runtime", "old", "1"}, {"accel", "old", "1"}}}
			data, _ := json.Marshal(tx)
			put(t, filepath.Join(home.Name(), linksJournal), data, 0600)
			if err := setLink(home, tx.Changes[0]); err != nil {
				t.Fatal(err)
			}
			if _, err := Links(o); err == nil {
				t.Fatal("snapshot captured an interrupted runtime transaction")
			}
			if foreign {
				if err := setLink(home, linkChange{"runtime", "1", "foreign"}); err != nil {
					t.Fatal(err)
				}
			}
			err = recoverLinks(home)
			if foreign {
				if err == nil {
					t.Fatal("overwrote foreign link")
				}
				if target, _ := home.Readlink("runtime/current"); target != "foreign" {
					t.Fatal(target)
				}
				if _, err := home.Stat(linksJournal); err != nil {
					t.Fatal("lost recovery journal")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				assertCurrent(t, o, "old")
			}
		})
	}
	o, _ := runtimeFixture(t)
	if err := Fetch(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	home, _ := openPrebuiltHome(o)
	defer home.Close()
	calls := 0
	err := publishLinks(context.Background(), home, []linkChange{{"runtime", "old", "1"}, {"accel", "old", "1"}}, func() error {
		calls++
		if calls == 3 {
			return errors.New("interrupted")
		}
		return nil
	})
	if err == nil {
		t.Fatal("accepted interrupted publication")
	}
	assertCurrent(t, o, "old")
}

func TestVerifiedExternalFile(t *testing.T) {
	dir := t.TempDir()
	archive := runtimeArchive(t, testEntry{name: "bin/tool", body: "#!/bin/sh\nexit 0\n"})
	source := filepath.Join(dir, "release.tar.gz")
	put(t, source, archive, 0644)
	o := FileOptions{URL: "file://" + source, SHA256: fmtHash(archive), Target: filepath.Join(dir, "local/bin/tool"), Member: "bin/tool", Mode: 0755, Marker: filepath.Join(dir, "providers/tool"), Identity: "1:" + fmtHash(archive)}
	if _, err := InstallFile(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	if changed, err := InstallFile(context.Background(), o); err != nil || changed {
		t.Fatalf("offline repeat: %v %v", changed, err)
	}
	put(t, o.Target, []byte("damaged"), 0755)
	if _, err := InstallFile(context.Background(), o); err == nil {
		t.Fatal("trusted stale receipt")
	}
	data, _ := os.ReadFile(o.Target)
	if string(data) != "damaged" {
		t.Fatal("failed download changed target")
	}
	put(t, source, archive, 0644)
	if _, err := InstallFile(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(o.Target); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(dir, "outside")
	put(t, outside, []byte("personal"), 0644)
	if err := os.Symlink(outside, o.Target); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallFile(context.Background(), o); err == nil {
		t.Fatal("followed target symlink")
	}
	data, _ = os.ReadFile(outside)
	if string(data) != "personal" {
		t.Fatal("changed external target")
	}
}

func TestGitArchiveRoot(t *testing.T) {
	// git archive emits the revision as a global PAX record before the root.
	dir := t.TempDir()
	file := filepath.Join(dir, "source.tar")
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	w := tar.NewWriter(f)
	for _, h := range []*tar.Header{
		{Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "revision"}},
		{Name: "theme/links/alias.svg", Typeflag: tar.TypeSymlink, Linkname: "icon.svg"},
		{Name: "theme/", Typeflag: tar.TypeDir, Mode: 0755},
		{Name: "theme/install.sh", Typeflag: tar.TypeReg, Mode: 0755, Size: 2},
	} {
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = w.Write([]byte("ok")); err != nil {
		t.Fatal(err)
	}
	if err = errors.Join(w.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err = unpackArchive(t.Context(), file, root, 1, true); err != nil {
		t.Fatal(err)
	}
	if dest, err := root.Readlink("links/alias.svg"); err != nil || dest != "icon.svg" {
		t.Fatalf("alias: %q %v", dest, err)
	}
	strict, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer strict.Close()
	if _, err = extractArchive(t.Context(), file, strict, 1); err == nil || !strings.Contains(err.Error(), "broken archive link") {
		t.Fatalf("runtime must reject missing targets: %v", err)
	}
	if data, err := root.ReadFile("install.sh"); err != nil || string(data) != "ok" {
		t.Fatalf("install script: %q %v", data, err)
	}
}
