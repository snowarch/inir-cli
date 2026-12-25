// Package wallpaper owns random online wallpaper downloads and applies them
// through the installed native Accel command.
package wallpaper

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/snowarch/inir-cli/internal/doctor"
	"github.com/snowarch/inir-cli/internal/netdown"
)

const (
	apiLimit   = 4 << 20
	imageLimit = 50 << 20
)

type provider struct {
	apiURL     string
	apiHosts   []string
	imageHosts []string
}

// Random downloads a safe Konachan post or an osu! seasonal background,
// saves it under Pictures/Wallpapers and applies it through inir-accel.
func Random(ctx context.Context, env *doctor.Env, name string) (string, error) {
	if env == nil {
		return "", errors.New("wallpaper: install environment is unavailable")
	}
	source, err := sourceFor(name)
	if err != nil {
		return "", err
	}
	apiURL := source.apiURL
	if name == "konachan" {
		page, err := randomInt(1000)
		if err != nil {
			return "", fmt.Errorf("choose a random Konachan page: %w", err)
		}
		u, _ := url.Parse(apiURL)
		q := u.Query()
		q.Set("tags", "rating:safe")
		q.Set("limit", "1")
		q.Set("page", strconv.Itoa(page+1))
		u.RawQuery = q.Encode()
		apiURL = u.String()
	}
	apiData, _, err := fetchAllowed(ctx, apiURL, source.apiHosts, apiLimit, nil)
	if err != nil {
		return "", fmt.Errorf("fetch %s wallpaper list: %w", name, err)
	}
	imageURL, err := chooseImageURL(name, apiData)
	if err != nil {
		return "", err
	}
	imageData, contentType, err := fetchAllowed(ctx, imageURL, source.imageHosts, imageLimit, nil)
	if err != nil {
		return "", fmt.Errorf("download %s wallpaper: %w", name, err)
	}
	ext, err := imageExtension(imageURL, contentType, imageData)
	if err != nil {
		return "", err
	}
	config, err := readConfig(env)
	if err != nil {
		return "", err
	}
	root := shellRoot(env)
	if root == "" {
		return "", errors.New("the installed iNiR shell payload could not be found")
	}
	pictures, err := picturesDir(env)
	if err != nil {
		return "", err
	}
	dest := wallpaperPath(pictures, config.WallpaperPath, ext)
	if err := writeAtomic(dest, imageData); err != nil {
		return "", fmt.Errorf("save wallpaper: %w", err)
	}
	accel := envValue(env, "INIR_ACCEL")
	if accel == "" {
		accel = filepath.Join(env.DataHome, "inir", "accel", "current", "inir-accel")
	}
	if !executable(accel) {
		return "", errors.New("inir-accel is missing. Run: inir update")
	}
	args := []string{"switchwall-native", root, "--image", dest}
	if config.MultiMonitor.Enable {
		compositor := compositorName(func(key string) string { return envValue(env, key) })
		if output := focusedOutput(ctx, env, compositor); output != "" {
			args = append(args, "--monitor", output)
			if first, last, ok := workspaceRange(ctx, env, compositor, output); ok {
				args = append(args, "--start-workspace", strconv.Itoa(first), "--end-workspace", strconv.Itoa(last))
			}
		}
	}
	cmd := exec.CommandContext(ctx, accel, args...)
	cmd.Env = withEnv(os.Environ(), "INIR_SHELL", root)
	if output, err := cmd.CombinedOutput(); err != nil {
		message := strings.TrimSpace(string(output))
		if message != "" {
			return "", fmt.Errorf("apply wallpaper: %w: %s", err, message)
		}
		return "", fmt.Errorf("apply wallpaper: %w", err)
	}
	return dest, nil
}

func sourceFor(name string) (provider, error) {
	switch name {
	case "konachan":
		return provider{
			apiURL:     "https://konachan.net/post.json",
			apiHosts:   []string{"konachan.net"},
			imageHosts: []string{"konachan.net", "konachan.com"},
		}, nil
	case "osu":
		return provider{
			apiURL:     "https://osu.ppy.sh/api/v2/seasonal-backgrounds",
			apiHosts:   []string{"osu.ppy.sh"},
			imageHosts: []string{"ppy.sh"},
		}, nil
	default:
		return provider{}, fmt.Errorf("unknown wallpaper source %q (use konachan or osu)", name)
	}
}

func chooseImageURL(name string, data []byte) (string, error) {
	switch name {
	case "konachan":
		var posts []struct {
			FileURL string `json:"file_url"`
		}
		if err := json.Unmarshal(data, &posts); err != nil {
			return "", fmt.Errorf("read Konachan response: %w", err)
		}
		for _, post := range posts {
			if post.FileURL != "" {
				return post.FileURL, nil
			}
		}
		return "", errors.New("Konachan returned no safe wallpaper for that page")
	case "osu":
		var response struct {
			Backgrounds []struct {
				URL string `json:"url"`
			} `json:"backgrounds"`
		}
		if err := json.Unmarshal(data, &response); err != nil {
			return "", fmt.Errorf("read osu! seasonal backgrounds: %w", err)
		}
		if len(response.Backgrounds) == 0 {
			return "", errors.New("osu! returned no seasonal backgrounds")
		}
		index, err := randomInt(len(response.Backgrounds))
		if err != nil {
			return "", fmt.Errorf("choose a seasonal background: %w", err)
		}
		return response.Backgrounds[index].URL, nil
	default:
		return "", fmt.Errorf("unknown wallpaper source %q", name)
	}
}

func fetchAllowed(ctx context.Context, raw string, hosts []string, limit int64, base *http.Client) ([]byte, string, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || !hostAllowed(parsed.Hostname(), hosts) {
		return nil, "", fmt.Errorf("refusing untrusted wallpaper URL %q", raw)
	}
	client := http.Client{Timeout: 45 * time.Second}
	if base != nil {
		client = *base
		client.Timeout = 45 * time.Second
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 || req.URL.Scheme != "https" || !hostAllowed(req.URL.Hostname(), hosts) {
			return errors.New("wallpaper download redirected outside its provider")
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/123.0.0.0 Safari/537.36")
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if cause := netdown.Cause(resp); cause != "" {
		return nil, "", errors.New(cause)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("%s: %s", raw, resp.Status)
	}
	if resp.ContentLength > limit {
		return nil, "", fmt.Errorf("wallpaper exceeds %d MB", limit>>20)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > limit {
		return nil, "", fmt.Errorf("wallpaper exceeds %d MB", limit>>20)
	}
	return data, resp.Header.Get("Content-Type"), nil
}

func hostAllowed(host string, domains []string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, domain := range domains {
		domain = strings.ToLower(strings.TrimPrefix(domain, "."))
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

func imageExtension(rawURL, contentType string, data []byte) (string, error) {
	detected := strings.ToLower(strings.Split(http.DetectContentType(data), ";")[0])
	declared := strings.ToLower(strings.Split(contentType, ";")[0])
	if declared == "" || declared == "application/octet-stream" {
		declared = detected
	}
	if !strings.HasPrefix(declared, "image/") || !strings.HasPrefix(detected, "image/") {
		return "", fmt.Errorf("provider returned a non-image response (%s)", declared)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	ext := strings.ToLower(filepath.Ext(u.Path))
	allowed := map[string]string{"image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif", "image/webp": ".webp"}
	want, ok := allowed[detected]
	if !ok {
		return "", fmt.Errorf("unsupported wallpaper image type %s", detected)
	}
	if ext == ".jpeg" && want == ".jpg" {
		ext = ".jpeg"
	}
	if ext != want && !(ext == ".jpeg" && want == ".jpg") {
		ext = want
	}
	return ext, nil
}

func randomInt(max int) (int, error) {
	if max <= 0 {
		return 0, errors.New("random range must be positive")
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(max)))
	if err != nil {
		return 0, err
	}
	return int(n.Int64()), nil
}

type wallpaperConfig struct {
	WallpaperPath string `json:"wallpaperPath"`
	MultiMonitor  struct {
		Enable bool `json:"enable"`
	} `json:"multiMonitor"`
}

type shellConfig struct {
	Background wallpaperConfig `json:"background"`
}

func readConfig(env *doctor.Env) (wallpaperConfig, error) {
	var cfg shellConfig
	data, err := os.ReadFile(filepath.Join(env.ConfDir, "config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return cfg.Background, nil
	}
	if err != nil {
		return cfg.Background, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg.Background, fmt.Errorf("read iNiR config: %w", err)
	}
	return cfg.Background, nil
}

func shellRoot(env *doctor.Env) string {
	for _, candidate := range []string{env.RuntimeDir, env.RepoRoot, env.SetupDir} {
		if candidate == "" {
			continue
		}
		if st, err := os.Stat(filepath.Join(candidate, "defaults", "config.json")); err == nil && st.Mode().IsRegular() {
			return candidate
		}
	}
	return ""
}

func picturesDir(env *doctor.Env) (string, error) {
	home := env.Home
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if path := envValue(env, "XDG_PICTURES_DIR"); path != "" {
		return expandHome(path, home), nil
	}
	if bin, err := exec.LookPath("xdg-user-dir"); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, bin, "PICTURES").Output(); err == nil {
			if path := strings.TrimSpace(string(out)); path != "" {
				return expandHome(path, home), nil
			}
		}
	}
	configHome := env.ConfigHome
	if configHome == "" {
		configHome = filepath.Join(home, ".config")
	}
	if data, err := os.ReadFile(filepath.Join(configHome, "user-dirs.dirs")); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
			if !ok || key != "XDG_PICTURES_DIR" {
				continue
			}
			value = strings.TrimSpace(value)
			if unquoted, err := strconv.Unquote(value); err == nil {
				value = unquoted
			}
			if value != "" {
				return expandHome(value, home), nil
			}
		}
	}
	return filepath.Join(home, "Pictures"), nil
}

func expandHome(path, home string) string {
	path = strings.ReplaceAll(path, "${HOME}", home)
	path = strings.ReplaceAll(path, "$HOME", home)
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(home, path[2:])
	}
	return filepath.Clean(path)
}

func wallpaperPath(pictures, current, ext string) string {
	dir := filepath.Join(pictures, "Wallpapers")
	path := filepath.Join(dir, "random_wallpaper"+ext)
	if samePath(path, current) {
		path = filepath.Join(dir, "random_wallpaper-1"+ext)
	}
	return path
}

func samePath(a, b string) bool {
	if b == "" {
		return false
	}
	aAbs, _ := filepath.Abs(filepath.Clean(a))
	bAbs, _ := filepath.Abs(filepath.Clean(b))
	return aAbs == bAbs
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".random-wallpaper-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func executable(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0
}

func withEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if !strings.HasPrefix(entry, prefix) {
			out = append(out, entry)
		}
	}
	return append(out, prefix+value)
}

func compositorName(getenv func(string) string) string {
	desktop := strings.ToLower(getenv("XDG_CURRENT_DESKTOP"))
	for _, token := range strings.Split(desktop, ":") {
		switch token {
		case "niri", "umbriel", "hyprland", "jay":
			return token
		}
	}
	if desktop != "" {
		return ""
	}
	for _, pair := range [][2]string{{"UMBRIEL_SOCKET", "umbriel"}, {"NIRI_SOCKET", "niri"}, {"HYPRLAND_INSTANCE_SIGNATURE", "hyprland"}} {
		if getenv(pair[0]) != "" {
			return pair[1]
		}
	}
	return ""
}

func focusedOutput(ctx context.Context, env *doctor.Env, compositor string) string {
	var data any
	var err error
	switch compositor {
	case "niri":
		data, err = commandJSON(ctx, env, "niri", "msg", "-j", "focused-output")
		return stringField(data, "name")
	case "umbriel":
		data, err = commandJSON(ctx, env, "umbriel", "outputs", "--json")
	case "hyprland":
		data, err = commandJSON(ctx, env, "hyprctl", "monitors", "-j")
	case "jay":
		data, err = commandJSON(ctx, env, "jay", "--json", "randr", "show")
		if err != nil {
			return ""
		}
		var names []string
		for _, device := range arrayField(data, "drm_devices") {
			for _, connector := range arrayField(device, "connectors") {
				if objectField(connector, "output") != nil {
					if name := stringField(connector, "name"); name != "" {
						names = append(names, name)
					}
				}
			}
		}
		if len(names) == 1 {
			return names[0]
		}
		return ""
	default:
		return ""
	}
	if err != nil {
		return ""
	}
	for _, output := range asArray(data) {
		if boolField(output, "focused") {
			return stringField(output, "name")
		}
	}
	return ""
}

func workspaceRange(ctx context.Context, env *doctor.Env, compositor, output string) (int, int, bool) {
	var data any
	var err error
	key, field := "output", "index"
	switch compositor {
	case "niri":
		data, err = commandJSON(ctx, env, "niri", "msg", "-j", "workspaces")
		field = "idx"
	case "umbriel":
		data, err = commandJSON(ctx, env, "umbriel", "workspaces", "--json")
	case "hyprland":
		data, err = commandJSON(ctx, env, "hyprctl", "workspaces", "-j")
		key, field = "monitor", "id"
	case "jay":
		data, err = commandJSON(ctx, env, "jay", "--json", "tree", "query", "-r", "root")
		if err != nil {
			return 0, 0, false
		}
		var values []int
		walkJayWorkspaces(data, output, &values)
		return minMax(values)
	default:
		return 0, 0, false
	}
	if err != nil {
		return 0, 0, false
	}
	values := make([]int, 0)
	for _, workspace := range asArray(data) {
		if stringField(workspace, key) != output {
			continue
		}
		index, ok := intField(workspace, field)
		if !ok || (compositor == "hyprland" && index <= 0) {
			continue
		}
		values = append(values, index)
	}
	return minMax(values)
}

func commandJSON(ctx context.Context, env *doctor.Env, name string, args ...string) (any, error) {
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(callCtx, name, args...)
	cmd.Env = compositorCommandEnv(env)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var value any
	dec := json.NewDecoder(strings.NewReader(string(out)))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

func compositorCommandEnv(env *doctor.Env) []string {
	result := os.Environ()
	for _, key := range []string{"WAYLAND_DISPLAY", "DISPLAY", "XDG_CURRENT_DESKTOP", "NIRI_SOCKET", "UMBRIEL_SOCKET", "HYPRLAND_INSTANCE_SIGNATURE"} {
		if value := envValue(env, key); value != "" {
			result = withEnv(result, key, value)
		}
	}
	return result
}

func envValue(env *doctor.Env, key string) string {
	if env != nil && env.Getenv != nil {
		return env.Getenv(key)
	}
	return os.Getenv(key)
}

func objectField(value any, key string) any {
	if object, ok := value.(map[string]any); ok {
		return object[key]
	}
	return nil
}

func arrayField(value any, key string) []any { return asArray(objectField(value, key)) }

func asArray(value any) []any {
	if array, ok := value.([]any); ok {
		return array
	}
	return nil
}

func stringField(value any, key string) string {
	if field, ok := objectField(value, key).(string); ok {
		return field
	}
	return ""
}

func boolField(value any, key string) bool {
	field, _ := objectField(value, key).(bool)
	return field
}

func intField(value any, key string) (int, bool) {
	switch n := objectField(value, key).(type) {
	case json.Number:
		v, err := n.Int64()
		return int(v), err == nil
	case float64:
		return int(n), true
	case string:
		v, err := strconv.Atoi(n)
		return v, err == nil
	default:
		return 0, false
	}
}

func minMax(values []int) (int, int, bool) {
	if len(values) == 0 {
		return 0, 0, false
	}
	sort.Ints(values)
	return values[0], values[len(values)-1], true
}

func walkJayWorkspaces(value any, output string, values *[]int) {
	switch item := value.(type) {
	case []any:
		for _, child := range item {
			walkJayWorkspaces(child, output, values)
		}
	case map[string]any:
		if item["type"] == "workspace" && item["output"] == output && item["workspace_type"] == "normal" {
			if raw, ok := item["workspace"].(string); ok {
				if n, err := strconv.Atoi(raw); err == nil && n > 0 {
					*values = append(*values, n)
				}
			}
		}
		for _, child := range item {
			walkJayWorkspaces(child, output, values)
		}
	}
}
