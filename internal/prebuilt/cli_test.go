package prebuilt

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCLIFetchPinCompatibilityAndFailure(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		dir := t.TempDir()
		pinsFile, dest, mirror := filepath.Join(dir, "pins.json"), filepath.Join(dir, "cli"), filepath.Join(dir, "mirror")
		archive := runtimeArchive(t, testEntry{name: "inir", body: "#!/bin/sh\necho 'inir-cli 1.2.3 (fixture)'\n"})
		name := "inir_linux_" + runtime.GOARCH + ".tar.gz"
		put(t, filepath.Join(mirror, name), archive, 0644)
		put(t, filepath.Join(mirror, "checksums.txt"), []byte(fmtHash(archive)+"  "+name+"\n"), 0644)
		pins := Manifest{}
		pins.CLI.Version = "1.2.3"
		if !legacy {
			// An explicit release directory also serves local candidates with
			// the same version and their own checksums (the existing VM contract).
			pins.CLI.Sha256 = map[string]string{runtime.GOARCH: fmtHash([]byte("official archive"))}
		}
		data, _ := json.Marshal(pins)
		put(t, pinsFile, data, 0644)
		old := filepath.Join(dir, "old")
		put(t, old, []byte("#!/bin/sh\necho 'inir-cli 1.0.0'\n"), 0755)
		if err := os.MkdirAll(dest, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(old, filepath.Join(dest, "inir")); err != nil {
			t.Fatal(err)
		}
		if err := InstallCLI(context.Background(), pinsFile, dest, mirror); err != nil {
			t.Fatal(err)
		}
		if version, err := cliVersion(context.Background(), filepath.Join(dest, "inir")); err != nil || version != "1.2.3" {
			t.Fatalf("%s %v", version, err)
		}
		if data, _ := os.ReadFile(old); !strings.Contains(string(data), "1.0.0") {
			t.Fatal("overwrote link target")
		}
		if !legacy {
			if err := os.Remove(filepath.Join(mirror, name)); err != nil {
				t.Fatal(err)
			}
			if err := InstallCLI(context.Background(), pinsFile, dest, mirror); err != nil {
				t.Fatalf("offline repeat %v", err)
			}
		}
		put(t, filepath.Join(dest, "inir"), []byte("#!/bin/sh\necho 'inir-cli 9.0.0'\n"), 0755)
		if err := InstallCLI(context.Background(), pinsFile, dest, filepath.Join(dir, "offline")); err != nil {
			t.Fatal("did not retain newer CLI", err)
		}
	}
	for _, body := range []string{"#!/bin/sh\nexit 9\n", "#!/bin/sh\necho 'inir-cli 8.0.0'\n"} {
		dir := t.TempDir()
		dest := filepath.Join(dir, "cli")
		pinsFile := filepath.Join(dir, "pins.json")
		old := []byte("#!/bin/sh\necho 'inir-cli 1.0.0'\n")
		put(t, filepath.Join(dest, "inir"), old, 0755)
		archive := runtimeArchive(t, testEntry{name: "inir", body: body})
		put(t, filepath.Join(dir, "inir_linux_"+runtime.GOARCH+".tar.gz"), archive, 0644)
		put(t, filepath.Join(dir, "checksums.txt"), []byte(fmtHash(archive)+"  inir_linux_"+runtime.GOARCH+".tar.gz\n"), 0644)
		pins := Manifest{}
		pins.CLI.Version = "1.2.3"
		pins.CLI.Sha256 = map[string]string{runtime.GOARCH: fmtHash(archive)}
		data, _ := json.Marshal(pins)
		put(t, pinsFile, data, 0644)
		if err := InstallCLI(context.Background(), pinsFile, dest, dir); err == nil {
			t.Fatal("accepted invalid CLI")
		}
		if got, _ := os.ReadFile(filepath.Join(dest, "inir")); string(got) != string(old) {
			t.Fatal("failed candidate changed installed CLI")
		}
	}
}
