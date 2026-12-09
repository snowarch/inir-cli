package doctor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type UpdateContext struct {
	RepoPath       string `json:"repoPath"`
	RepoFound      bool   `json:"repoFound"`
	InstallMode    string `json:"installMode"`
	UpdateStrategy string `json:"updateStrategy"`
	InstallSource  string `json:"installSource"`
	LocalVersion   string `json:"localVersion"`
}

func (e *Env) installedPayloadIs(payload string) bool {
	for _, dir := range e.runtimeCandidates() {
		if isFile(filepath.Join(dir, "shell.qml")) {
			return realpath(dir) == payload
		}
	}
	return false
}

func readOptionalVersion(path string) ([]byte, bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s is not a regular version record", path)
	}
	data, err := io.ReadAll(f)
	return data, false, err
}

func packageVersion(record map[string]any) bool {
	return firstString(record, "installMode", "install_mode") == "package-managed" ||
		firstString(record, "updateStrategy", "update_strategy") == "package-manager" ||
		firstString(record, "packageName", "package_name") != ""
}

func versionText(payload string, record map[string]any) string {
	if v := firstString(record, "version"); v != "" && v != "0.0.0" {
		return v
	}
	data, _ := os.ReadFile(filepath.Join(payload, "VERSION"))
	line, _, _ := strings.Cut(string(data), "\n")
	return strings.TrimSpace(line)
}

func (e *Env) updateRepo(payload string, profile, installed map[string]any, owned bool) string {
	for _, candidate := range []string{payload, firstString(profile, "repoPath", "repo_path"), firstString(installed, "repoPath", "repo_path")} {
		if strings.HasPrefix(candidate, "~/") {
			candidate = filepath.Join(e.Home, candidate[2:])
		}
		if filepath.IsAbs(candidate) && isCheckout(candidate) {
			return realpath(candidate)
		}
	}
	if !owned {
		return ""
	}
	for _, relative := range []string{"illogical-impulse", "inir", "iNiR", ".local/src/illogical-impulse", ".local/src/inir", "Projects/illogical-impulse", "Projects/inir", "Downloads/illogical-impulse", "Downloads/inir", "src/illogical-impulse", "src/inir"} {
		candidate := filepath.Join(e.Home, relative)
		if isCheckout(candidate) {
			return realpath(candidate)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	var found string
	home := realpath(e.Home)
	err := filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
		if time.Now().After(deadline) {
			return fs.SkipAll
		}
		if err != nil || !d.IsDir() || path == home {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			return fs.SkipDir
		}
		rel, _ := filepath.Rel(home, path)
		if name := d.Name(); (name == "inir" || name == "illogical-impulse" || name == "ii") && isCheckout(path) {
			if found != "" && found != realpath(path) {
				found = ""
				return fs.SkipAll
			}
			found = realpath(path)
			return fs.SkipDir
		}
		if strings.Count(rel, string(filepath.Separator)) >= 1 {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil || time.Now().After(deadline) {
		return ""
	}
	return found
}

func (e *Env) ResolveUpdateContext(runtime string) (UpdateContext, error) {
	result := UpdateContext{InstallMode: "unknown", UpdateStrategy: "unknown", InstallSource: "unknown"}
	if !filepath.IsAbs(runtime) || !isFile(filepath.Join(runtime, "shell.qml")) {
		return result, errors.New("invalid shell payload")
	}
	payload := realpath(runtime)
	result.RepoPath = payload
	owned := e.installedPayloadIs(payload)
	profilePath := filepath.Join(e.ConfDir, "version.json")
	var profileBytes []byte
	missing := true
	var err error
	if owned {
		profileBytes, missing, err = readOptionalVersion(profilePath)
		if err != nil {
			return result, err
		}
	}
	runtimePath := filepath.Join(payload, "version.json")
	runtimeBytes, _, err := readOptionalVersion(runtimePath)
	if err != nil {
		return result, err
	}
	profile, installed := versionObject(profileBytes), versionObject(runtimeBytes)
	if packageVersion(installed) || packageVersion(profile) {
		record := installed
		if !packageVersion(installed) {
			record = profile
		}
		result.InstallMode, result.UpdateStrategy = "package-managed", "package-manager"
		result.LocalVersion = versionText(payload, record)
		if source := firstString(record, "installSource", "install_source", "source"); source != "" {
			result.InstallSource = source
		}
		return result, nil
	}

	record := versionRecord(profileBytes)
	fromRuntime := record == nil
	if fromRuntime {
		record = versionRecord(runtimeBytes)
	}
	result.LocalVersion = versionText(payload, record)
	if source := firstString(record, "installSource", "install_source", "source"); source != "" {
		result.InstallSource = source
	}
	repo := e.updateRepo(payload, profile, installed, owned)
	if repo == "" {
		return result, nil
	}
	result.RepoPath, result.RepoFound = repo, true
	result.InstallMode, result.UpdateStrategy = "repo-copy", "repo-setup"
	marked := owned && isFile(filepath.Join(e.ConfDir, "installed_true"))
	if repo == payload {
		result.InstallMode = "repo-link"
		linked := *e
		linked.RepoRoot, linked.RuntimeDir = repo, payload
		c := &checker{e: &linked}
		replacement, err := c.linkedVersion(profileBytes)
		if err != nil {
			return result, err
		}
		result.LocalVersion = versionText(payload, versionRecord(replacement))
		if marked && (!sameVersionIdentity(profileBytes, replacement) || firstString(profile, "installMode", "install_mode") != "repo-link" || firstString(profile, "updateStrategy", "update_strategy") != "repo-setup" || realpath(firstString(profile, "repoPath", "repo_path")) != repo) {
			err = publishVersionRecord(profilePath, profileBytes, missing, replacement, func() error {
				current, err := c.linkedVersion(profileBytes)
				if err != nil || !e.installedPayloadIs(payload) || !sameVersionIdentity(current, replacement) {
					return errors.New("linked payload changed meanwhile")
				}
				return nil
			})
			if err != nil {
				return result, err
			}
		}
		return result, nil
	}
	if !marked || record == nil {
		return result, nil
	}
	changed := fromRuntime
	for _, field := range []struct{ key, value string }{
		{"repoPath", repo}, {"repo_path", repo}, {"installMode", "repo-copy"}, {"install_mode", "repo-copy"},
		{"updateStrategy", "repo-setup"}, {"update_strategy", "repo-setup"},
	} {
		if record[field.key] != field.value {
			record[field.key] = field.value
			changed = true
		}
	}
	if !changed {
		return result, nil
	}
	replacement, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return result, err
	}
	err = publishVersionRecord(profilePath, profileBytes, missing, append(replacement, '\n'), func() error {
		if !e.installedPayloadIs(payload) || !isCheckout(repo) {
			return errors.New("runtime or update checkout changed meanwhile")
		}
		if fromRuntime {
			current, _, err := readOptionalVersion(runtimePath)
			if err != nil || !bytes.Equal(current, runtimeBytes) {
				return fmt.Errorf("%s changed meanwhile", runtimePath)
			}
		}
		return nil
	})
	return result, err
}
