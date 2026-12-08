package main

import (
	"bytes"
	"image"
	"image/png"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClipboardOptions(t *testing.T) {
	o, err := parseClipboard([]string{"--primary", "--type=image/png", "--", "--screen"})
	if err != nil || !o.primary || o.screen || o.mime != "image/png" || strings.Join(o.text, " ") != "--screen" {
		t.Fatalf("%+v %v", o, err)
	}
	for _, args := range [][]string{{"--type"}, {"--screen", "text"}, {"--screen", "--type=text/plain"}} {
		if _, err := parseClipboard(args); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	for _, c := range []struct {
		bytes string
		mime  string
	}{{"\x89PNG\r\n\x1a\n", "image/png"}, {"\xff\xd8\xff", "image/jpeg"}, {"RIFFxxxxWEBP", "image/webp"}, {"GIF89a", "image/gif"}, {"text", ""}} {
		if got := clipboardMIME([]byte(c.bytes)); got != c.mime {
			t.Fatalf("got %q for %q", got, c.bytes)
		}
	}
}

func TestClipboardCaptureFailurePreservesSelection(t *testing.T) {
	d := t.TempDir()
	bin := filepath.Join(d, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(d, "wayland-test")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	t.Setenv("WAYLAND_DISPLAY", "wayland-test")
	t.Setenv("XDG_RUNTIME_DIR", d)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("CLIP_TEST", d)
	script := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	script("wl-copy", `printf '%s\n' "$@" > "$CLIP_TEST/args"; cat > "$CLIP_TEST/selection"`)
	script("grim", `printf 'partial'; exit 1`)
	if runClipboard([]string{"--screen"}) == 0 {
		t.Fatal("failed capture accepted")
	}
	if _, err := os.Stat(filepath.Join(d, "selection")); !os.IsNotExist(err) {
		t.Fatal("capture replaced selection")
	}
	script("grim", `printf '\211PNG\r\n\032\n'; exit 0`)
	if runClipboard([]string{"--screen"}) == 0 {
		t.Fatal("truncated PNG accepted")
	}
	if _, err := os.Stat(filepath.Join(d, "selection")); !os.IsNotExist(err) {
		t.Fatal("invalid PNG replaced selection")
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 3, 2))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "png"), buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	script("grim", `cat "$CLIP_TEST/png"`)
	if runClipboard([]string{"--screen"}) != 0 {
		t.Fatal("valid capture failed")
	}
	b, err := os.ReadFile(filepath.Join(d, "selection"))
	if err != nil || !bytes.Equal(b, buf.Bytes()) {
		t.Fatalf("selection: %v", err)
	}
	b, err = os.ReadFile(filepath.Join(d, "args"))
	if err != nil || string(b) != "--type\nimage/png\n" {
		t.Fatalf("args: %q %v", b, err)
	}
	if runClipboard([]string{"--primary", "--type=text/plain", "hello", "world"}) != 0 {
		t.Fatal("text copy failed")
	}
	b, err = os.ReadFile(filepath.Join(d, "selection"))
	if err != nil || string(b) != "hello world" {
		t.Fatalf("selection: %q %v", b, err)
	}
}
