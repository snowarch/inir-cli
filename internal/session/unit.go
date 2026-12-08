package session

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ServiceUnit owns the generated user unit and its managed launcher override.
// A package-managed install uses the package's unit, never a shadow copy.
type ServiceUnit struct {
	Asset, UserDir, Launcher, Mode string
}

const managedOverride = "# Managed locally: iNiR repo-link launcher override\n"

var execStart = regexp.MustCompile(`(?m)^ExecStart=.*$`)
var execStopPost = regexp.MustCompile(`(?m)^ExecStopPost=-.*$`)

func (u ServiceUnit) Path() string { return filepath.Join(u.UserDir, "inir.service") }

func (u ServiceUnit) override() string {
	return filepath.Join(u.UserDir, "inir.service.d", "override.conf")
}

// systemd Exec paths are quoted only when needed; percent and dollar have
// their own expansion rules even inside quotes.
func serviceExec(path string) (string, error) {
	if !filepath.IsAbs(path) || strings.ContainsAny(path, "\r\n\x00") {
		return "", fmt.Errorf("invalid service launcher path: %q", path)
	}
	path = strings.NewReplacer("%", "%%", "$", "$$", "\\", "\\\\", `"`, `\"`).Replace(path)
	if strings.ContainsAny(path, " \t\"\\") {
		path = `"` + path + `"`
	}
	return path, nil
}

func (u ServiceUnit) content() (unit, override []byte, err error) {
	unit, err = os.ReadFile(u.Asset)
	if err != nil {
		return nil, nil, err
	}
	launcher, err := serviceExec(u.Launcher)
	if err != nil {
		return nil, nil, err
	}
	if !execStart.Match(unit) || !execStopPost.Match(unit) {
		return nil, nil, fmt.Errorf("unit asset lacks the launcher contract: %s", u.Asset)
	}
	if u.Mode == "repo-link" {
		return unit, []byte(managedOverride + "[Service]\nExecStart=\nExecStart=" + launcher + " run --session\nExecStopPost=\nExecStopPost=-" + launcher + " cleanup-orphans\n"), nil
	}
	unit = execStart.ReplaceAllLiteral(unit, []byte("ExecStart="+launcher+" run --session"))
	unit = execStopPost.ReplaceAllLiteral(unit, []byte("ExecStopPost=-"+launcher+" cleanup-orphans"))
	return unit, nil, nil
}

func managedUnitOverride(data []byte) bool {
	return bytes.HasPrefix(data, []byte("# Managed locally:"))
}

func protectedUnitFile(path string) bool {
	real := realpath(path)
	return real == "/dev/null" || strings.HasPrefix(real, "/nix/store/") || strings.HasPrefix(realpath(filepath.Dir(path)), "/nix/store/")
}

func fileEquals(path string, want []byte) bool {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	have, err := os.ReadFile(path)
	return err == nil && bytes.Equal(have, want)
}

// legacyPin removes only the obsolete Niri-only dependency, preserving all
// other settings in a personal drop-in.
func (u ServiceUnit) legacyPin() (string, []byte, bool, error) {
	path := filepath.Join(u.UserDir, "inir.service.d", "compositor.conf")
	st, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return path, nil, false, nil
	}
	if err != nil {
		return path, nil, false, err
	}
	if !st.Mode().IsRegular() || protectedUnitFile(path) {
		return path, nil, false, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return path, nil, false, err
	}
	var kept []string
	changed := false
	for _, line := range strings.SplitAfter(string(data), "\n") {
		if strings.TrimSpace(line) == "Requisite=niri.service" {
			changed = true
			continue
		}
		kept = append(kept, line)
	}
	return path, []byte(strings.Join(kept, "")), changed, nil
}

func (u ServiceUnit) NeedsSync() (bool, error) {
	if u.Mode == "package-managed" {
		return false, nil
	}
	unit, override, err := u.content()
	if err != nil {
		return false, err
	}
	if _, _, changed, err := u.legacyPin(); changed || err != nil {
		return changed, err
	}
	if override != nil {
		link, err := os.Readlink(u.Path())
		if err != nil || link == "" || realpath(u.Path()) != realpath(u.Asset) || !fileEquals(u.override(), override) {
			return true, nil
		}
		return false, nil
	}
	if !fileEquals(u.Path(), unit) {
		return true, nil
	}
	have, err := os.ReadFile(u.override())
	return err == nil && managedUnitOverride(have), nil
}

// Sync changes only the owned unit files. It never unmasks a unit, follows a
// destination symlink, overwrites a personal override or starts the shell.
func (u ServiceUnit) Sync() (bool, error) {
	changed, err := u.NeedsSync()
	if err != nil || !changed {
		return false, err
	}
	if protectedUnitFile(u.Path()) || protectedUnitFile(u.override()) {
		return false, fmt.Errorf("service is masked or package-managed; leaving its files alone")
	}
	unit, override, err := u.content()
	if err != nil {
		return false, err
	}
	if st, err := os.Lstat(u.override()); err == nil && !st.Mode().IsRegular() {
		return false, fmt.Errorf("non-regular service override: %s", u.override())
	}
	have, err := os.ReadFile(u.override())
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if override != nil && err == nil && !managedUnitOverride(have) {
		return false, fmt.Errorf("personal service override at %s; leaving it alone", u.override())
	}
	if override != nil {
		if !fileEquals(u.override(), override) {
			if err := writeUnitFile(u.override(), override, ""); err != nil {
				return false, err
			}
		}
		if _, err := os.Readlink(u.Path()); err != nil || realpath(u.Path()) != realpath(u.Asset) {
			if err := writeUnitFile(u.Path(), nil, realpath(u.Asset)); err != nil {
				return false, err
			}
		}
	} else {
		if !fileEquals(u.Path(), unit) {
			if err := writeUnitFile(u.Path(), unit, ""); err != nil {
				return false, err
			}
		}
		if managedUnitOverride(have) {
			if err := os.Remove(u.override()); err != nil {
				return false, err
			}
		}
	}
	if path, data, changed, err := u.legacyPin(); err != nil {
		return false, err
	} else if changed {
		if err := writeUnitFile(path, data, ""); err != nil {
			return false, err
		}
	}
	return true, nil
}

// Stage in the destination directory; rename replaces the entry, not a
// symlink's target. The unit is never transiently missing during a refresh.
func writeUnitFile(path string, data []byte, link string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(dir, ".inir-unit-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	staged := filepath.Join(tmp, "unit")
	defer os.Remove(staged)
	if link != "" {
		err = os.Symlink(link, staged)
	} else {
		err = os.WriteFile(staged, data, 0o644)
	}
	if err != nil {
		return err
	}
	if protectedUnitFile(path) {
		return fmt.Errorf("protected service file: %s", path)
	}
	if st, err := os.Lstat(path); err == nil && !st.Mode().IsRegular() && st.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("not a regular file or link: %s", path)
	}
	if link != "" && strings.HasSuffix(filepath.Dir(path), ".wants") {
		if st, err := os.Lstat(path); err == nil && st.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("not a service link: %s", path)
		}
	}
	return os.Rename(staged, path)
}

// Reload also covers repo-link updates whose symlink did not change, but
// whose source bytes changed since systemd last loaded them.
func (s *Systemd) Reload() error {
	return s.Control(20*time.Second, "daemon-reload")
}

func (s *Systemd) Control(timeout time.Duration, args ...string) error {
	if !s.Usable() {
		return fmt.Errorf("systemd user manager unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	output, err := exec.CommandContext(ctx, "systemctl", append([]string{"--user"}, args...)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl --user %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return nil
}

// A wants plan is shared by the read-only diagnosis and the mutating command.
// Never remove arbitrary regular files or Home Manager's links.
type wantsEdit struct{ path, target, previous string }

func (s *Systemd) wantsPlan(userDir, servicePath string, units []string, packaged, add bool) ([]wantsEdit, error) {
	if len(units) == 0 && add {
		return nil, nil
	}
	expected := map[string]bool{}
	for _, unit := range units {
		expected[unit+".wants"] = true
	}
	var edits []wantsEdit
	dirs, err := filepath.Glob(filepath.Join(userDir, "*.wants"))
	if err != nil {
		return nil, err
	}
	for _, d := range dirs {
		path := filepath.Join(d, "inir.service")
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if expected[filepath.Base(d)] {
			continue
		}
		if info.Mode()&os.ModeSymlink == 0 || protectedUnitFile(path) || realpath(d) != filepath.Join(realpath(userDir), filepath.Base(d)) {
			return nil, fmt.Errorf("non-managed service wiring at %s", path)
		}
		previous, err := os.Readlink(path)
		if err != nil {
			return nil, err
		}
		edits = append(edits, wantsEdit{path: path, previous: previous})
	}
	if !add {
		return edits, nil
	}
	for _, unit := range units {
		path := filepath.Join(userDir, unit+".wants", "inir.service")
		info, err := os.Lstat(path)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		if err == nil {
			if info.Mode()&os.ModeSymlink == 0 {
				return nil, fmt.Errorf("non-link service wiring at %s", path)
			}
			if realpath(path) == realpath(servicePath) {
				continue
			}
			if protectedUnitFile(path) {
				return nil, fmt.Errorf("protected service wiring at %s", path)
			}
		} else if packaged {
			props := s.Show(unit, "LoadState", "Wants")
			if props == nil {
				return nil, fmt.Errorf("cannot inspect %s", unit)
			}
			if props["LoadState"] == "not-found" || strings.Contains(" "+props["Wants"]+" ", " inir.service ") {
				continue
			}
		}
		edits = append(edits, wantsEdit{path: path, target: servicePath})
	}
	return edits, nil
}

func (s *Systemd) WantsChanges(userDir, servicePath string, units []string, packaged bool) (bool, error) {
	edits, err := s.wantsPlan(userDir, servicePath, units, packaged, true)
	return len(edits) > 0, err
}

func (s *Systemd) SyncWants(userDir, servicePath string, units []string, packaged bool) error {
	if !isFile(servicePath) {
		return fmt.Errorf("service unit missing: %s", servicePath)
	}
	edits, err := s.wantsPlan(userDir, servicePath, units, packaged, true)
	if err != nil {
		return err
	}
	if err := s.applyWants(edits); err != nil {
		return err
	}
	if changed, err := s.WantsChanges(userDir, servicePath, units, packaged); err != nil || changed {
		return fmt.Errorf("service wiring not reconciled: %v", err)
	}
	return nil
}

// PruneWants removes obsolete wiring without enabling a disabled service.
func (s *Systemd) PruneWants(userDir, servicePath string, units []string) error {
	if len(units) == 0 {
		return nil
	}
	edits, err := s.wantsPlan(userDir, servicePath, units, false, false)
	if err != nil {
		return err
	}
	return s.applyWants(edits)
}

// DisableService stops the unit and removes only user-owned service links.
// Inspect wiring first so a personal file cannot turn a disable into a partial
// operation. A failed stop must never be reported as a successful disable.
func (s *Systemd) DisableService(userDir string) (bool, error) {
	edits, err := s.wantsPlan(userDir, "", nil, false, false)
	if err != nil {
		return false, err
	}
	props := s.Show("inir.service", "LoadState", "ActiveState", "MainPID")
	if props == nil || props["LoadState"] == "" {
		return false, fmt.Errorf("cannot inspect inir.service")
	}
	if props["LoadState"] != "not-found" || props["MainPID"] != "0" || props["ActiveState"] != "inactive" {
		if err := s.Control(90*time.Second, "stop", "inir.service"); err != nil {
			return false, err
		}
	}
	props = s.Show("inir.service", "ActiveState", "MainPID")
	if props["MainPID"] != "0" || (props["ActiveState"] != "inactive" && props["ActiveState"] != "failed") {
		return false, fmt.Errorf("inir.service did not stop")
	}
	if err := s.applyWants(edits); err != nil {
		return false, err
	}
	remaining, err := s.wantsPlan(userDir, "", nil, false, false)
	if err != nil {
		return false, err
	}
	if len(remaining) != 0 {
		return false, fmt.Errorf("inir.service wiring changed during disable")
	}
	props = s.Show("inir.service", "ActiveState", "MainPID")
	if props["MainPID"] != "0" || (props["ActiveState"] != "inactive" && props["ActiveState"] != "failed") {
		return false, fmt.Errorf("inir.service restarted during disable")
	}
	return len(edits) != 0, nil
}

func (s *Systemd) applyWants(edits []wantsEdit) error {
	for _, edit := range edits {
		if edit.target == "" {
			parent := filepath.Dir(edit.path)
			previous, err := os.Readlink(edit.path)
			if err != nil || previous != edit.previous || protectedUnitFile(edit.path) || realpath(parent) != filepath.Join(realpath(filepath.Dir(parent)), filepath.Base(parent)) {
				return fmt.Errorf("service wiring changed: %s", edit.path)
			}
			if err := os.Remove(edit.path); err != nil {
				return err
			}
		} else if err := writeUnitFile(edit.path, nil, edit.target); err != nil {
			return err
		}
	}
	if len(edits) == 0 {
		return nil
	}
	if err := s.Reload(); err != nil {
		return err
	}
	return nil
}

// StartService is shared by explicit service operations and Doctor. A skipped
// ExecCondition or an unexpected KillMode is not a successful shell start.
func (s *Systemd) StartService(action string) error {
	if action != "start" && action != "restart" {
		return fmt.Errorf("invalid service operation: %s", action)
	}
	props := s.Show("inir.service", "LoadState", "KillMode")
	if props["LoadState"] != "loaded" || props["KillMode"] != "process" {
		return fmt.Errorf("inir.service unavailable or KillMode is not process; run inir service install")
	}
	if err := s.Control(90*time.Second, action, "inir.service"); err != nil {
		return err
	}
	props = s.Show("inir.service", "ActiveState", "MainPID", "Result")
	pid, _ := strconv.Atoi(props["MainPID"])
	if props["ActiveState"] != "active" || pid <= 0 {
		return fmt.Errorf("inir.service did not start (state %s, result %s); run inir service logs", props["ActiveState"], props["Result"])
	}
	return nil
}

// MatchManagerSession refuses to act on a login's supervisor from a nested
// compositor, or from a stale graphical environment. Jay has two names for
// its one display; only the privileged one runs the shell.
func MatchManagerSession(e Env, sd *Systemd) error {
	manager := Env(sd.Environment())
	display := ShellDisplay(e)
	if display == "" || display != ShellDisplay(manager) || Compositor(e) != Compositor(manager) || Compositor(e) == "" {
		return fmt.Errorf("this is not the systemd graphical session")
	}
	for _, key := range []string{"NIRI_SOCKET", "UMBRIEL_SOCKET", "HYPRLAND_INSTANCE_SIGNATURE"} {
		if e.Get(key) != "" && manager.Get(key) != "" && e.Get(key) != manager.Get(key) {
			return fmt.Errorf("this is not the systemd compositor instance")
		}
	}
	if err := Probe(e); err != nil {
		return fmt.Errorf("compositor session unavailable: %w", err)
	}
	return nil
}
