package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func TestNativeCompositorSync(t *testing.T) {
	niri := `binds {
 Mod+A { toggle-window-floating; }
 Super+G { spawn "inir" "overlay" "toggle"; }
 Mod+B { spawn "existing"; }
}
recent-windows {
 binds {
 Alt+Tab { next-window; }
 }
}`
	umb := `"Mod+A" = { action = "window-toggle-floating", repeat = false }
"Super+G" = "spawn inir overlay toggle"
"Mod+B" = "spawn existing"
"Alt+Tab" = "spawn inir altSwitcher next"
`
	binds := []niriBind{
		{Key: "Mod+A", Action: "toggle-window-floating"},
		{Key: "Super+G", Action: `spawn "inir" "overlay" "toggle"`, Commented: true},
		{Key: "Mod+B", Action: `spawn "existing"`},
		{Key: "Mod+Ctrl+Y", Action: `spawn "notify-send" "hello world"`, Options: "repeat=false allow-when-locked=true"},
		{Key: "Mod+WheelScrollDown", Action: `spawn-sh "echo wheel"`},
	}
	input := "layout \"us\"\nvariant \"intl\"\nrepeat-delay 250\nrepeat-rate 50\nnumlock\n"
	for _, kind := range []string{"umbriel", "hyprland"} {
		b, err := renderNiriSync(kind, binds, niri, umb, input)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		if strings.Contains(s, "ALT + Tab") || strings.Contains(s, `"Alt+Tab" =`) {
			t.Fatal("secondary binds erased")
		}
		if kind == "umbriel" {
			var doc map[string]any
			if _, err := toml.Decode(s, &doc); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{`# "Super+G" retained: Umbriel has no unbind directive`, `"Mod+Ctrl+Y" = { action = "spawn notify-send 'hello world'", repeat = false, allow_when_locked = true }`, `"Mod+WheelDown" = { action = "spawn echo wheel", cooldown_ms = 150 }`, `variant = "intl"`, `repeat_rate = 50`} {
				if !strings.Contains(s, want) {
					t.Fatalf("missing %q in %s", want, s)
				}
			}
		} else {
			for _, want := range []string{`pcall(hl.unbind, "SUPER + G")`, `hl.bind("SUPER + CTRL + Y", hl.dsp.exec_cmd("notify-send 'hello world'")`, `locked = true`, `kb_variant = "intl"`, `numlock_by_default = true`} {
				if !strings.Contains(s, want) {
					t.Fatalf("missing %q in %s", want, s)
				}
			}
		}
	}
}
func TestCompositorSyncAtomicPublication(t *testing.T) {
	d := t.TempDir()
	path := filepath.Join(d, "generated")
	if err := publishCompositorFile(path, []byte("a")); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := publishCompositorFile(path, []byte("a")); err != nil {
		t.Fatal(err)
	}
	again, _ := os.Stat(path)
	if !os.SameFile(st, again) {
		t.Fatal("identical file replaced")
	}
	if err := publishCompositorFile(path, []byte("b")); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if string(data) != "b" {
		t.Fatal("changed file not published")
	}
	link := filepath.Join(d, "linked")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if err := publishCompositorFile(link, []byte("c")); err == nil {
		t.Fatal("symlink accepted")
	}
	data, _ = os.ReadFile(path)
	if string(data) != "b" {
		t.Fatal("symlink target overwritten")
	}
}
