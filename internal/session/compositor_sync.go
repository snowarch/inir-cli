package session

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

type niriBind struct {
	Key         string  `json:"key_combo"`
	Action      string  `json:"action"`
	Options     string  `json:"options"`
	Category    *string `json:"category"`
	Description string  `json:"description"`
	Commented   bool    `json:"commented"`
}

var defaultNiriBind = regexp.MustCompile(`^\s*([A-Za-z0-9_+]+)[^{]*\{\s*([^}]*?)\s*\}`)
var defaultUmbrielBind = regexp.MustCompile(`^"([^"]+)"\s*=\s*(.+)$`)
var quotedWord = regexp.MustCompile(`"((?:[^"\\]|\\.)*)"`)
var umbrielAction = regexp.MustCompile(`^(?:"((?:[^"\\]|\\.)*)")|action\s*=\s*"((?:[^"\\]|\\.)*)"`)
var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_./:@%+=,-]+$`)
var keyboardString = regexp.MustCompile(`(?m)^\s*(layout|variant|options)\s+"([^"]*)"`)
var keyboardNumber = regexp.MustCompile(`(?m)^\s*(repeat-delay|repeat-rate)\s+([0-9]+)`)
var keyboardNumlock = regexp.MustCompile(`(?m)^\s*numlock\s*$`)
var trailingQuoted = regexp.MustCompile(`"([^"]+)"$`)

func normalizeAction(s string) string {
	return strings.TrimSpace(strings.TrimSuffix(strings.Join(strings.Fields(s), " "), ";"))
}
func configQuote(s string) string {
	return "\"" + strings.NewReplacer("\\", "\\\\", "\"", "\\\"").Replace(s) + "\""
}
func shellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}
func translatedCombo(kind, key string) string {
	if kind == "umbriel" {
		return strings.ReplaceAll(key, "WheelScroll", "Wheel")
	}
	parts := strings.Split(key, "+")
	aliases := map[string]string{"Mod": "SUPER", "Super": "SUPER", "Win": "SUPER", "Shift": "SHIFT", "Ctrl": "CTRL", "Control": "CTRL", "Alt": "ALT", "WheelScrollDown": "mouse_down", "WheelScrollUp": "mouse_up", "WheelScrollLeft": "mouse_left", "WheelScrollRight": "mouse_right"}
	for i, p := range parts {
		if v, ok := aliases[p]; ok {
			parts[i] = v
		}
	}
	return strings.Join(parts, " + ")
}
func spawnAction(action string) string {
	words := quotedWord.FindAllStringSubmatch(action, -1)
	if len(words) == 0 {
		return ""
	}
	if strings.HasPrefix(action, "spawn-sh ") {
		return words[0][1]
	}
	args := make([]string, len(words))
	for i, w := range words {
		args[i] = shellQuote(w[1])
	}
	return strings.Join(args, " ")
}

type orderedPairs struct {
	keys   []string
	values map[string]string
}

func (p *orderedPairs) set(k, v string) {
	if p.values == nil {
		p.values = map[string]string{}
	}
	if _, ok := p.values[k]; !ok {
		p.keys = append(p.keys, k)
	}
	p.values[k] = v
}
func (p orderedPairs) lines() []string {
	out := []string{}
	for _, k := range p.keys {
		out = append(out, k+" = "+p.values[k])
	}
	return out
}

// renderNiriSync uses the same native KDL bind reader as Settings. Translate
// only actions with an existing compositor mapping or a spawn command.
func renderNiriSync(kind string, binds []niriBind, niri, umbriel, input string) ([]byte, error) {
	if kind != "umbriel" && kind != "hyprland" {
		return nil, fmt.Errorf("unsupported compositor %q", kind)
	}
	nd := orderedPairs{}
	// get-binds reads Niri's primary binds block, not recent-windows.binds.
	// The shipped default's second block must not be treated as deleted
	// Alt+Tab shortcuts on other compositors.
	for _, line := range strings.Split(niri, "\n") {
		if strings.TrimSpace(line) == "recent-windows {" {
			break
		}
		if m := defaultNiriBind.FindStringSubmatch(line); len(m) > 0 {
			key := m[1]
			if kind == "umbriel" {
				key = translatedCombo(kind, key)
			}
			nd.set(key, normalizeAction(m[2]))
		}
	}
	ud := map[string]string{}
	for _, line := range strings.Split(umbriel, "\n") {
		if m := defaultUmbrielBind.FindStringSubmatch(line); len(m) > 0 {
			if a := umbrielAction.FindStringSubmatch(m[2]); len(a) > 0 {
				ud[m[1]] = a[1] + a[2]
			}
		}
	}
	actions := map[string]string{}
	for _, key := range nd.keys {
		if a, ok := ud[key]; ok {
			actions[nd.values[key]] = a
		}
	}
	have := map[string]bool{}
	lines := []string{}
	for _, b := range binds {
		if b.Commented {
			continue
		}
		key := b.Key
		if kind == "umbriel" {
			key = translatedCombo(kind, key)
		}
		have[key] = true
		a := normalizeAction(b.Action)
		if kind == "umbriel" {
			u, ok := actions[a]
			if strings.HasPrefix(a, "spawn ") || strings.HasPrefix(a, "spawn-sh ") {
				if cmd := spawnAction(a); cmd != "" {
					u, ok = "spawn "+cmd, true
				}
			}
			if !ok || u == ud[key] {
				continue
			}
			repeat := strings.Contains(b.Options, "repeat=false")
			locked := strings.Contains(b.Options, "allow-when-locked=true")
			line := configQuote(key) + " = "
			if repeat || locked {
				line += "{ action = " + configQuote(u)
				if repeat {
					line += ", repeat = false"
				}
				if locked {
					line += ", allow_when_locked = true"
				}
				line += " }"
			} else {
				line += configQuote(u)
			}
			if strings.Contains(line, "Wheel") {
				line = trailingQuoted.ReplaceAllString(line, `{ action = "$1", cooldown_ms = 150 }`)
			}
			lines = append(lines, line)
		} else if strings.HasPrefix(a, "spawn") && a != nd.values[key] {
			cmd := spawnAction(a)
			if cmd == "" {
				continue
			}
			hkey := configQuote(translatedCombo(kind, key))
			category := "Other"
			if b.Category != nil {
				category = *b.Category
			}
			desc := b.Description
			if desc == "" {
				desc = cmd
			}
			line := "hl.bind(" + hkey + ", hl.dsp.exec_cmd(" + configQuote(cmd) + "), { description = " + configQuote(category+": "+desc)
			if strings.Contains(b.Options, "allow-when-locked=true") {
				line += ", locked = true"
			}
			line += " })"
			lines = append(lines, "pcall(hl.unbind, "+hkey+")", line)
		}
	}
	gone := []string{}
	keys := append([]string{}, nd.keys...)
	sort.Strings(keys)
	for _, key := range keys {
		if have[key] {
			continue
		}
		if kind == "umbriel" {
			if _, ok := ud[key]; ok {
				// Umbriel's current parser rejects empty actions and
				// has no unbind directive. Retain its default, rather
				// than invalidating the entire compositor configuration.
				gone = append(gone, "# "+configQuote(key)+" retained: Umbriel has no unbind directive")
			}
		} else {
			gone = append(gone, "pcall(hl.unbind, "+configQuote(translatedCombo(kind, key))+")")
		}
	}
	keyboard := orderedPairs{}
	for _, m := range keyboardString.FindAllStringSubmatch(input, -1) {
		k := m[1]
		if kind == "hyprland" {
			k = "kb_" + k
		}
		keyboard.set(k, configQuote(m[2]))
	}
	for _, m := range keyboardNumber.FindAllStringSubmatch(input, -1) {
		keyboard.set(strings.ReplaceAll(m[1], "-", "_"), m[2])
	}
	out := []string{}
	if kind == "umbriel" {
		out = append(out, "# Written by iNiR from your Niri config (inir compositor sync): the same keys and keyboard on Umbriel.", "# Edits here are lost on the next sync; your own changes go in 90-user-extra.toml.", "", "[keybinds]")
		out = append(out, lines...)
		if len(gone) > 0 {
			out = append(out, "", "# Keys removed from Niri but retained on Umbriel.")
			out = append(out, gone...)
		}
		out = append(out, "", "[input.keyboard]")
		out = append(out, keyboard.lines()...)
	} else {
		keyboard.set("numlock_by_default", fmt.Sprint(keyboardNumlock.MatchString(input)))
		out = append(out, "-- Written by iNiR from your Niri config (inir compositor sync): your keyboard and the keys you added there.", "-- Edits here are lost on the next sync; your own changes go in 90-user-extra.lua.", "", "hl.config({ input = { "+strings.Join(keyboard.lines(), ", ")+" } })")
		if len(lines) > 0 {
			out = append(out, "", "-- Keys you added or changed in Niri.")
			out = append(out, lines...)
		}
		if len(gone) > 0 {
			out = append(out, "", "-- Keys you removed from iNiR's Niri defaults.")
			out = append(out, gone...)
		}
	}
	return []byte(strings.Join(out, "\n") + "\n"), nil
}

// Generated files are replaced only when their content changes. Never write
// through a symlink or allow an output directory to escape the selected config.
func publishCompositorFile(path string, data []byte) error {
	return publishCompositorFileChecked(path, data, nil, nil, false)
}

// For managed defaults, retain the ownership snapshot obtained by the caller;
// generated sync files have no separate ownership record.
func publishCompositorFileChecked(path string, data, expected []byte, info os.FileInfo, checked bool) error {
	parent := filepath.Dir(path)
	real, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return err
	}
	if real != parent {
		return fmt.Errorf("refusing linked compositor directory: %s", parent)
	}
	var original []byte
	st, err := os.Lstat(path)
	if err == nil {
		if !st.Mode().IsRegular() {
			return fmt.Errorf("refusing nonregular generated file: %s", path)
		}
		original, err = os.ReadFile(path)
		if err != nil {
			return err
		}
		if checked && (info == nil || !os.SameFile(info, st) || !bytes.Equal(expected, original)) {
			return fmt.Errorf("compositor file changed since ownership check: %s", path)
		}
		if bytes.Equal(original, data) {
			return nil
		}
	} else if !os.IsNotExist(err) {
		return err
	} else if checked && info != nil {
		return fmt.Errorf("compositor file disappeared: %s", path)
	}
	f, err := os.CreateTemp(parent, ".inir-sync.")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Chmod(0644); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	current, e := os.Lstat(path)
	if st != nil {
		if e != nil || !os.SameFile(st, current) {
			return fmt.Errorf("generated file changed: %s", path)
		}
		if now, e := os.ReadFile(path); e != nil || !bytes.Equal(now, original) {
			return fmt.Errorf("generated file content changed: %s", path)
		}

	} else if !os.IsNotExist(e) {
		return fmt.Errorf("generated file appeared: %s", path)
	}
	return os.Rename(f.Name(), path)
}
func SyncCompositor(e Env, kind, payload, dest string) error {
	if kind != "umbriel" && kind != "hyprland" {
		return fmt.Errorf("unsupported compositor %q", kind)
	}
	if !filepath.IsAbs(payload) || !filepath.IsAbs(dest) {
		return fmt.Errorf("expected absolute payload and config paths")
	}
	cfg := e.home("XDG_CONFIG_HOME", ".config")
	niriDir := filepath.Join(cfg, "niri")
	accel := e.Get("INIR_ACCEL")
	if accel == "" {
		accel = filepath.Join(e.home("XDG_DATA_HOME", ".local/share"), "inir/accel/current/inir-accel")
	}
	e["INIR_SHELL"] = payload
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, accel, "niri-config", "get-binds")
	cmd.Env = e.List()
	b, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("read Niri bindings: %w", err)
	}
	var user struct{ Binds []niriBind }
	if err = json.Unmarshal(b, &user); err != nil {
		return err
	}
	if user.Binds == nil {
		return fmt.Errorf("Niri reader did not return binds")
	}
	niri, err := os.ReadFile(filepath.Join(payload, "defaults/niri/config.d/70-binds.kdl"))
	if err != nil {
		return err
	}
	umb := []byte{}
	if kind == "umbriel" {
		umb, err = os.ReadFile(filepath.Join(payload, "defaults/umbriel/config.d/70-binds.toml"))
		if err != nil {
			return err
		}
	}
	input, err := os.ReadFile(filepath.Join(niriDir, "config.d/10-input-and-cursor.kdl"))
	if os.IsNotExist(err) {
		input, err = os.ReadFile(filepath.Join(niriDir, "config.kdl"))
	}
	if err != nil {
		return err
	}
	data, err := renderNiriSync(kind, user.Binds, string(niri), string(umb), string(input))
	if err != nil {
		return err
	}
	ext := "toml"
	if kind == "hyprland" {
		ext = "lua"
	}
	return publishCompositorFile(filepath.Join(dest, "config.d/60-from-niri."+ext), data)
}
