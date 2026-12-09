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
func versionObject(data []byte) map[string]any {
	var record map[string]any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if !json.Valid(data) || decoder.Decode(&record) != nil {
		return nil
	}
	return record
}

func versionRecord(data []byte) map[string]any {
	record := versionObject(data)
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
	installed := isFile(marker)
	linked := installed && c.e.RuntimeDir != "" && isCheckout(c.e.RepoRoot) && realpath(c.e.RuntimeDir) == realpath(c.e.RepoRoot)
	if c.e.Version().InstallMode() == "package-managed" {
		if versionRecord(old) != nil {
			s.pass("Version tracking OK (package-managed)")
		} else {
			s.pass("Version tracking is owned by the runtime package")
		}
		return
	}
	if versionRecord(old) != nil && !linked {
		s.pass("Version tracking OK")
		return
	}
	var source, fix string
	var replacement []byte
	reconstructed := false
	problem := "Version tracking incomplete"
	if missing {
		problem = "Version tracking missing"
	}
	// A linked checkout's VERSION and Git identity outrank any historical,
	// ignored version.json lying in that working tree. A copied payload keeps
	// its own installed-generation metadata even after the source advances.
	if linked {
		data, err := c.linkedVersion(old)
		if err != nil {
			s.fail(problem + ": " + err.Error())
			return
		}
		if sameVersionIdentity(old, data) && firstString(versionRecord(old), "installMode", "install_mode") == "repo-link" {
			s.pass("Version tracking OK")
			return
		}
		if versionRecord(old) != nil {
			problem = "Version tracking is stale for the linked checkout"
		}
		replacement, reconstructed = data, true
		fix = "Reconstructed version tracking from the linked checkout"
	}
	if replacement == nil && installed && c.e.RuntimeDir != "" {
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
	if replacement == nil {
		s.fail(problem + ": no verified installed version record")
		s.hint("Restore the installed version.json from a snapshot, or reinstall the runtime")
		return
	}
	s.mend(problem, fix, func() error {
		return publishVersionRecord(file, old, missing, replacement, func() error {
			if source != "" {
				if current, err := os.ReadFile(source); err != nil || !bytes.Equal(current, replacement) {
					return fmt.Errorf("%s changed meanwhile", source)
				}
			}
			if reconstructed {
				current, err := c.linkedVersion(old)
				if err != nil || !sameVersionIdentity(current, replacement) {
					return errors.New("linked checkout changed meanwhile")
				}
			}
			return nil
		})
	})
}

func publishVersionRecord(path string, old []byte, missing bool, replacement []byte, validate func() error) error {
	return publishVersionReplacement(path, old, missing, replacement, true, validate)
}

// Repair retains the original record. Expected installation writes do not
// accumulate repair backups, but corrupt originals must still be preserved.
func publishVersionReplacement(path string, old []byte, missing bool, replacement []byte, keepBackup bool, validate func() error) error {
	mode := os.FileMode(0o600)
	var original os.FileInfo
	check := func() error {
		info, err := os.Lstat(path)
		if missing && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if missing || err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("%s is not the original regular version record", path)
		}
		if original != nil && (!os.SameFile(original, info) || original.Mode() != info.Mode()) {
			return fmt.Errorf("%s changed identity or permissions meanwhile", path)
		}
		current, _, err := readOptionalVersion(path)
		if err != nil || !bytes.Equal(current, old) {
			return fmt.Errorf("%s changed meanwhile", path)
		}
		if original == nil {
			original, mode = info, info.Mode().Perm()
		}
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	if !missing && bytes.Equal(old, replacement) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".version-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(replacement)
	if err := errors.Join(err, tmp.Chmod(mode), tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err := validate(); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	if !missing && keepBackup {
		backup, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".bak-"+time.Now().Format("20060102-150405")+"-*")
		if err != nil {
			return err
		}
		_, err = backup.Write(old)
		if err := errors.Join(err, backup.Chmod(mode), backup.Sync(), backup.Close()); err != nil {
			os.Remove(backup.Name())
			return err
		}
	}
	if err := check(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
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
	record := versionObject(old)
	if record == nil {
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

func sameVersionIdentity(a, b []byte) bool {
	ar, br := versionRecord(a), versionRecord(b)
	if ar == nil || br == nil || ar["version"] != br["version"] {
		return false
	}
	ac, bc := ar["commit"].(string), br["commit"].(string)
	return ac == bc || (len(ac) >= 7 && len(bc) >= 7 && (strings.HasPrefix(ac, bc) || strings.HasPrefix(bc, ac)))
}
