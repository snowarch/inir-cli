package session

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// CompositorSettings performs the bounded background work of Settings. Every
// operation is explicit; arguments are never interpolated into a shell.
func CompositorSettings(args []string, out, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("missing compositor settings operation")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	run := func(name string, argv ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, name, argv...)
		cmd.Stderr = stderr
		return cmd.Output()
	}
	framed := func(parts ...[]byte) error {
		_, err := out.Write(bytes.Join(parts, []byte("\n@@\n")))
		return err
	}
	read := func(path string) []byte {
		b, _ := os.ReadFile(path)
		return b
	}
	write := func(path string, body []byte) error {
		if !filepath.IsAbs(path) {
			return fmt.Errorf("expected absolute compositor config path")
		}
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return err
		}
		return publishCompositorFile(path, body)
	}
	switch args[0] {
	case "files":
		for _, path := range args[1:] {
			if _, err := fmt.Fprintf(out, "\n#@@inir-file %s\n", path); err != nil {
				return err
			}
			if _, err := out.Write(read(path)); err != nil {
				return err
			}
		}
		return nil
	case "hypr-write", "hypr-link":
		if len(args) != 3 {
			break
		}
		path, content := args[1], []byte(args[2])
		if args[0] == "hypr-link" {
			before, info, err := compositorSettingsSnapshot(path)
			if err != nil {
				return err
			}
			if info == nil {
				return fmt.Errorf("missing Hyprland config: %s", path)
			}
			for _, line := range strings.Split(string(before), "\n") {
				if !strings.HasPrefix(strings.TrimSpace(line), "--") && strings.Contains(line, "95-settings") {
					return nil
				}
			}
			content = append(append([]byte(nil), before...), []byte("\n"+args[2]+"\n")...)
			if err := publishCompositorFileChecked(path, content, before, info, true); err != nil {
				return err
			}
		} else if err := write(path, content); err != nil {
			return err
		}
		_, err := run("hyprctl", "reload")
		return err
	case "hypr-read":
		if len(args) != 3 {
			break
		}
		descriptions, err := run("hyprctl", "-j", "descriptions")
		if err != nil {
			descriptions = []byte("[]")
		}
		configerrors, err := run("hyprctl", "-j", "configerrors")
		if err != nil {
			configerrors = []byte("[]")
		}
		return framed(read(args[1]), read(args[2]), descriptions, configerrors)
	case "umbriel-state":
		if len(args) != 1 {
			break
		}
		parts := make([][]byte, 0, 4)
		for _, domain := range []string{"outputs", "color", "tearing", "effects"} {
			b, err := run("umbriel", domain, "--json")
			if err != nil {
				return fmt.Errorf("%s: %w", domain, err)
			}
			parts = append(parts, b)
		}
		return framed(parts...)
	case "umbriel-effects":
		if len(args) != 1 {
			break
		}
		binary, err := exec.LookPath("umbriel")
		if err != nil {
			return nil
		}
		binary, err = filepath.EvalSymlinks(binary)
		if err != nil {
			return err
		}
		dirs := os.Getenv("XDG_DATA_DIRS")
		if dirs == "" {
			dirs = "/usr/local/share:/usr/share"
		}
		for _, dir := range append([]string{filepath.Join(filepath.Dir(binary), "..", "share")}, filepath.SplitList(dirs)...) {
			effects := filepath.Join(dir, "umbriel", "effects")
			if st, err := os.Stat(effects); err != nil || !st.IsDir() {
				continue
			}
			paths, err := filepath.Glob(filepath.Join(effects, "*", "*", "effect.toml"))
			if err != nil {
				return err
			}
			for _, path := range paths {
				if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
					continue
				}
				if real, err := filepath.EvalSymlinks(path); err == nil {
					if _, err = fmt.Fprintln(out, real); err != nil {
						return err
					}
				}
			}
			return nil
		}
		return nil
	case "umbriel-link":
		if len(args) == 2 {
			return linkUmbrielSettings(args[1])
		}
	case "input-devices":
		if len(args) != 1 {
			break
		}
		for _, line := range strings.Split(string(read("/proc/bus/input/devices")), "\n") {
			if strings.HasPrefix(strings.ToLower(line), "n: name=") {
				fmt.Fprintln(out, line)
			}
		}
		if st, err := os.Stat("/sys/module/nvidia"); err == nil && st.IsDir() {
			fmt.Fprintln(out, "nvidia-driver-loaded")
		}
		return nil
	}
	return fmt.Errorf("invalid compositor settings operation %q", args[0])
}

var (
	settingsLink = regexp.MustCompile(`^[^#]*"([^"]*/)?config\.d/95-settings\.toml"`)
	extraLink    = regexp.MustCompile(`^([ ]*)"config\.d/90-user-extra\.toml",?[ ]*(#.*)?$`)
	includeTable = regexp.MustCompile(`(?m)^\[include`)
)

// Add only the existing managed include, without reserializing personal TOML.
func linkUmbrielSettings(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("expected absolute compositor config path")
	}
	b, info, err := compositorSettingsSnapshot(path)
	if err != nil {
		return err
	}
	write := func(content []byte) error {
		if err := os.MkdirAll(filepath.Join(filepath.Dir(path), "config.d"), 0755); err != nil {
			return err
		}
		return publishCompositorFileChecked(path, content, b, info, true)
	}
	text := string(b)
	lines := strings.Split(text, "\n")
	for _, line := range lines {
		if settingsLink.MatchString(line) {
			return nil
		}
	}
	for i, line := range lines {
		m := extraLink.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		lines[i] = m[1] + `"config.d/90-user-extra.toml",`
		if m[2] != "" {
			lines[i] += " " + m[2]
		}
		lines[i] += "\n" + m[1] + `"config.d/95-settings.toml",`
		return write([]byte(strings.Join(lines, "\n")))
	}
	if includeTable.MatchString(text) {
		return fmt.Errorf("custom includes: add config.d/95-settings.toml manually")
	}
	return write(append(append([]byte(nil), b...), []byte("\n# What iNiR Settings changes\n[include.optional]\nfiles = [\"config.d/95-settings.toml\"]\n")...))
}

func compositorSettingsSnapshot(path string) ([]byte, os.FileInfo, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("refusing nonregular compositor config: %s", path)
	}
	b, err := os.ReadFile(path)
	return b, info, err
}
