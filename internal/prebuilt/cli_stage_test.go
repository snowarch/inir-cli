package prebuilt

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCLIStagePublication(t *testing.T) {
	ctx := context.Background()
	for _, scenario := range []string{"publish", "changed-installed", "changed-candidate", "missing-receipt", "wrong-snapshot", "offline", "legacy-stage", "system-cli", "first-cli", "new-conflict"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			dest, pinsFile, mirror := filepath.Join(dir, "cli"), filepath.Join(dir, "pins.json"), filepath.Join(dir, "mirror")
			old := []byte("#!/bin/sh\necho 'inir-cli 1.0.0'\n")
			newCLI := []byte("#!/bin/sh\necho 'inir-cli 1.2.3'\n")
			other := []byte("#!/bin/sh\necho 'inir-cli 8.0.0'\n")
			archive := runtimeArchive(t, testEntry{name: "inir", body: string(newCLI)})
			name := "inir_linux_" + runtime.GOARCH + ".tar.gz"
			put(t, filepath.Join(mirror, name), archive, 0644)
			put(t, filepath.Join(mirror, "checksums.txt"), []byte(fmtHash(archive)+"  "+name+"\n"), 0644)
			pins := Manifest{}
			pins.CLI.Version = "1.2.3"
			data, _ := json.Marshal(pins)
			put(t, pinsFile, data, 0644)
			if err := os.MkdirAll(dest, 0755); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(dest, "inir")
			previous := target
			switch scenario {
			case "system-cli":
				previous = filepath.Join(dir, "system", "inir")
			case "first-cli", "new-conflict":
				previous = ""
			}
			if previous != "" {
				put(t, previous, old, 0755)
			}
			if scenario == "offline" {
				mirror = filepath.Join(dir, "unavailable")
			}
			stage, err := StageCLI(ctx, pinsFile, dest, previous, mirror, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if previous == target {
				if b, err := os.ReadFile(target); err != nil || string(b) != string(old) {
					t.Fatal("staging replaced installed executable")
				}
			}
			snapshot := filepath.Join(dir, "snapshot-cli")
			if previous != "" {
				put(t, snapshot, old, 0755)
			}
			want := newCLI
			fail := false
			switch scenario {
			case "changed-installed", "new-conflict":
				put(t, target, other, 0755)
				want = other
				fail = true
			case "changed-candidate":
				put(t, filepath.Join(stage, "inir"), other, 0755)
				want = old
				fail = true
			case "missing-receipt":
				if err := os.Remove(filepath.Join(stage, cliStageReceipt)); err != nil {
					t.Fatal(err)
				}
				want = old
				fail = true
			case "wrong-snapshot":
				put(t, snapshot, other, 0755)
				want = old
				fail = true
			case "offline":
				want = old
			case "legacy-stage":
				legacy := filepath.Join(dest, ".inir-preflight-legacy")
				if err := os.Rename(stage, legacy); err != nil {
					t.Fatal(err)
				}
				stage = legacy
				if err := os.Remove(filepath.Join(stage, cliStageReceipt)); err != nil {
					t.Fatal(err)
				}
			}
			err = ActivateCLIStage(ctx, stage, dest, previous, snapshot)
			if (err != nil) != fail {
				t.Fatalf("activation: %v (want failure %v)", err, fail)
			}
			if b, err := os.ReadFile(target); err != nil || string(b) != string(want) {
				t.Fatalf("installed bytes: %q %v", b, err)
			}
			if scenario == "system-cli" {
				if b, err := os.ReadFile(previous); err != nil || string(b) != string(old) {
					t.Fatal("system CLI modified")
				}
			}
		})
	}
}
