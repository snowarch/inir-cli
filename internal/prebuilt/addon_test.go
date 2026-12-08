package prebuilt

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type testEntry struct {
	name, body, link string
	kind             byte
}

func addonArchive(t *testing.T, extra ...testEntry) []byte {
	t.Helper()
	entries := []testEntry{
		{name: "bundle/qml/QtWebEngine/qmldir", body: "module QtWebEngine\n"},
		{name: "bundle/qml/QtWebChannel/qmldir", body: "module QtWebChannel\n"},
		{name: "bundle/lib/libQt6WebEngineCore.so.6", body: "shared library"},
		{name: "bundle/libexec/QtWebEngineProcess", body: "#!/bin/sh\nexit 0\n"},
		{name: "bundle/libexec/qt.conf", body: "[Paths]\nPrefix=..\n"},
		{name: "bundle/resources/qtwebengine_resources.pak", body: "resource"},
	}
	entries = append(entries, extra...)
	var data bytes.Buffer
	gz := gzip.NewWriter(&data)
	tr := tar.NewWriter(gz)
	for _, entry := range entries {
		kind := entry.kind
		if kind == 0 {
			kind = tar.TypeReg
		}
		mode := int64(0644)
		if strings.HasSuffix(entry.name, "/QtWebEngineProcess") {
			mode = 0755
		}
		h := &tar.Header{Name: entry.name, Mode: mode, Typeflag: kind, Linkname: entry.link, Size: int64(len(entry.body))}
		if err := tr.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tr, entry.body); err != nil {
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

func put(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
}

func addonFixture(t *testing.T, archive []byte) (Options, string, string) {
	t.Helper()
	temp := t.TempDir()
	o := Options{Pins: filepath.Join(temp, "installed/sdata/prebuilt.json"), DataHome: filepath.Join(temp, "data"), From: filepath.Join(temp, "mirror")}
	parent := strings.Repeat("a", 64)
	pins := Manifest{Parts: map[string]Part{
		"qs-rs":           {Dest: "runtime", Version: "1", Sha256: parent},
		"qs-rs-webengine": {Dest: "runtime", With: "qs-rs", File: "addon.tar.gz", Sha256: fmtHash(archive), When: "feature.enabled"},
	}}
	data, _ := json.Marshal(pins)
	put(t, o.Pins, data, 0644)
	put(t, filepath.Join(o.From, "addon.tar.gz"), archive, 0644)
	dir := filepath.Join(o.DataHome, "inir/runtime/1")
	put(t, filepath.Join(dir, ".sha256"), []byte(parent+"\n"), 0644)
	put(t, filepath.Join(dir, "bin/qs"), []byte("original parent runtime"), 0755)
	put(t, filepath.Join(dir, "personal/data"), []byte("personal data"), 0600)
	if err := os.Chmod(filepath.Join(dir, "personal"), 0700); err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(filepath.Dir(dir), "current")
	if err := os.Symlink("1", current); err != nil {
		t.Fatal(err)
	}
	return o, dir, current
}

func fmtHash(data []byte) string {
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum)
}

func assertClean(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".qs-rs-webengine-") || entry.Name() == journalName {
			t.Fatalf("left an add-on transaction: %s", entry.Name())
		}
	}
}

func TestPinnedAddonInstallRepairAndOfflineRepeat(t *testing.T) {
	o, dir, current := addonFixture(t, addonArchive(t))
	openParent, err := os.Open(filepath.Join(dir, "bin/qs"))
	if err != nil {
		t.Fatal(err)
	}
	defer openParent.Close()
	info, _ := os.Stat(filepath.Join(dir, "bin/qs"))
	if changed, err := InstallAddon(context.Background(), o, "qs-rs-webengine"); err != nil || !changed {
		t.Fatalf("install: %v %v", changed, err)
	}
	data, _ := io.ReadAll(openParent)
	if string(data) != "original parent runtime" {
		t.Fatal("changed an already open parent executable")
	}
	runningPath, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", openParent.Fd()))
	if err != nil || runningPath != filepath.Join(dir, "bin/qs") {
		t.Fatalf("moved the running runtime executable: %q %v", runningPath, err)
	}
	if got, _ := os.Readlink(current); got != "1" {
		t.Fatal("switched runtime generation")
	}
	for name, want := range map[string]string{"bin/qs": "original parent runtime", "personal/data": "personal data", ".sha256": strings.Repeat("a", 64) + "\n"} {
		got, _ := os.ReadFile(filepath.Join(dir, name))
		if string(got) != want {
			t.Fatalf("changed parent file %s: %q", name, got)
		}
	}
	after, _ := os.Stat(filepath.Join(dir, "bin/qs"))
	personal, _ := os.Stat(filepath.Join(dir, "personal"))
	if !after.ModTime().Equal(info.ModTime()) || after.Mode().Perm() != 0755 || personal.Mode().Perm() != 0700 {
		t.Fatal("changed original permissions or file timestamp")
	}
	if !FilesPresent("qs-rs-webengine", dir) {
		t.Fatal("missing installed files")
	}
	if err := os.Rename(filepath.Join(o.From, "addon.tar.gz"), filepath.Join(o.From, "offline")); err != nil {
		t.Fatal(err)
	}
	if changed, err := InstallAddon(context.Background(), o, "qs-rs-webengine"); err != nil || changed {
		t.Fatalf("offline repeat: %v %v", changed, err)
	}
	if err := os.Remove(filepath.Join(dir, "libexec/QtWebEngineProcess")); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallAddon(context.Background(), o, "qs-rs-webengine"); !errors.Is(err, ErrDownload) {
		t.Fatalf("damaged offline install: %v", err)
	}
	if err := os.Rename(filepath.Join(o.From, "offline"), filepath.Join(o.From, "addon.tar.gz")); err != nil {
		t.Fatal(err)
	}
	if changed, err := InstallAddon(context.Background(), o, "qs-rs-webengine"); err != nil || !changed || !FilesPresent("qs-rs-webengine", dir) {
		t.Fatalf("repair: %v %v", changed, err)
	}
	assertClean(t, dir)
}

func TestAddonRefusesArchiveAndParentDamage(t *testing.T) {
	for _, test := range []struct {
		name  string
		entry testEntry
	}{
		{"escape", testEntry{name: "bundle/../../outside", body: "bad"}},
		{"absolute", testEntry{name: "/bundle/lib/outside", body: "bad"}},
		{"parent-executable", testEntry{name: "bundle/bin/qs", body: "bad"}},
		{"parent-runtime", testEntry{name: "bundle/libexec/qs", body: "bad"}},
		{"parent-library", testEntry{name: "bundle/lib/libQt6Core.so.6", body: "bad"}},
		{"parent-marker", testEntry{name: "bundle/.sha256", body: "bad"}},
		{"duplicate", testEntry{name: "bundle/libexec/qt.conf", body: "bad"}},
		{"symlink", testEntry{name: "bundle/lib/foreign", kind: tar.TypeSymlink, link: "/outside"}},
		{"hardlink", testEntry{name: "bundle/lib/foreign", kind: tar.TypeLink, link: "bundle/bin/qs"}},
		{"other-root", testEntry{name: "elsewhere/lib/extra", body: "bad"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			o, dir, _ := addonFixture(t, addonArchive(t, test.entry))
			root, _ := os.OpenRoot(filepath.Dir(dir))
			defer root.Close()
			before, _ := versionIdentity(root, "1")
			if _, err := InstallAddon(context.Background(), o, "qs-rs-webengine"); err == nil {
				t.Fatal("accepted invalid archive")
			}
			if after, _ := versionIdentity(root, "1"); after != before {
				t.Fatal("changed the parent before validating the archive")
			}
			assertClean(t, dir)
		})
	}
	for _, damage := range []string{"checksum", "marker", "generation", "linked-directory", "store", "disabled"} {
		t.Run(damage, func(t *testing.T) {
			o, dir, current := addonFixture(t, addonArchive(t))
			switch damage {
			case "checksum":
				put(t, filepath.Join(o.From, "addon.tar.gz"), []byte("bad"), 0644)
			case "marker":
				put(t, filepath.Join(dir, ".sha256"), []byte("another build"), 0644)
			case "generation":
				os.Remove(current)
				os.Symlink("2", current)
			case "linked-directory":
				other := filepath.Join(o.DataHome, "personal-libraries")
				put(t, filepath.Join(other, "sentinel"), []byte("keep"), 0644)
				os.Symlink(other, filepath.Join(dir, "lib"))
			case "store":
				o.Store = "/package/store"
			case "disabled":
				o.Disabled = true
			}
			if _, err := InstallAddon(context.Background(), o, "qs-rs-webengine"); err == nil {
				t.Fatal("accepted incompatible target")
			}
			if _, err := os.Lstat(filepath.Join(dir, ".qs-rs-webengine.sha256")); !os.IsNotExist(err) {
				t.Fatal("published a marker on failure")
			}
			assertClean(t, dir)
		})
	}
}

func TestAddonDetectsConcurrentGenerationAndPinChanges(t *testing.T) {
	for _, change := range []string{"generation", "pins"} {
		t.Run(change, func(t *testing.T) {
			archive := addonArchive(t)
			o, dir, current := addonFixture(t, archive)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if change == "generation" {
					os.Remove(current)
					os.Symlink("2", current)
				} else {
					os.WriteFile(o.Pins, []byte("{}"), 0644)
				}
				w.Write(archive)
			}))
			defer server.Close()
			o.From = server.URL
			if _, err := InstallAddon(context.Background(), o, "qs-rs-webengine"); err == nil {
				t.Fatal("ignored a changed installation during download")
			}
			if FilesPresent("qs-rs-webengine", dir) {
				t.Fatal("installed into a changed generation")
			}
			assertClean(t, dir)
		})
	}
}

func TestAddonConcurrentRepairsShareOneDownload(t *testing.T) {
	archive := addonArchive(t)
	o, dir, _ := addonFixture(t, archive)
	started, release := make(chan struct{}), make(chan struct{})
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
			<-release
		}
		w.Write(archive)
	}))
	defer server.Close()
	o.From = server.URL
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, err := InstallAddon(ctx, o, "qs-rs-webengine")
			results <- err
		}()
		if i == 0 {
			<-started
		}
	}
	close(release)
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	if requests.Load() != 1 {
		t.Fatalf("made %d downloads", requests.Load())
	}
	assertClean(t, dir)
}

func TestAddonRecoversInterruptedPreparationAndActivation(t *testing.T) {
	for _, phase := range []string{"download", "prepared", "partial", "activated", "committed", "cleanup", "changed"} {
		t.Run(phase, func(t *testing.T) {
			archive := addonArchive(t)
			_, version, _ := addonFixture(t, archive)
			oldCore := filepath.Join(version, "lib/libQt6WebEngineCore.so.6")
			put(t, oldCore, []byte("original library"), 0644)
			root, err := os.OpenRoot(version)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			dir, _ := root.Open(".")
			defer dir.Close()
			before, _ := root.Stat(".")
			p := pending{Temp: ".qs-rs-webengine-interrupted", Version: "1", ParentSHA: strings.Repeat("a", 64), AddonSHA: fmtHash(archive), Parent: directoryIdentity(before)}
			if err := root.Mkdir(p.Temp, 0700); err != nil {
				t.Fatal(err)
			}
			if phase != "download" {
				archivePath := filepath.Join(p.Temp, "archive")
				root.WriteFile(archivePath, archive, 0600)
				root.Mkdir(filepath.Join(p.Temp, "unpacked"), 0700)
				entries, err := unpack(context.Background(), root, archivePath, filepath.Join(p.Temp, "unpacked"))
				if err != nil {
					t.Fatal(err)
				}
				for _, entry := range entries {
					prepared, err := preparePublication(context.Background(), root, p.Temp, entry.name)
					if err != nil {
						t.Fatal(err)
					}
					p.Entries = append(p.Entries, prepared)
				}
				marker := ".qs-rs-webengine.sha256"
				root.WriteFile(filepath.Join(p.Temp, "unpacked", marker), []byte(p.AddonSHA+"\n"), 0644)
				p.Marker, err = preparePublication(context.Background(), root, p.Temp, marker)
				if err != nil {
					t.Fatal(err)
				}
				root.WriteFile(filepath.Join(p.Temp, "marker-pending"), []byte("pending\n"), 0644)
				p.Marker.Pending, err = inspect(root, filepath.Join(p.Temp, "marker-pending"))
				if err != nil {
					t.Fatal(err)
				}
			}
			if phase != "download" && phase != "prepared" {
				if err := createParents(root, &p); err != nil {
					t.Fatal(err)
				}
				p.Started = true
			}
			journal, err := writeJournal(root, p, nil)
			if err != nil {
				t.Fatal(err)
			}
			if p.Started {
				if err := publishPending(root, p); err != nil {
					t.Fatal(err)
				}
				for i, entry := range p.Entries {
					if phase == "partial" && i > 1 {
						break
					}
					if err := root.Rename(filepath.Join(p.Temp, "unpacked", entry.Name), entry.Name); err != nil {
						t.Fatal(err)
					}
				}
				if phase != "partial" {
					if err := root.Rename(filepath.Join(p.Temp, "unpacked", p.Marker.Name), p.Marker.Name); err != nil {
						t.Fatal(err)
					}
				}
			}
			if phase == "committed" || phase == "cleanup" {
				p.Committed = true
				if _, err := writeJournal(root, p, journal); err != nil {
					t.Fatal(err)
				}
			}
			if phase == "cleanup" {
				if err := root.RemoveAll(p.Temp); err != nil {
					t.Fatal(err)
				}
			}
			if phase == "changed" {
				put(t, oldCore, []byte("concurrent personal edit"), 0644)
				if err := recoverPending(root, dir); err == nil {
					t.Fatal("overwrote a concurrent edit during recovery")
				}
				body, _ := os.ReadFile(oldCore)
				backup, _ := root.ReadFile(filepath.Join(p.Temp, "backup/lib/libQt6WebEngineCore.so.6"))
				if string(body) != "concurrent personal edit" || string(backup) != "original library" {
					t.Fatal("lost changed data or its original recovery copy")
				}
				return
			}
			if err := recoverPending(root, dir); err != nil {
				t.Fatal(err)
			}
			want := phase == "committed" || phase == "cleanup"
			if FilesPresent("qs-rs-webengine", version) != want {
				t.Fatal("recovery kept the wrong add-on state")
			}
			original, _ := os.ReadFile(filepath.Join(version, "bin/qs"))
			if string(original) != "original parent runtime" {
				t.Fatal("recovery changed the parent executable")
			}
			if !want {
				body, _ := os.ReadFile(oldCore)
				if string(body) != "original library" {
					t.Fatalf("failed to restore original library: %q", body)
				}
			}
			assertClean(t, version)
		})
	}
}

func TestAddonManifestMovesLocationWithoutChangingThePin(t *testing.T) {
	for _, location := range []string{"manifest", "fallback", "bad-checksum"} {
		t.Run(location, func(t *testing.T) {
			archive := addonArchive(t)
			o, version, _ := addonFixture(t, archive)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/manifest.json":
					if location == "fallback" {
						http.NotFound(w, r)
						return
					}
					json.NewEncoder(w).Encode(map[string]any{"parts": map[string]string{"qs-rs-webengine": "http://" + r.Host + "/version/{version}/{file}"}, "sha256": "not authoritative"})
				case "/version/1/addon.tar.gz", "/fallback/addon.tar.gz":
					if location == "bad-checksum" {
						w.Write([]byte("different bytes"))
					} else {
						w.Write(archive)
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			base := server.URL
			pins, _, _ := ReadManifest(o.Pins)
			pins.Manifest, pins.Fallback = base+"/manifest.json", base+"/fallback/{file}"
			data, _ := json.Marshal(pins)
			put(t, o.Pins, data, 0644)
			o.From = ""
			_, err := InstallAddon(context.Background(), o, "qs-rs-webengine")
			if location == "bad-checksum" {
				if !errors.Is(err, ErrDownload) || FilesPresent("qs-rs-webengine", version) {
					t.Fatalf("accepted unpinned remote bytes: %v", err)
				}
			} else if err != nil || !FilesPresent("qs-rs-webengine", version) {
				t.Fatalf("location resolution: %v", err)
			}
			assertClean(t, version)
		})
	}
}

func versionIdentity(root *os.Root, source string) (string, error) {
	sum := sha256.New()
	err := fs.WalkDir(root.FS(), source, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || entry.Name() == ".qs-rs-webengine.lock" {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		fmt.Fprintf(sum, "%s:%d:", name, info.Mode())
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := root.Readlink(name)
			fmt.Fprint(sum, link)
			return err
		}
		body, err := root.ReadFile(name)
		sum.Write(body)
		return err
	})
	return fmt.Sprintf("%x", sum.Sum(nil)), err
}
