package doctor

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/snowarch/inir-cli/internal/prebuilt"
)

func TestRepairProviderRouting(t *testing.T) {
	for _, mode := range []string{"success", "no-change", "failure", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			e, c := fixture(t)
			e.SetupDir = filepath.Join(e.Home, "setup-root")
			marker := filepath.Join(e.SetupDir, "fixed")
			write(t, filepath.Join(e.SetupDir, "sdata/lib/doctor.sh"), "_doctor_wants() { :; }\n", 0600)
			body := `#!/bin/sh
set -eu
[ "$1" != -y ] || shift
case "$1" in
    doctor)
      printf legacy > legacy-called
      touch fixed
      printf '6 fixed\n' > "${3#--report=}"
      ;;
esac
`
			if mode != "legacy" {
				action := "touch fixed"
				if mode == "no-change" {
					action = ":"
				}
				if mode == "failure" {
					action = "exit 9"
				}
				body += `case "$1" in
    repair-provider)
      [ "$#" = 3 ] && [ "$2" = fonts ] && [ "$3" = 'Roboto Flex' ]
      printf '%s\n' "$@" > called
      ` + action + `
      ;;
esac
`
			}
			write(t, filepath.Join(e.SetupDir, "setup"), body, 0700)
			st := Step{N: 6, ID: "test", Fixer: true, check: func(c *checker, s *step) {
				if exists(marker) {
					s.pass("fixed")
					return
				}
				c.providerMend(s, "missing", "installed", "fonts", "Roboto Flex")
			}}
			before := c.look(st)
			if exists(filepath.Join(e.SetupDir, "called")) {
				t.Fatal("check wrote")
			}
			got := c.repair(st, before, Options{})
			if mode == "success" || mode == "legacy" {
				if got.Status != StatusFixed {
					t.Fatalf("%+v", got)
				}
				if c.look(st).Status != StatusPass {
					t.Fatal("not idempotent")
				}
			} else if got.Status != StatusFail {
				t.Fatalf("false success: %+v", got)
			}
			if mode == "legacy" {
				if !exists(filepath.Join(e.SetupDir, "legacy-called")) {
					t.Fatal("old base fallback missing")
				}
			} else {
				if exists(filepath.Join(e.SetupDir, "legacy-called")) {
					t.Fatal("unexpected whole Bash step")
				}
				data, _ := os.ReadFile(filepath.Join(e.SetupDir, "called"))
				if strings.TrimSpace(string(data)) != "repair-provider\nfonts\nRoboto Flex" {
					t.Fatalf("arguments: %q", data)
				}
			}
		})
	}
}

func TestInstalledPayloadAfterRollback(t *testing.T) {
	e, c := fixture(t)
	write(t, filepath.Join(e.ConfDir, "version.json"), `{"version":"3.1.1","commit":"12345678","installMode":"repo-copy"}`, 0600)
	write(t, filepath.Join(e.RepoRoot, "shell.qml"), "", 0600)
	if err := os.MkdirAll(filepath.Join(e.RepoRoot, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	e.SetupDir = e.RuntimeDir
	source := filepath.Join(e.RuntimeDir, "scripts", "inir")
	launcher := filepath.Join(e.BinHome, "inir")
	write(t, source, "#!/bin/sh\n# installed\n", 0755)
	write(t, launcher, "#!/bin/sh\n# installed\n", 0755)
	write(t, filepath.Join(e.RepoRoot, "scripts", "inir"), "#!/bin/sh\n# candidate\n", 0755)
	unit := "[Service]\nExecStart=/usr/bin/inir run --session\nExecStopPost=-/usr/bin/inir cleanup-orphans\n"
	write(t, filepath.Join(e.RuntimeDir, "assets/systemd/inir.service"), unit, 0644)
	write(t, filepath.Join(e.RepoRoot, "assets/systemd/inir.service"), unit+"Environment=NEW=1\n", 0644)
	t.Setenv("PATH", e.BinHome+":"+os.Getenv("PATH"))
	// The restored launcher and service asset come from the same generation.
	want(t, "restored launcher", checkStep(c, 6), StatusPass)
	u := e.ServiceUnit()
	if u.Asset != filepath.Join(e.RuntimeDir, "assets/systemd/inir.service") {
		t.Fatalf("wrong service asset: %s", u.Asset)
	}
	if _, err := u.Sync(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(u.Path()); err != nil || strings.Contains(string(data), "NEW=1") {
		t.Fatalf("mixed generation unit: %s, %v", data, err)
	}
	t.Setenv("TEST_PAYLOAD_LAUNCHER", source)
	t.Setenv("TEST_LAUNCHER", launcher)
	t.Setenv("TEST_PROVIDER_MARKER", filepath.Join(e.Home, "called"))
	write(t, filepath.Join(e.RuntimeDir, "setup"), "#!/bin/sh\nexit 9\n", 0700)
	write(t, filepath.Join(e.RepoRoot, "setup"), "#!/bin/sh\ntouch \"$TEST_PROVIDER_MARKER\"\nexit 9\n", 0700)
	write(t, launcher, "#!/bin/sh\n# broken\n", 0755)
	if r := mendStep(c, 6); r.Status != StatusFixed || exists(filepath.Join(e.Home, "called")) || !sameContent(source, launcher) {
		t.Fatalf("native installed launcher repair failed: %+v", r)
	}
	write(t, filepath.Join(e.RepoRoot, "setup"), `#!/bin/sh
# REPO_ROOT="$(doctor_payload_root)"
set -eu
[ "$1" = -y ] && [ "$2" = repair-provider ] && [ "$3" = launcher ]
cp "$TEST_PAYLOAD_LAUNCHER" "$TEST_LAUNCHER"
`, 0700)
	write(t, launcher, "#!/bin/sh\n# broken again\n", 0755)
	if r := mendStep(c, 6); r.Status != StatusFixed || !sameContent(source, launcher) || exists(filepath.Join(e.Home, "called")) {
		t.Fatalf("native repair delegated to a provider: %+v", r)
	}
	want(t, "idempotent", checkStep(c, 6), StatusPass)
	e.RuntimeDir = ""
	want(t, "missing copied payload", checkStep(c, 6), StatusFail)
}

func TestRetireFailedRuntimeRequiresWorkingFallback(t *testing.T) {
	e, c := fixture(t)
	root := filepath.Join(e.DataHome, "inir/runtime")
	write(t, filepath.Join(root, "bad/bin/qs"), "#!/bin/sh\nexit 1\n", 0700)
	current := filepath.Join(root, "current")
	if err := os.Symlink("bad", current); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(e.Home, "bin")
	write(t, filepath.Join(bin, "qs"), "#!/bin/sh\nexit 1\n", 0700)
	t.Setenv("PATH", bin)
	if err := c.retireFailedRuntime(current, "bad"); err == nil || !isSymlink(current) {
		t.Fatal("removed without fallback")
	}
	write(t, filepath.Join(bin, "qs"), "#!/bin/sh\nexit 0\n", 0700)
	if err := c.retireFailedRuntime(current, "changed"); err == nil || !isSymlink(current) {
		t.Fatal("removed changed link")
	}
	if err := c.retireFailedRuntime(current, "bad"); err != nil {
		t.Fatal(err)
	}
	if exists(current) || !isFile(filepath.Join(root, "bad/bin/qs")) {
		t.Fatal("runtime not preserved")
	}
}

func TestInstallWebEngineProvider(t *testing.T) {
	for _, mode := range []string{"matching", "split"} {
		t.Run(mode, func(t *testing.T) {
			e, _ := fixture(t)
			e.SetupDir = e.RuntimeDir
			if mode == "split" {
				write(t, filepath.Join(e.RepoRoot, "shell.qml"), "", 0600)
				write(t, filepath.Join(e.RepoRoot, ".git"), "", 0600)
				e.SetupDir = e.RepoRoot
			}
			poison := "#!/bin/sh\nexit 9\n"
			write(t, filepath.Join(e.SetupDir, "setup"), poison, 0700)
			mirror := filepath.Join(e.Home, "mirror")
			e.Getenv = func(key string) string {
				if key == "INIR_PREBUILT_FROM" {
					return mirror
				}
				return ""
			}
			var archive bytes.Buffer
			gz := gzip.NewWriter(&archive)
			tr := tar.NewWriter(gz)
			for _, name := range []string{"qml/QtWebEngine/qmldir", "qml/QtWebChannel/qmldir", "lib/libQt6WebEngineCore.so.6", "libexec/qt.conf", "libexec/QtWebEngineProcess", "resources/qtwebengine_resources.pak"} {
				mode := int64(0644)
				if name == "libexec/QtWebEngineProcess" {
					mode = 0755
				}
				if err := tr.WriteHeader(&tar.Header{Name: "bundle/" + name, Mode: mode, Size: 1, Typeflag: tar.TypeReg}); err != nil {
					t.Fatal(err)
				}
				if _, err := tr.Write([]byte("x")); err != nil {
					t.Fatal(err)
				}
			}
			if err := tr.Close(); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			parent := strings.Repeat("a", 64)
			sum := sha256.Sum256(archive.Bytes())
			pins := prebuilt.Manifest{Parts: map[string]prebuilt.Part{
				"qs-rs":           {Dest: "runtime", Version: "1", Sha256: parent},
				"qs-rs-webengine": {Dest: "runtime", With: "qs-rs", File: "addon.tar.gz", Sha256: fmt.Sprintf("%x", sum)},
			}}
			data, _ := json.Marshal(pins)
			write(t, filepath.Join(e.RuntimeDir, "sdata/prebuilt.json"), string(data), 0644)
			write(t, filepath.Join(mirror, "prebuilt.json"), "{}", 0644)
			write(t, filepath.Join(mirror, "addon.tar.gz"), archive.String(), 0644)
			if mode == "split" {
				write(t, filepath.Join(e.RepoRoot, "sdata/prebuilt.json"), "{}", 0644)
			}
			runtime := filepath.Join(e.DataHome, "inir/runtime/1")
			write(t, filepath.Join(runtime, ".sha256"), parent+"\n", 0644)
			write(t, filepath.Join(runtime, "bin/qs"), "#!/bin/sh\nexit 0\n", 0755)
			if err := os.Symlink("1", filepath.Join(filepath.Dir(runtime), "current")); err != nil {
				t.Fatal(err)
			}
			if err := InstallWebEngine(e, nil); err != nil {
				t.Fatal(err)
			}
			if !prebuilt.FilesPresent("qs-rs-webengine", runtime) {
				t.Fatal("installed-generation add-on is missing")
			}
			os.Remove(filepath.Join(mirror, "addon.tar.gz"))
			if err := InstallWebEngine(e, nil); err != nil {
				t.Fatalf("offline repeat: %v", err)
			}
		})
	}
}
