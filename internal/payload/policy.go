package payload

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

type exclusions struct {
	Names     []string            `json:"excludedNames"`
	Prefixes  []string            `json:"excludedNamePrefixes"`
	Suffixes  []string            `json:"excludedNameSuffixes"`
	Paths     []string            `json:"excludedPaths"`
	Directory map[string][]string `json:"excludedDirectorySuffixes"`
}

type Tree struct {
	root   *os.Root
	name   string
	info   fs.FileInfo
	rules  exclusions
	files  []string
	dirs   []string
	policy map[string][]byte
}

func Open(name string) (*Tree, error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return nil, err
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, err
	}
	t := &Tree{root: root, name: abs, policy: make(map[string][]byte)}
	if err := t.load(); err != nil {
		root.Close()
		return nil, err
	}
	return t, nil
}

func (t *Tree) Close() error { return t.root.Close() }

func (t *Tree) load() error {
	var err error
	t.info, err = t.root.Stat(".")
	if err != nil {
		return err
	}
	for _, name := range []string{"runtime-exclusions.json", "runtime-root-files.txt", "runtime-payload-dirs.txt"} {
		data, err := t.root.ReadFile("sdata/" + name)
		if err != nil {
			return fmt.Errorf("runtime payload policy %s: %w", name, err)
		}
		t.policy[name] = data
	}
	if err := json.Unmarshal(t.policy["runtime-exclusions.json"], &t.rules); err != nil {
		return fmt.Errorf("invalid runtime exclusion policy: %w", err)
	}
	if t.rules.Names == nil || t.rules.Prefixes == nil || t.rules.Suffixes == nil || t.rules.Paths == nil || t.rules.Directory == nil {
		return errors.New("runtime exclusion policy requires string arrays and directory rules")
	}
	for _, values := range [][]string{t.rules.Names, t.rules.Prefixes, t.rules.Suffixes} {
		for _, value := range values {
			if value == "" || strings.ContainsAny(value, "/\x00\n\r\t") {
				return fmt.Errorf("invalid runtime exclusion: %q", value)
			}
		}
	}
	for _, value := range t.rules.Paths {
		if !relative(value) {
			return fmt.Errorf("invalid excluded runtime path: %q", value)
		}
	}
	for dir, suffixes := range t.rules.Directory {
		if !relative(dir) || suffixes == nil {
			return fmt.Errorf("invalid runtime directory rule: %q", dir)
		}
		for _, suffix := range suffixes {
			if suffix == "" || strings.ContainsAny(suffix, "/\x00\n\r\t") {
				return fmt.Errorf("invalid runtime directory suffix: %q", suffix)
			}
		}
	}
	if t.files, err = list(t.policy["runtime-root-files.txt"]); err != nil {
		return err
	}
	if t.dirs, err = list(t.policy["runtime-payload-dirs.txt"]); err != nil {
		return err
	}
	return nil
}

func relative(name string) bool {
	return name != "." && fs.ValidPath(name) && !strings.ContainsAny(name, "\x00\n\r\t:\\")
}

func list(data []byte) ([]string, error) {
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !relative(line) {
			return nil, fmt.Errorf("invalid runtime path: %q", line)
		}
		out = append(out, line)
	}
	if len(out) == 0 {
		return nil, errors.New("runtime payload list is empty")
	}
	return out, nil
}

func (r exclusions) excludes(name string, installed bool) bool {
	parts := strings.Split(name, "/")
	for i, part := range parts {
		if slices.Contains(r.Names, part) {
			return true
		}
		for _, prefix := range r.Prefixes {
			if strings.HasPrefix(part, prefix) {
				return true
			}
		}
		for _, suffix := range r.Suffixes {
			if strings.HasSuffix(part, suffix) {
				return true
			}
		}
		parent := strings.Join(parts[:i], "/")
		for _, suffix := range r.Directory[parent] {
			if strings.HasSuffix(part, suffix) {
				return true
			}
		}
	}
	for _, excluded := range r.Paths {
		if installed && !strings.HasPrefix(excluded, "assets/") {
			continue
		}
		if beneath(name, excluded) {
			return true
		}
	}
	return false
}

func beneath(name, parent string) bool {
	return name == parent || strings.HasPrefix(name, parent+"/")
}

func (t *Tree) unchanged() error {
	info, err := os.Stat(t.name)
	if err != nil || !os.SameFile(t.info, info) {
		return errors.New("runtime directory changed meanwhile")
	}
	for name, original := range t.policy {
		current, err := t.root.ReadFile("sdata/" + name)
		if err != nil || !bytes.Equal(original, current) {
			return fmt.Errorf("runtime payload policy changed meanwhile: %s", name)
		}
	}
	return nil
}

func (t *Tree) Filters(subdir string) ([]string, error) {
	if subdir != "" && !relative(subdir) {
		return nil, fmt.Errorf("invalid runtime subdirectory: %q", subdir)
	}
	var rules []string
	for _, name := range t.rules.Names {
		rules = append(rules, escapeFilter(name))
	}
	for _, prefix := range t.rules.Prefixes {
		rules = append(rules, escapeFilter(prefix)+"*")
	}
	for _, suffix := range t.rules.Suffixes {
		rules = append(rules, "*"+escapeFilter(suffix))
	}
	for _, name := range t.rules.Paths {
		if subdir == "" {
			rules = append(rules, "/"+escapeFilter(name))
		} else if strings.HasPrefix(name, subdir+"/") {
			rules = append(rules, "/"+escapeFilter(strings.TrimPrefix(name, subdir+"/")))
		}
	}
	dirs := make([]string, 0, len(t.rules.Directory))
	for dir := range t.rules.Directory {
		dirs = append(dirs, dir)
	}
	slices.Sort(dirs)
	for _, dir := range dirs {
		for _, suffix := range t.rules.Directory[dir] {
			if subdir == "" {
				rules = append(rules, "/"+escapeFilter(dir)+"/*"+escapeFilter(suffix))
			} else if dir == subdir {
				rules = append(rules, "/*"+escapeFilter(suffix))
			} else if strings.HasPrefix(dir, subdir+"/") {
				rules = append(rules, "/"+escapeFilter(strings.TrimPrefix(dir, subdir+"/"))+"/*"+escapeFilter(suffix))
			}
		}
	}
	for i, rule := range rules {
		switch rule {
		case "__pycache__", ".ruff_cache", "*.pyc", "*.qmlc", "*.jsc":
			rules[i] = "--filter=-p " + rule
		default:
			rules[i] = "--exclude=" + rule
		}
	}
	return rules, nil
}

func escapeFilter(name string) string {
	return strings.NewReplacer("\\", "\\\\", "*", "\\*", "?", "\\?", "[", "\\[").Replace(name)
}

func codeFile(name string) bool {
	ext := path.Ext(name)
	return len(path.Base(name)) > len(ext) && slices.Contains([]string{".qml", ".js", ".py", ".sh", ".fish"}, ext)
}
