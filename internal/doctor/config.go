package doctor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

func (c *checker) configFile() string { return filepath.Join(c.e.ConfDir, "config.json") }

// config is what the person changed, empty when there is no readable file.
func (c *checker) config() map[string]any {
	m := map[string]any{}
	readJSON(c.configFile(), &m)
	return m
}

// setConfig changes the file the way the shell writes it (sorted keys, four spaces); the running shell reads it again.
func (c *checker) setConfig(change func(map[string]any)) error {
	data, err := os.ReadFile(c.configFile())
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	m := map[string]any{}
	if err := dec.Decode(&m); err != nil {
		return err
	}
	change(m)
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "    ")
	if err := enc.Encode(m); err != nil {
		return err
	}
	return replaceFile(c.configFile(), out.Bytes())
}

// put sets a dotted key in decoded JSON.
func put(m map[string]any, keys []string, v any) {
	for _, k := range keys[:len(keys)-1] {
		next, ok := m[k].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[k] = next
		}
		m = next
	}
	m[keys[len(keys)-1]] = v
}

func (c *checker) userConfig(s *step) {
	cfg := c.configFile()
	if !isFile(cfg) {
		s.pass("User config (using defaults)")
		return
	}
	data, err := os.ReadFile(cfg)
	if err != nil {
		s.fail("The settings file cannot be read: " + err.Error())
		return
	}
	if isObject(data) || len(bytes.TrimSpace(data)) == 0 {
		s.pass("User config valid")
		return
	}
	repaired, how := tidyJSON(data), "Repaired the settings file's syntax; every setting kept"
	if !isObject(repaired) {
		from := c.lastGoodConfig()
		repaired, how = []byte("{}\n"), "Started the settings file again"
		if from != "" {
			if repaired, err = os.ReadFile(from); err != nil {
				s.fail("Invalid JSON: " + cfg)
				return
			}
			how = "Restored the settings from " + from
		}
	}
	s.mend(fmt.Sprintf("The settings file is broken (%s): %s", syntaxAt(data), cfg),
		how+" (the broken one is beside it, .bak-…)", func() error {
			if err := keepCopy(cfg); err != nil {
				return err
			}
			return replaceFile(cfg, repaired)
		})
}

func isObject(data []byte) bool {
	var m map[string]any
	return json.Unmarshal(data, &m) == nil && m != nil
}

// syntaxAt says where JSON stops making sense.
func syntaxAt(data []byte) string {
	var v map[string]any
	var syntax *json.SyntaxError
	if err := json.Unmarshal(data, &v); errors.As(err, &syntax) {
		upto := data[:min(int(syntax.Offset), len(data))]
		return fmt.Sprintf("line %d", bytes.Count(upto, []byte("\n"))+1)
	}
	return "not an object"
}

// tidyJSON takes out what hand edits leave behind: comments, commas before a closing bracket, a byte order mark and
// text after the last bracket.
func tidyJSON(data []byte) []byte {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	var out []byte
	text, depth := false, 0
	for i := 0; i < len(data); i++ {
		b := data[i]
		switch {
		case text:
			out = append(out, b)
			if b == '\\' && i+1 < len(data) {
				i++
				out = append(out, data[i])
			} else if b == '"' {
				text = false
			}
		case b == '/' && i+1 < len(data) && data[i+1] == '/':
			for i+1 < len(data) && data[i+1] != '\n' {
				i++
			}
		case b == '/' && i+1 < len(data) && data[i+1] == '*':
			end := bytes.Index(data[i+2:], []byte("*/"))
			if end < 0 {
				return out
			}
			i += end + 3
		case b == '}' || b == ']':
			trimmed := bytes.TrimRight(out, " \t\r\n")
			if n := len(trimmed); n > 0 && trimmed[n-1] == ',' {
				out = append(trimmed[:n-1], out[n:]...)
			}
			out = append(out, b)
			if depth--; depth == 0 {
				return append(out, '\n')
			}
		default:
			text = b == '"'
			if b == '{' || b == '[' {
				depth++
			}
			out = append(out, b)
		}
	}
	return out
}

// lastGoodConfig is the newest copy of the settings that still reads.
func (c *checker) lastGoodConfig() string {
	var found []string
	for _, p := range []string{"config.json.bak*", "config.json.unreadable", "backups/*/config.json", "backups/*/.config/inir/config.json"} {
		m, _ := filepath.Glob(filepath.Join(c.e.ConfDir, p))
		found = append(found, m...)
	}
	age := map[string]time.Time{}
	for _, f := range found {
		if st, err := os.Stat(f); err == nil {
			age[f] = st.ModTime()
		}
	}
	sort.Slice(found, func(i, j int) bool { return age[found[i]].After(age[found[j]]) })
	for _, f := range found {
		if data, err := os.ReadFile(f); err == nil && isObject(data) {
			return f
		}
	}
	return ""
}
