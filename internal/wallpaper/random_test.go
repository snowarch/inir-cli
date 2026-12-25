package wallpaper

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/snowarch/inir-cli/internal/doctor"
)

func TestChooseImageURL(t *testing.T) {
	konachan, err := chooseImageURL("konachan", []byte(`[{"file_url":"https://konachan.net/image/a.jpg"}]`))
	if err != nil || konachan != "https://konachan.net/image/a.jpg" {
		t.Fatalf("Konachan URL = %q, err %v", konachan, err)
	}
	osu, err := chooseImageURL("osu", []byte(`{"backgrounds":[{"url":"https://assets.ppy.sh/a.jpg"},{"url":"https://assets.ppy.sh/b.jpg"}]}`))
	if err != nil || !strings.HasPrefix(osu, "https://assets.ppy.sh/") {
		t.Fatalf("osu URL = %q, err %v", osu, err)
	}
	if _, err := chooseImageURL("konachan", []byte(`[]`)); err == nil {
		t.Fatal("empty Konachan response was accepted")
	}
}

func TestFetchAllowedHTTPSAndRedirectPolicy(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()
	data, contentType, err := fetchAllowed(context.Background(), server.URL, []string{"127.0.0.1"}, 1024, server.Client())
	if err != nil || string(data) != `{"ok":true}` || contentType != "application/json" {
		t.Fatalf("fetch = %q, %q, err %v", data, contentType, err)
	}
	if _, _, err := fetchAllowed(context.Background(), server.URL, []string{"example.com"}, 1024, server.Client()); err == nil {
		t.Fatal("untrusted host was accepted")
	}
	redirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://evil.example/image.jpg")
		w.WriteHeader(http.StatusFound)
	}))
	defer redirect.Close()
	if _, _, err := fetchAllowed(context.Background(), redirect.URL, []string{"127.0.0.1"}, 1024, redirect.Client()); err == nil {
		t.Fatal("redirect outside provider was accepted")
	}
}

func TestImageExtensionValidatesContent(t *testing.T) {
	png := []byte{137, 80, 78, 71, 13, 10, 26, 10}
	if ext, err := imageExtension("https://konachan.net/a.webp", "image/png", png); err != nil || ext != ".png" {
		t.Fatalf("extension = %q, err %v", ext, err)
	}
	if _, err := imageExtension("https://konachan.net/a.jpg", "text/html", []byte("<html>")); err == nil {
		t.Fatal("HTML response was accepted as a wallpaper")
	}
}

func TestPicturesDirAndWallpaperPath(t *testing.T) {
	home := t.TempDir()
	config := filepath.Join(home, ".config")
	if err := os.MkdirAll(config, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config, "user-dirs.dirs"), []byte("XDG_PICTURES_DIR=\"$HOME/Images\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "xdg-user-dir"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	env := &doctor.Env{Home: home, ConfigHome: config, Getenv: func(string) string { return "" }}
	pictures, err := picturesDir(env)
	if err != nil || pictures != filepath.Join(home, "Images") {
		t.Fatalf("pictures dir = %q, err %v", pictures, err)
	}
	base := wallpaperPath(pictures, "", ".jpg")
	if want := filepath.Join(pictures, "Wallpapers", "random_wallpaper.jpg"); base != want {
		t.Fatalf("base wallpaper path = %q, want %q", base, want)
	}
	current := wallpaperPath(pictures, base, ".jpg")
	if want := filepath.Join(pictures, "Wallpapers", "random_wallpaper-1.jpg"); current != want {
		t.Fatalf("current wallpaper path = %q, want %q", current, want)
	}
}

func TestCompositorAndWorkspaceSelection(t *testing.T) {
	values := map[string]string{"XDG_CURRENT_DESKTOP": "niri:GNOME"}
	if got := compositorName(func(k string) string { return values[k] }); got != "niri" {
		t.Fatalf("compositor = %q", got)
	}
	values = map[string]string{"UMBRIEL_SOCKET": "/run/umbriel.sock"}
	if got := compositorName(func(k string) string { return values[k] }); got != "umbriel" {
		t.Fatalf("socket compositor = %q", got)
	}

	bin := t.TempDir()
	fixture := filepath.Join(bin, "niri")
	script := `#!/bin/sh
case "$*" in
  "msg -j focused-output") printf '{"name":"DP-1"}' ;;
  "msg -j workspaces") printf '[{"output":"DP-1","idx":1},{"output":"DP-1","idx":4},{"output":"HDMI-A-1","idx":2}]' ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(fixture, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	env := &doctor.Env{Getenv: func(string) string { return "" }}
	if got := focusedOutput(context.Background(), env, "niri"); got != "DP-1" {
		t.Fatalf("focused output = %q", got)
	}
	first, last, ok := workspaceRange(context.Background(), env, "niri", "DP-1")
	if !ok || first != 1 || last != 4 {
		t.Fatalf("workspace range = %d..%d, ok %v", first, last, ok)
	}
}

func TestWriteAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wallpaper.jpg")
	if err := writeAtomic(path, []byte("image")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "image" {
		t.Fatalf("saved image = %q, err %v", data, err)
	}
	if err := writeAtomic(path, []byte("new image")); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil || string(data) != "new image" {
		t.Fatalf("replaced image = %q, err %v", data, err)
	}
}
