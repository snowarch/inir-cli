package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestPreviewWindowIDs(t *testing.T) {
	all := []uint64{11, 12, 13}
	for _, tc := range []struct {
		args []string
		want []uint64
	}{
		{nil, all},
		{[]string{"--all"}, all},
		{[]string{"12", "99", "12", "11"}, []uint64{12, 11}},
		{[]string{"unknown"}, nil},
	} {
		if got := previewWindowIDs(all, tc.args); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%v: %v != %v", tc.args, got, tc.want)
		}
	}
}

func TestNiriPreviewPreservesClipboardAndHistory(t *testing.T) {
	d := t.TempDir()
	bin, previews := filepath.Join(d, "bin"), filepath.Join(d, "previews")
	for _, p := range []string{bin, previews} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	listener, err := net.Listen("unix", filepath.Join(d, "wayland-test"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	t.Setenv("XDG_RUNTIME_DIR", d)
	t.Setenv("WAYLAND_DISPLAY", "wayland-test")
	t.Setenv("PREVIEW_TEST", d)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(d, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	stub := func(name, script string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	var imageBytes bytes.Buffer
	if err := png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 16, 12))); err != nil {
		t.Fatal(err)
	}
	write("image", imageBytes.Bytes())
	write("clipboard", []byte("original text with no newline"))
	write("mime", []byte("text/plain;charset=utf-8"))
	write("user-copy", []byte("new user copy"))
	stub("wl-paste", `
if [ "$1" = -l ]; then cat "$PREVIEW_TEST/mime"; printf '\n'; else cat "$PREVIEW_TEST/clipboard"; fi
`)
	stub("wl-copy", `printf '%s' "$2" > "$PREVIEW_TEST/mime"; cat > "$PREVIEW_TEST/clipboard"`)
	stub("grim", `exit 1`)
	stub("niri", `
if [ "$2" = -j ]; then printf '[{"id":42},{"id":43}]'; exit 0; fi
test "$5" = 42 || exit 1
test -s "$XDG_RUNTIME_DIR/inir-window-preview-capture-$(id -u)" || exit 1
cp "$PREVIEW_TEST/image" "$7"
cp "$PREVIEW_TEST/image" "$PREVIEW_TEST/clipboard"
printf 'image/png' > "$PREVIEW_TEST/mime"
touch "$PREVIEW_TEST/captured"
`)
	stub("cliphist", `
case "$1" in
 list)
   if [ -e "$PREVIEW_TEST/captured" ]; then printf '3\tuser\n2\tpreview\n'; fi
   printf '1\told\n';;
 decode)
   IFS="$(printf '\t')" read -r id desc
   case "$id" in 2) cat "$PREVIEW_TEST/image";; 3) cat "$PREVIEW_TEST/user-copy";; *) exit 1;; esac;;
 delete) cat >> "$PREVIEW_TEST/deleted";;
esac
`)
	old := filepath.Join(previews, "window-43.png")
	if err := os.WriteFile(old, []byte("last good preview"), 0600); err != nil {
		t.Fatal(err)
	}
	code, err := captureNiriPreviews(context.Background(), previews, []string{"42", "43"})
	if code != 0 || err != nil {
		t.Fatalf("capture: %d %v", code, err)
	}
	got, err := os.ReadFile(filepath.Join(d, "clipboard"))
	if err != nil || string(got) != "original text with no newline" {
		t.Fatalf("clipboard: %q %v", got, err)
	}
	got, err = os.ReadFile(filepath.Join(previews, "window-42.png"))
	if err != nil || !bytes.Equal(got, imageBytes.Bytes()) {
		t.Fatal("preview bytes changed")
	}
	got, err = os.ReadFile(old)
	if err != nil || string(got) != "last good preview" {
		t.Fatal("failed capture replaced cached preview")
	}
	got, err = os.ReadFile(filepath.Join(d, "deleted"))
	if err != nil || strings.Contains(string(got), "3\t") || strings.Contains(string(got), "1\t") || !strings.Contains(string(got), "2\tpreview") {
		t.Fatalf("history: %q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(d, fmt.Sprintf("inir-window-preview-capture-%d", os.Getuid()))); !os.IsNotExist(err) {
		t.Fatal("capture marker not cleared")
	}
	// A niri that hands out window pictures: nothing goes through its screenshot action or the clipboard.
	stub("grim", `test "$3" = -T && cp "$PREVIEW_TEST/image" "$5"`)
	stub("niri", `test "$2" = -j && printf '[{"id":42},{"id":43}]'`)
	stub("wl-paste", `touch "$PREVIEW_TEST/pasted"`)
	if code, err := captureNiriPreviews(context.Background(), previews, []string{"42", "43"}); code != 0 || err != nil {
		t.Fatalf("direct capture: %d %v", code, err)
	}
	if got, _ := os.ReadFile(old); !bytes.Equal(got, imageBytes.Bytes()) {
		t.Fatal("window 43 not captured directly")
	}
	if _, err := os.Stat(filepath.Join(d, "pasted")); !os.IsNotExist(err) {
		t.Fatal("direct capture read the clipboard")
	}
}
