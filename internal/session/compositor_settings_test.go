package session

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompositorSettingsFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "binds [personal]")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	own, missing := filepath.Join(dir, "95-settings.toml"), filepath.Join(dir, "missing.toml")
	body := "# personal \"quote\" $literal `value`\n"
	if err := os.WriteFile(own, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if err := CompositorSettings([]string{"files", missing, own}, &out, &stderr); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), "\n#@@inir-file "+missing+"\n\n#@@inir-file "+own+"\n"+body; got != want {
		t.Fatalf("framing: got %q; want %q", got, want)
	}
}

func TestCompositorSettingsUmbrielLink(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "# personal\n[include.optional]\nfiles = [\n  \"config.d/90-user-extra.toml\" # keep comment\n]\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(original, "\" # keep comment\n", "\", # keep comment\n  \"config.d/95-settings.toml\",\n", 1)
	var out, stderr bytes.Buffer
	for i := 0; i < 2; i++ {
		if err := CompositorSettings([]string{"umbriel-link", path}, &out, &stderr); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("link: %q, %v; want %q", got, err, want)
		}
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("permissions changed: %v %v", info, err)
	}
	custom := "[include]\nfiles = [\"personal.toml\"]\n"
	if err := os.WriteFile(path, []byte(custom), 0600); err != nil {
		t.Fatal(err)
	}
	if err := CompositorSettings([]string{"umbriel-link", path}, &out, &stderr); err == nil {
		t.Fatal("overwrote custom include table")
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != custom {
		t.Fatalf("custom config changed: %q, %v", got, err)
	}
	link := filepath.Join(filepath.Dir(path), "linked.toml")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if err := CompositorSettings([]string{"umbriel-link", link}, &out, &stderr); err == nil {
		t.Fatal("accepted symlink")
	}
}
