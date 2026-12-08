package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeCompositorInstall(t *testing.T) {
	for _, kind := range []string{"umbriel", "hyprland"} {
		t.Run(kind, func(t *testing.T) {
			d := t.TempDir()
			src, dst := filepath.Join(d, "src"), filepath.Join(d, "dst")
			main, ext, marker, old, err := compositorFiles(kind)
			if err != nil {
				t.Fatal(err)
			}
			unitWrite(t, filepath.Join(src, main), marker+"\n")
			layout := "config.d/20-layout" + ext
			keys := "config.d/70-binds" + ext
			user := "config.d/90-user-extra" + ext
			unitWrite(t, filepath.Join(src, layout), "layout v1")
			unitWrite(t, filepath.Join(src, keys), "keys v1")
			unitWrite(t, filepath.Join(src, user), "default extra")
			got, err := InstallCompositorConfig(kind, src, dst, false)
			if err != nil || got.State != "installed" {
				t.Fatalf("%+v %v", got, err)
			}
			unitWrite(t, filepath.Join(dst, layout), "mine")
			unitWrite(t, filepath.Join(dst, user), "my extra")
			unitWrite(t, filepath.Join(src, layout), "layout v2")
			unitWrite(t, filepath.Join(src, keys), "keys v2")
			got, err = InstallCompositorConfig(kind, src, dst, false)
			if err != nil || got.State != "updated" || strings.Join(got.Kept, " ") != layout {
				t.Fatalf("%+v %v", got, err)
			}
			if unitRead(t, filepath.Join(dst, layout)) != "mine" || unitRead(t, filepath.Join(dst, user)) != "my extra" || unitRead(t, filepath.Join(dst, keys)) != "keys v2" {
				t.Fatal("personal edit lost or managed file stale")
			}
			before, _ := os.Stat(filepath.Join(dst, keys))
			got, err = InstallCompositorConfig(kind, src, dst, false)
			after, _ := os.Stat(filepath.Join(dst, keys))
			if err != nil || got.State != "current" || !os.SameFile(before, after) {
				t.Fatalf("idempotence %+v %v", got, err)
			}
			foreign := filepath.Join(d, "foreign")
			unitWrite(t, filepath.Join(foreign, main), "personal config")
			got, err = InstallCompositorConfig(kind, src, foreign, false)
			if err != nil || got.State != "foreign" || isDir(filepath.Join(foreign, "config.d")) {
				t.Fatalf("foreign %+v %v", got, err)
			}
			legacy := filepath.Join(d, "legacy")
			unitWrite(t, filepath.Join(legacy, main), old+"\n")
			got, err = InstallCompositorConfig(kind, src, legacy, false)
			if err != nil || got.State != "replaced" || got.Backup == "" {
				t.Fatalf("legacy %+v %v", got, err)
			}
			backup := got.Backup
			if kind == "umbriel" {
				backup = filepath.Join(backup, main)
			}
			if unitRead(t, backup) != old+"\n" {
				t.Fatal("legacy not retained")
			}
			if kind == "hyprland" {
				got, err = InstallCompositorConfig(kind, src, foreign, true)
				if err != nil || got.State != "replaced" || unitRead(t, got.Backup) != "personal config" {
					t.Fatalf("explicit take %+v %v", got, err)
				}
			}
		})
	}
}

func TestNativeCompositorInstallRefusesLinkedDirectory(t *testing.T) {
	d := t.TempDir()
	src, dst, outside := filepath.Join(d, "src"), filepath.Join(d, "dst"), filepath.Join(d, "outside")
	unitWrite(t, filepath.Join(src, "config.toml"), "# iNiR — Umbriel configuration\n")
	unitWrite(t, filepath.Join(src, "config.d", "20-layout.toml"), "default")
	unitWrite(t, filepath.Join(dst, "config.toml"), "# iNiR — Umbriel configuration\n")
	unitWrite(t, filepath.Join(outside, "20-layout.toml"), "personal")
	if err := os.Symlink(outside, filepath.Join(dst, "config.d")); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallCompositorConfig("umbriel", src, dst, false); err == nil {
		t.Fatal("linked directory accepted")
	}
	if unitRead(t, filepath.Join(outside, "20-layout.toml")) != "personal" {
		t.Fatal("external file changed")
	}
}

func TestCompositorPublishOwnershipSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "managed.toml")
	unitWrite(t, path, "managed")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	unitWrite(t, path, "personal")
	if err := publishCompositorFileChecked(path, []byte("new"), []byte("managed"), info, true); err == nil {
		t.Fatal("changed ownership snapshot accepted")
	}
	if unitRead(t, path) != "personal" {
		t.Fatal("personal edit lost")
	}
}
