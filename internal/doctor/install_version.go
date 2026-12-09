package doctor

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Setup and Doctor publish the same record. Explicit setup overrides take
// precedence, while the package's payload is the authority for packaged installs.
func (e *Env) installVersionFields(version, commit, source string) map[string]string {
	var payload map[string]any
	if !exists(filepath.Join(e.RepoRoot, ".git")) {
		if data, _, err := readOptionalVersion(filepath.Join(e.RepoRoot, "version.json")); err == nil {
			payload = versionObject(data)
		}
	}
	mode := e.Getenv("INIR_INSTALL_MODE")
	if mode == "" {
		switch {
		case firstString(payload, "installMode", "install_mode") == "package-managed":
			mode = "package-managed"
		case realpath(filepath.Join(e.ConfigHome, "quickshell", "inir")) == realpath(e.RepoRoot):
			mode = "repo-link"
		case isCheckout(e.RepoRoot):
			mode = "repo-copy"
		default:
			mode = "unknown"
		}
	}
	strategy := e.Getenv("INIR_UPDATE_STRATEGY")
	if strategy == "" {
		switch mode {
		case "repo-copy", "repo-link":
			strategy = "repo-setup"
		case "package-managed":
			strategy = "package-manager"
		default:
			strategy = "unknown"
		}
	}
	repo := e.Getenv("INIR_REPO_PATH")
	if repo == "" && strategy == "repo-setup" {
		repo = e.RepoRoot
	}
	dependencies := e.Getenv("INIR_DEPENDENCIES")
	if dependencies == "" {
		dependencies = e.Version().Field("dependencies")
	}
	if dependencies == "" {
		dependencies = "setup"
	}
	fields := map[string]string{"version": version, "commit": commit, "source": source, "dependencies": dependencies}
	for _, pair := range []struct{ camel, snake, value string }{
		{"repoPath", "repo_path", repo}, {"installMode", "install_mode", mode}, {"updateStrategy", "update_strategy", strategy},
		{"packageManager", "package_manager", e.envOr("INIR_PACKAGE_MANAGER", firstString(payload, "packageManager", "package_manager"))},
		{"packageName", "package_name", e.envOr("INIR_PACKAGE_NAME", firstString(payload, "packageName", "package_name"))},
		{"packageUpdateHint", "package_update_hint", e.envOr("INIR_PACKAGE_UPDATE_HINT", firstString(payload, "packageUpdateHint", "package_update_hint"))},
	} {
		fields[pair.camel], fields[pair.snake] = pair.value, pair.value
	}
	return fields
}

func installationRecord(old []byte, fields map[string]string) ([]byte, error) {
	record := versionObject(old)
	if record == nil {
		record = map[string]any{}
	}
	changed := false
	for key, value := range fields {
		if record[key] != value {
			record[key] = value
			changed = true
		}
	}
	stamp := firstString(record, "installedAt", "installed_at")
	if !changed && stamp != "" && record["installedAt"] == stamp && record["installed_at"] == stamp {
		return old, nil
	}
	if changed || stamp == "" {
		stamp = time.Now().Format(time.RFC3339)
	}
	record["installedAt"], record["installed_at"] = stamp, stamp
	data, err := json.MarshalIndent(record, "", "  ")
	return append(data, '\n'), err
}

func regularVersionDestination(path string) ([]byte, bool, error) {
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("preserving nonregular version destination: %s", path)
	} else if err != nil && !os.IsNotExist(err) {
		return nil, false, err
	}
	return readOptionalVersion(path)
}

func (e *Env) WriteInstallVersion(file, version, commit, source string, legacy bool) error {
	for _, path := range []string{file, e.ConfigHome, e.ConfDir, e.RepoRoot} {
		if !filepath.IsAbs(path) {
			return errors.New("installation paths must be absolute")
		}
	}
	profile := filepath.Join(e.ConfDir, "version.json")
	runtime := filepath.Join(e.ConfigHome, "quickshell", "inir", "version.json")
	file = filepath.Clean(file)
	if file != profile && (legacy || file != runtime) {
		return errors.New("invalid installed version destination")
	}
	if strings.TrimSpace(version) == "" || strings.TrimSpace(commit) == "" {
		return errors.New("missing installation version or commit")
	}
	fields := e.installVersionFields(version, commit, source)
	if file == runtime && realpath(filepath.Dir(file)) == realpath(e.RepoRoot) {
		return errors.New("refusing to write installed metadata into the source checkout")
	}
	validate := func() error {
		if source == "rollback" || fields["installMode"] == "package-managed" || !isCheckout(e.RepoRoot) {
			return nil
		}
		data, err := os.ReadFile(filepath.Join(e.RepoRoot, "VERSION"))
		line, _, _ := strings.Cut(string(data), "\n")
		head, code := stdout(5*time.Second, "git", "-C", e.RepoRoot, "rev-parse", "HEAD")
		head = strings.TrimSpace(head)
		if err != nil || code != 0 || strings.Join(strings.Fields(line), "") != version || !(head == commit || len(commit) >= 7 && strings.HasPrefix(head, commit)) {
			return errors.New("source checkout version changed during installation")
		}
		return nil
	}
	old, missing, err := regularVersionDestination(file)
	if err != nil {
		return err
	}
	replacement, err := installationRecord(old, fields)
	if err != nil {
		return err
	}
	if err := validate(); err != nil {
		return err
	}
	if legacy {
		// Preflight the compatibility file before publishing the authoritative
		// JSON. If either publication fails, setup must report/roll back.
		path := filepath.Join(e.ConfDir, "version")
		before, absent, err := regularVersionDestination(path)
		if err != nil {
			return err
		}
		if err := publishVersionReplacement(path, before, absent, []byte(version+"\n"), false, func() error { return nil }); err != nil {
			return err
		}
	}
	return publishVersionReplacement(file, old, missing, replacement, versionObject(old) == nil, validate)
}

func InstallVersionCommand(args []string, out, errOut io.Writer) int {
	if len(args) == 1 && args[0] == "--probe" {
		fmt.Fprintln(out, "version-record-v1")
		return 0
	}
	if len(args) != 8 || (args[0] != "write" && args[0] != "set") {
		fmt.Fprintln(errOut, "version-record: expected write|set FILE REPO CONFIG_HOME PROFILE VERSION COMMIT SOURCE")
		return 2
	}
	e := &Env{Home: os.Getenv("HOME"), RepoRoot: args[2], ConfigHome: args[3], ConfDir: args[4], Getenv: os.Getenv}
	e.RuntimeDir = e.runtimeShellDir()
	if err := e.WriteInstallVersion(args[1], args[5], args[6], args[7], args[0] == "set"); err != nil {
		fmt.Fprintln(errOut, "version-record:", err)
		return 1
	}
	return 0
}
