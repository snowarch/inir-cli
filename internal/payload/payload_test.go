package payload

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

const policyFixture = `{"excludedNames":["AGENTS.md","private","__pycache__"],"excludedNamePrefixes":[".env."],"excludedNameSuffixes":[".pyc",".bak"],"excludedPaths":["scripts/source-only.sh","assets/optional"],"excludedDirectorySuffixes":{"assets/packs":[".png"]}}`

func put(t *testing.T, root, name, body string) {
	t.Helper()
	name = filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) (*Tree, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "source")
	for name, data := range map[string]string{
		"sdata/runtime-exclusions.json":  policyFixture,
		"sdata/runtime-root-files.txt":   "setup\nVERSION\n",
		"sdata/runtime-payload-dirs.txt": "modules\nscripts\nassets\nsdata\n",
		"setup":                          "setup\n",
		"VERSION":                        "3.2.0\n",
		"shell.qml":                      "import QtQuick\nItem {}\n",
		"modules/common/Main.qml":        "Item {}\n",
		"scripts/run.sh":                 "#!/bin/sh\ntrue\n",
		"assets/icons/item.svg":          "<svg/>\n",
		"modules/private/no.qml":         "private\n",
		"scripts/source-only.sh":         "source only\n",
		"assets/optional/item.txt":       "optional pack\n",
		"assets/packs/image.png":         "optional image\n",
	} {
		put(t, root, name, data)
	}
	tree, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tree.Close() })
	return tree, root
}

func TestManifestSelectionAndLinks(t *testing.T) {
	tree, root := fixture(t)
	for name, target := range map[string]string{"scripts/alias.sh": "run.sh", "assets/icons/linked.svg": "item.svg", "modules/linked": "common", "Other.qml": "shell.qml"} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	data, err := tree.Manifest(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if !slices.IsSorted(lines) {
		t.Fatal("manifest is not byte sorted")
	}
	for _, name := range []string{"shell.qml", "Other.qml", "scripts/run.sh", "scripts/alias.sh", "modules/common/Main.qml"} {
		content, _ := os.ReadFile(filepath.Join(root, name))
		if !slices.Contains(lines, fmt.Sprintf("%s:%x", name, sha256.Sum256(content))) {
			t.Fatalf("missing exact code hash for %s", name)
		}
	}
	for _, name := range []string{"setup:", "VERSION:", "assets/icons/item.svg:", "assets/icons/linked.svg:", "modules/linked:"} {
		if !slices.Contains(lines, name) {
			t.Fatal(name)
		}
	}
	for _, line := range lines {
		if strings.Contains(line, "/private/") || strings.Contains(line, "/optional/") || strings.Contains(line, "source-only.sh") || strings.Contains(line, "image.png") || strings.Contains(line, "modules/linked/") {
			t.Fatalf("unowned file in manifest: %s", line)
		}
	}
}

func TestUnsafeSourceFailsBeforeAnyCopy(t *testing.T) {
	for _, kind := range []string{"absolute", "outside", "unshipped", "unshipped-intermediate", "cycle", "directory", "fifo", "newline", "colon", "backslash"} {
		t.Run(kind, func(t *testing.T) {
			tree, root := fixture(t)
			name, dest := "scripts/link", ""
			switch kind {
			case "absolute":
				dest = filepath.Join(root, "shell.qml")
			case "outside":
				put(t, filepath.Dir(root), "secret", "private")
				dest = "../../secret"
			case "unshipped":
				dest = "source-only.sh"
			case "unshipped-intermediate":
				name = "scripts/link"
				if err := os.Symlink("../../scripts/run.sh", filepath.Join(root, "modules/private/alias")); err != nil {
					t.Fatal(err)
				}
				dest = "../modules/private/alias"
			case "cycle":
				dest = "link"
			case "directory":
				if err := os.Rename(filepath.Join(root, "scripts"), filepath.Join(root, "moved")); err != nil {
					t.Fatal(err)
				}
				name, dest = "scripts", "moved"
			case "fifo":
				if err := syscall.Mkfifo(filepath.Join(root, name), 0o600); err != nil {
					t.Fatal(err)
				}
			case "newline":
				put(t, root, "scripts/invalid\nname.sh", "data")
			case "colon":
				put(t, root, "scripts/invalid:name.sh", "data")
			case "backslash":
				put(t, root, "scripts/invalid\\name.sh", "data")
			}
			if dest != "" {
				if err := os.Symlink(dest, filepath.Join(root, name)); err != nil {
					t.Fatal(err)
				}
			}
			target := filepath.Join(filepath.Dir(root), "target")
			if data, err := tree.Manifest(context.Background(), nil); err == nil || len(data) != 0 {
				t.Fatalf("unsafe manifest: %s (%v)", data, err)
			}
			if err := tree.Copy(context.Background(), target, filepath.Join(filepath.Dir(root), "state"), true, "", &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
				t.Fatal("unsafe copy succeeded")
			}
			if _, err := os.Lstat(target); !os.IsNotExist(err) {
				t.Fatal("unsafe source mutated destination")
			}
		})
	}
}

func TestPayloadGenerationChanges(t *testing.T) {
	for _, change := range []string{"content", "addition", "symlink", "policy", "root"} {
		t.Run(change, func(t *testing.T) {
			tree, root := fixture(t)
			before, err := tree.scan(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			switch change {
			case "content":
				p := filepath.Join(root, "scripts/run.sh")
				info, _ := os.Stat(p)
				put(t, root, "scripts/run.sh", "#!/bin/sh\nexit\n")
				if err := os.Chtimes(p, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
			case "addition":
				put(t, root, "scripts/new.sh", "new")
			case "symlink":
				if err := os.Remove(filepath.Join(root, "scripts/run.sh")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("../shell.qml", filepath.Join(root, "scripts/run.sh")); err != nil {
					t.Fatal(err)
				}
			case "policy":
				put(t, root, "sdata/runtime-exclusions.json", strings.Replace(policyFixture, "AGENTS.md", "OTHER.md", 1))
			case "root":
				if err := os.Rename(root, root+"-old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(root, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := tree.verify(context.Background(), before, nil); err == nil {
				t.Fatal("changed generation accepted")
			}
		})
	}
}

func TestManifestPublicationDoesNotReplace(t *testing.T) {
	for _, kind := range []string{"existing", "symlink", "identity"} {
		t.Run(kind, func(t *testing.T) {
			tree, root := fixture(t)
			calls := 0
			err := tree.CreateManifest(context.Background(), nil, "unknown", func() bool {
				calls++
				if calls == 1 {
					return true
				}
				switch kind {
				case "existing":
					put(t, root, ".inir-manifest", "concurrent\n")
				case "symlink":
					put(t, filepath.Dir(root), "personal", "personal\n")
					if err := os.Symlink("../personal", filepath.Join(root, ".inir-manifest")); err != nil {
						t.Fatal(err)
					}
				case "identity":
					return false
				}
				return true
			})
			if err == nil {
				t.Fatal("concurrent publication accepted")
			}
			data, readErr := os.ReadFile(filepath.Join(root, ".inir-manifest"))
			if kind == "identity" && !os.IsNotExist(readErr) || kind == "existing" && string(data) != "concurrent\n" || kind == "symlink" && string(data) != "personal\n" {
				t.Fatalf("concurrent file changed: %s (%v)", data, readErr)
			}
			if files, _ := filepath.Glob(filepath.Join(root, ".inir-manifest.*")); len(files) != 0 {
				t.Fatal(files)
			}
		})
	}
}

func TestFilterInstalledKeepsOptionalAndPrivatePaths(t *testing.T) {
	tree, _ := fixture(t)
	input := "scripts/obsolete.sh\nscripts/source-only.sh\nassets/optional/file.txt\nassets/packs/image.png/child\nmodules/AGENTS.md\nscripts/.env.local\nscripts/__pycache__/old.pyc\nf\tmodules/old.qml\n"
	data, err := tree.FilterInstalled(strings.NewReader(input))
	if err != nil || string(data) != "scripts/obsolete.sh\nscripts/source-only.sh\nf\tmodules/old.qml\n" {
		t.Fatalf("%s (%v)", data, err)
	}
	for _, invalid := range []string{"../../private", "scripts/obsolete.sh\r"} {
		data, err = tree.FilterInstalled(strings.NewReader("scripts/obsolete.sh\n" + invalid + "\n"))
		if err == nil || len(data) != 0 {
			t.Fatalf("unsafe cleanup list published: %s (%v)", data, err)
		}
	}
	filters, err := tree.Filters("assets/packs")
	if err != nil || !slices.Contains(filters, "--exclude=/*.png") {
		t.Fatalf("direct directory rule lost: %v (%v)", filters, err)
	}
}
