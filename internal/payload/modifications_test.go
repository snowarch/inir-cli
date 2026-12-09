package payload

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestInstalledModifications(t *testing.T) {
	ctx := context.Background()
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "source with ' quote")
			target := filepath.Join(t.TempDir(), "installed")
			for _, name := range []string{"same.qml", "changed.qml", "asset with spaces.svg", "changed.svg", "empty", "missing", "private.bin"} {
				put(t, repo, name, "original\n")
				put(t, target, name, "original\n")
			}
			put(t, repo, "empty", "")
			put(t, target, "empty", "")
			if err := os.Symlink("same.qml", filepath.Join(repo, "alias")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("same.qml", filepath.Join(target, "alias")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("same.qml", filepath.Join(repo, "changed-link")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("changed.qml", filepath.Join(target, "changed-link")); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{
				{"init", "-q", "--object-format=" + format},
				{"add", "."},
				{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "baseline"},
			} {
				cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v: %s", args, err, out)
				}
			}
			put(t, target, "changed.qml", "modified\n")
			put(t, target, "changed.svg", "modified\n")
			put(t, target, "generated.txt", "generated\n")
			// A source checkout's dirty worktree must not become the baseline.
			put(t, repo, "asset with spaces.svg", "uncommitted\n")
			if err := os.Remove(filepath.Join(target, "missing")); err != nil {
				t.Fatal(err)
			}
			hash := sha256.Sum256([]byte("original\n"))
			manifest := fmt.Sprintf("# installed\nsame.qml:%x\nchanged.qml:%x\nasset with spaces.svg:\nchanged.svg:\nempty\nmissing:\nalias:\nchanged-link:\ngenerated.txt:\n", hash, hash)
			put(t, target, ".inir-manifest", manifest)
			got, err := InstalledModifications(ctx, target, repo)
			want := []string{"changed.qml", "changed.svg", "changed-link"}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("got %v, %v; want %v", got, err, want)
			}
			got, err = InstalledModifications(ctx, target, "")
			if err != nil || !reflect.DeepEqual(got, []string{"changed.qml"}) {
				t.Fatalf("offline got %v, %v", got, err)
			}
			after, _ := os.ReadFile(filepath.Join(target, ".inir-manifest"))
			if string(after) != manifest {
				t.Fatal("manifest mutated")
			}
			var stdout, stderr bytes.Buffer
			if rc := MaintenanceCommand(ctx, []string{"modifications", target, repo}, &stdout, &stderr); rc != 0 || stdout.String() != "[\"changed.qml\",\"changed.svg\",\"changed-link\"]\n" {
				t.Fatalf("command: %d %s %s", rc, stdout.String(), stderr.String())
			}
		})
	}
}

func TestInstalledModificationsRejectsUnsafeManifest(t *testing.T) {
	ctx := context.Background()
	target := t.TempDir()
	outside := filepath.Join(t.TempDir(), "private")
	if err := os.WriteFile(outside, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(target, "escape.qml")); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("a", 64)
	for _, manifest := range []string{
		"../private:" + hash + "\n",
		"file.qml:invalid\n",
		"file.qml:" + hash + "\nfile.qml:" + hash + "\n",
		"escape.qml:" + hash + "\n",
	} {
		put(t, target, ".inir-manifest", manifest)
		if got, err := InstalledModifications(ctx, target, ""); err == nil || got != nil {
			t.Fatalf("unsafe manifest accepted: %q: %v, %v", manifest, got, err)
		}
	}
	if err := os.Remove(filepath.Join(target, ".inir-manifest")); err != nil {
		t.Fatal(err)
	}
	got, err := InstalledModifications(ctx, target, "")
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("missing manifest: %v, %v", got, err)
	}
	if err := os.Symlink(outside, filepath.Join(target, ".inir-manifest")); err != nil {
		t.Fatal(err)
	}
	if _, err := InstalledModifications(ctx, target, ""); err == nil {
		t.Fatal("linked manifest accepted")
	}
	if data, _ := os.ReadFile(outside); string(data) != "private" {
		t.Fatal("external file changed")
	}
}
