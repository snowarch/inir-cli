package doctor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// versionRecord accepts actual JSON even on systems without jq. The two
// identifying fields must be strings, not arbitrary JSON values.
func versionRecord(data []byte) map[string]any {
	var record map[string]any
	if json.Unmarshal(data, &record) != nil {
		return nil
	}
	for _, key := range []string{"version", "commit"} {
		value, ok := record[key].(string)
		if !ok || strings.TrimSpace(value) == "" {
			return nil
		}
	}
	return record
}

func (c *checker) versionTracking(s *step) {
	file := filepath.Join(c.e.ConfDir, "version.json")
	legacy := filepath.Join(c.e.ConfigHome, "illogical-impulse", "version.json")
	marker := filepath.Join(c.e.ConfDir, "installed_true")
	old, err := os.ReadFile(file)
	missing := errors.Is(err, os.ErrNotExist)
	if err != nil && !missing {
		s.fail("Version tracking cannot be read: " + err.Error())
		return
	}
	if versionRecord(old) != nil {
		s.pass("Version tracking OK")
		return
	}

	var source, fix string
	var replacement []byte
	installed := isFile(marker)
	problem := "Version tracking incomplete"
	if missing {
		problem = "Version tracking missing"
	}
	// The actual installed payload takes precedence over the legacy config.
	if installed && c.e.RuntimeDir != "" {
		runtimeFile := filepath.Join(c.e.RuntimeDir, "version.json")
		if data, err := os.ReadFile(runtimeFile); err == nil && versionRecord(data) != nil {
			source, replacement = runtimeFile, data
			fix = "Repaired version tracking from runtime metadata"
			if missing {
				fix = "Created version tracking from runtime metadata"
			}
		}
	}
	if replacement == nil && missing {
		if data, err := os.ReadFile(legacy); err == nil && versionRecord(data) != nil {
			source, replacement = legacy, data
			fix = "Migrated version tracking to active config directory"
		}
	}
	if replacement == nil && !installed {
		s.pass("Version tracking OK (not marked installed)")
		return
	}
	// A repo-copy may still run a previous commit: do not stamp it with
	// the current checkout. A repo-link actually runs that checkout.
	reconstructed := false
	if replacement == nil && c.e.RuntimeDir != "" && isCheckout(c.e.RepoRoot) && realpath(c.e.RuntimeDir) == realpath(c.e.RepoRoot) {
		data, err := c.linkedVersion(old)
		if err != nil {
			s.fail(problem + ": " + err.Error())
			return
		}
		replacement = data
		reconstructed = true
		fix = "Reconstructed version tracking from the linked checkout"
	}
	if replacement == nil {
		s.fail(problem + ": no verified installed version record")
		s.hint("Restore the installed version.json from a snapshot, or reinstall the runtime")
		return
	}
	s.mend(problem, fix, func() error {
		// Revalidate both the destination and the evidence immediately
		// before modifying the record. Keep the old bytes if it was corrupt.
		if isSymlink(file) {
			return fmt.Errorf("%s is a symbolic link", file)
		}
		current, readErr := os.ReadFile(file)
		if (missing && !errors.Is(readErr, os.ErrNotExist)) || (!missing && (readErr != nil || !bytes.Equal(current, old))) {
			return fmt.Errorf("%s changed meanwhile", file)
		}
		if source != "" {
			if current, err := os.ReadFile(source); err != nil || !bytes.Equal(current, replacement) {
				return fmt.Errorf("%s changed meanwhile", source)
			}
		}
		if reconstructed {
			// The checkout could have moved after the check. Rebuild the
			// record from its current identity, but refuse a different HEAD.
			current, err := c.linkedVersion(old)
			if err != nil || versionRecord(current)["commit"] != versionRecord(replacement)["commit"] ||
				versionRecord(current)["version"] != versionRecord(replacement)["version"] {
				return errors.New("linked checkout changed meanwhile")
			}
		}
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		if !missing {
			if err := keepCopy(file); err != nil {
				return err
			}
		}
		return replaceFile(file, replacement)
	})
}

func (c *checker) linkedVersion(old []byte) ([]byte, error) {
	if !isCheckout(c.e.RepoRoot) || realpath(c.e.RuntimeDir) != realpath(c.e.RepoRoot) {
		return nil, errors.New("runtime is no longer linked to the checkout")
	}
	data, err := os.ReadFile(filepath.Join(c.e.RepoRoot, "VERSION"))
	if err != nil {
		return nil, err
	}
	version, _, _ := strings.Cut(string(data), "\n")
	version = strings.TrimSpace(version)
	commit, code := stdout(5*time.Second, "git", "-C", c.e.RepoRoot, "rev-parse", "--short", "HEAD")
	commit = strings.TrimSpace(commit)
	if version == "" || commit == "" || code != 0 {
		return nil, errors.New("linked checkout has no usable version or commit")
	}
	// Preserve any fields we can read from an incomplete record. Set the
	// ownership and update strategy from the proven linked runtime.
	record := map[string]any{}
	decoder := json.NewDecoder(bytes.NewReader(old))
	decoder.UseNumber()
	if decoder.Decode(&record) != nil || !json.Valid(old) || record == nil {
		record = map[string]any{}
	}
	record["version"], record["commit"], record["source"] = version, commit, "doctor"
	stamp := firstString(record, "installedAt", "installed_at")
	if stamp == "" {
		stamp = time.Now().Format(time.RFC3339)
	}
	for _, pair := range []struct{ a, b, value string }{
		{"installed_at", "installedAt", stamp},
		{"repo_path", "repoPath", c.e.RepoRoot},
		{"install_mode", "installMode", "repo-link"},
		{"update_strategy", "updateStrategy", "repo-setup"},
		{"package_manager", "packageManager", ""},
		{"package_name", "packageName", ""},
		{"package_update_hint", "packageUpdateHint", ""},
	} {
		record[pair.a], record[pair.b] = pair.value, pair.value
	}
	if _, ok := record["dependencies"]; !ok {
		record["dependencies"] = "setup"
	}
	encoded, err := json.MarshalIndent(record, "", "  ")
	return append(encoded, '\n'), err
}
