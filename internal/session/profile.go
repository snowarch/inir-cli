package session

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var rcMarkers = map[string][2]string{
	"path": {"# iNiR launcher PATH", "# end iNiR launcher PATH"},
	"env":  {"# iNiR environment", "# end iNiR"},
}

func stripRCBlocks(data []byte, names ...string) ([]byte, bool) {
	text := string(data)
	malformed := false
	for _, name := range names {
		markers := rcMarkers[name]
		lines := strings.SplitAfter(text, "\n")
		var kept []string
		for i := 0; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) != markers[0] {
				kept = append(kept, lines[i])
				continue
			}
			end := i + 1
			for end < len(lines) && strings.TrimSpace(lines[end]) != markers[1] {
				if strings.TrimSpace(lines[end]) == markers[0] {
					break
				}
				end++
			}
			if end == len(lines) || strings.TrimSpace(lines[end]) != markers[1] {
				malformed = true
				kept = append(kept, lines[i])
				continue
			}
			for len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) == "" {
				kept = kept[:len(kept)-1]
			}
			i = end
		}
		text = strings.Join(kept, "")
	}
	return []byte(text), malformed
}

func profileSnapshot(path string) (integrationEntry, bool, func() error, error) {
	if !filepath.IsAbs(path) {
		return integrationEntry{}, false, nil, fmt.Errorf("expected an absolute shell profile")
	}
	outer, err := integrationSnapshot(path)
	if err != nil {
		return integrationEntry{}, false, nil, err
	}
	real := path
	if outer.link != "" {
		real, err = filepath.EvalSymlinks(path)
		if err != nil {
			return integrationEntry{}, false, nil, err
		}
	}
	if strings.HasPrefix(real, "/nix/store/") || strings.HasPrefix(real, "/gnu/store/") {
		return integrationEntry{}, true, func() error { return nil }, nil
	}
	entry := outer
	if real != path {
		entry, err = integrationSnapshot(real)
		if err != nil {
			return entry, false, nil, err
		}
	}
	check := func() error {
		if err := outer.unchanged(); err != nil {
			return err
		}
		if outer.link != "" {
			if now, err := filepath.EvalSymlinks(path); err != nil || now != real {
				return fmt.Errorf("profile link changed meanwhile: %s", path)
			}
		}
		return entry.unchanged()
	}
	return entry, false, check, nil
}

func SyncRCBlock(action, name, path string, body []byte) (bool, error) {
	if action != "set" && action != "remove" && action != "prune" {
		return false, fmt.Errorf("unknown shell profile action: %s", action)
	}
	markers, ok := rcMarkers[name]
	if action == "set" && !ok {
		return false, fmt.Errorf("unknown shell profile block: %s", name)
	}
	entry, managed, check, err := profileSnapshot(path)
	if err != nil || managed {
		return false, err
	}
	mode := os.FileMode(0644)
	if entry.info != nil {
		mode = entry.info.Mode().Perm()
	}
	var content []byte
	switch action {
	case "set":
		stripped, malformed := stripRCBlocks(entry.data, name)
		if malformed {
			return false, fmt.Errorf("incomplete iNiR block in %s; preserve and review this profile", path)
		}
		text := strings.TrimRight(string(stripped), " \t\r\n\v\f")
		if text != "" {
			text += "\n\n"
		}
		content = []byte(text + markers[0] + "\n" + strings.Trim(string(body), "\n") + "\n" + markers[1] + "\n")
	case "remove", "prune":
		if entry.info == nil {
			return false, nil
		}
		stripped, _ := stripRCBlocks(entry.data, "path", "env")
		if action == "prune" {
			if strings.TrimSpace(string(entry.data)) == "" || strings.TrimSpace(string(stripped)) != "" {
				return false, nil
			}
		} else if bytes.Equal(stripped, entry.data) {
			return false, nil
		}
		text := strings.TrimRight(string(stripped), " \t\r\n\v\f")
		if strings.TrimSpace(text) != "" {
			content = []byte(text + "\n")
		}
		if len(content) == 0 {
			if err := check(); err != nil {
				return false, err
			}
			if entry.path == path {
				return true, os.Remove(path)
			}
		}
	}
	if err := check(); err != nil {
		return false, err
	}
	return entry.publish(content, "", mode)
}

func shellDoubleQuote(value string) string {
	return strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "$", "\\$", string(rune(96)), "\\"+string(rune(96))).Replace(value)
}

func SyncShellPath(e Env, bin string) (int, error) {
	if !filepath.IsAbs(bin) || strings.ContainsAny(bin, "\x00:\r\n") || !filepath.IsAbs(e["HOME"]) {
		return 0, fmt.Errorf("expected absolute HOME and a launcher directory without PATH separators")
	}
	config, err := integrationPath(e, "XDG_CONFIG_HOME", ".config")
	if err != nil {
		return 0, err
	}
	login := filepath.Base(e["SHELL"])
	prune := []string{".bash_profile"}
	if login != "zsh" {
		prune = append(prune, ".zprofile", ".zshrc")
	}
	count := 0
	for _, name := range prune {
		changed, err := SyncRCBlock("prune", "", filepath.Join(e["HOME"], name), nil)
		if err != nil {
			return count, err
		}
		if changed {
			count++
		}
	}
	quoted := shellDoubleQuote(bin)
	body := []byte("case \":$PATH:\" in\n  *:\"" + quoted + "\":*) ;;\n  *) export PATH=\"" + quoted + ":$PATH\" ;;\nesac")
	create := map[string]bool{}
	if !isFile(filepath.Join(e["HOME"], ".profile")) && !isFile(filepath.Join(e["HOME"], ".bash_profile")) && !isFile(filepath.Join(e["HOME"], ".bash_login")) {
		create[".profile"] = true
	}
	if login == "zsh" && !isFile(filepath.Join(e["HOME"], ".zprofile")) {
		create[".zprofile"] = true
	}
	for _, name := range []string{".profile", ".bash_profile", ".bash_login", ".bashrc", ".zprofile", ".zshrc"} {
		path := filepath.Join(e["HOME"], name)
		if !create[name] && !isFile(path) {
			continue
		}
		changed, err := SyncRCBlock("set", "path", path, body)
		if err != nil {
			return count, err
		}
		if changed {
			count++
		}
	}
	fish := filepath.Join(config, "fish", "conf.d", "inir-path.fish")
	entry, managed, check, err := profileSnapshot(fish)
	if err != nil {
		return count, err
	}
	if !managed {
		fishQuoted := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "$", "\\$").Replace(bin)
		body := []byte("if not contains -- \"" + fishQuoted + "\" $PATH\n    set -gx PATH \"" + fishQuoted + "\" $PATH\nend\n")
		if entry.info == nil || bytes.Equal(entry.data, body) || (len(strings.Split(strings.TrimSpace(string(entry.data)), "\n")) == 3 &&
			bytes.HasPrefix(entry.data, []byte("if not contains -- \"")) && bytes.Contains(entry.data, []byte("\n    set -gx PATH \""))) {
			if err := check(); err != nil {
				return count, err
			}
			mode := os.FileMode(0644)
			if entry.info != nil {
				mode = entry.info.Mode().Perm()
			}
			changed, err := entry.publish(body, "", mode)
			if err != nil {
				return count, err
			}
			if changed {
				count++
			}
		}
	}
	if runtime := e["XDG_RUNTIME_DIR"]; runtime != "" {
		manager := NewSystemd(runtime)
		if current := manager.Environment()["PATH"]; current != "" && !strings.Contains(":"+current+":", ":"+bin+":") {
			current = NewSystemd(runtime).Environment()["PATH"]
			if current != "" && !strings.Contains(":"+current+":", ":"+bin+":") {
				if err := runCompositorCommand(e, "systemctl", "--user", "set-environment", "PATH="+bin+":"+current); err != nil {
					return count, err
				}
			}
		}
	}
	return count, nil
}

var legacyNiriStartupLine = regexp.MustCompile("^[[:space:]]*spawn-at-startup[[:space:]]+\"([^\"]*/)?inir\"[[:space:]]+\"start\"([[:space:]]*//.*)?[[:space:]]*$|^[[:space:]]*spawn-at-startup[[:space:]]+\"qs\"[[:space:]]+\"-c\"[[:space:]]+\"(ii|inir)\"([[:space:]]*//.*)?[[:space:]]*$")

func LegacyNiriStartup(data []byte) bool {
	for _, line := range strings.Split(string(data), "\n") {
		if legacyNiriStartupLine.MatchString(line) {
			return true
		}
	}
	return false
}

func RemoveLegacyNiriStartup(e Env) (int, error) {
	config, err := integrationPath(e, "XDG_CONFIG_HOME", ".config")
	if err != nil {
		return 0, err
	}
	count := 0
	for _, name := range []string{"config.d/50-startup.kdl", "config.kdl"} {
		path := filepath.Join(config, "niri", name)
		entry, managed, check, err := profileSnapshot(path)
		if err != nil {
			return count, err
		}
		if managed || !LegacyNiriStartup(entry.data) {
			continue
		}
		var kept []string
		for _, line := range strings.SplitAfter(string(entry.data), "\n") {
			if !legacyNiriStartupLine.MatchString(strings.TrimSuffix(line, "\n")) {
				kept = append(kept, line)
			}
		}
		if err := check(); err != nil {
			return count, err
		}
		if _, err := entry.publish([]byte(strings.Join(kept, "")), "", entry.info.Mode().Perm()); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}
