package doctor

import (
	"bytes"
	"fmt"
	"github.com/snowarch/inir-cli/internal/session"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// service is check_service_unit_health with what its helpers would change
// (setup's sync_user_inir_service_from_repo_if_present and
// ensure_user_inir_service_enabled, functions.sh's repair_legacy_niri_shell_startup).
func (c *checker) service(s *step) {
	if !c.systemd() {
		if c.e.OS == "void" {
			if _, code := run(10*time.Second, "nmcli", "-t", "-f", "STATE", "general"); lookPath("nmcli") != "" && code == 0 {
				s.pass("Void NetworkManager provider running")
			} else {
				s.fail("NetworkManager is installed but its Void runit service is not running")
				s.hint("Run: ./setup install and accept the NetworkManager migration prompt")
			}
			return
		}
		s.pass("User service checks skipped (no usable systemd user manager)")
		return
	}

	strategy := c.e.Version().UpdateStrategy()
	userDir := filepath.Join(c.e.ConfigHome, "systemd", "user")
	servicePath := filepath.Join(userDir, "inir.service")
	expected := compositorUnits(c.e.ConfDir, c.e.ConfigHome)
	if c.serviceMasked() {
		s.fail("User inir.service is masked")
		s.hint("Run: inir service install && inir service enable")
		return
	}

	asset := filepath.Join(c.e.RepoRoot, "assets", "systemd", "inir.service")
	written := false // the doctor writes the unit before it reads systemd's view of it
	if strategy == "package-manager" {
		frag := systemdShow("FragmentPath", true)
		if !isFile(frag) {
			s.fail("Packaged inir.service is missing")
			s.hint("Reinstall the iNiR shell package")
			return
		}
		// Home Manager's unit is the package's own, linked from the store
		if frag == servicePath && !nixManaged(servicePath) {
			servicePathAtDiagnosis := servicePath
			packaged := ""
			for _, p := range []string{"/usr/lib/systemd/user/inir.service", "/usr/local/lib/systemd/user/inir.service", "/lib/systemd/user/inir.service"} {
				if isFile(p) {
					packaged = p
					break
				}
			}
			if packaged != "" && isFile(asset) && sameContent(servicePath, asset) && sameContent(packaged, asset) {
				s.mend("A user inir.service duplicates the package's", "Removed redundant user service shadowing the package", func() error { return removePackageShadow(servicePathAtDiagnosis, packaged, asset) })
				frag = packaged
				written = true
			} else {
				s.fail("Local inir.service shadows the package-managed unit")
				s.hint("Review " + servicePath + ", then run: inir service uninstall && inir service enable")
				return
			}
		}
		servicePath = frag
	} else if !isFile(servicePath) {
		if !isFile(asset) {
			s.fail("User inir.service missing")
			s.hint("Run: inir service install")
			return
		}
		c.providerMend(s, "User inir.service missing", "Restored missing user inir.service", "service-sync")
		written = true
	}

	// Restoring the unit also wires it, silently, when there is a niri.service to wire to.
	wiringDone := written && strategy != "package-manager" && len(expected) > 0
	if strategy != "package-manager" {
		if c.legacyNiriStartup() {
			c.providerMend(s, "Niri still starts the shell itself", "Removed legacy Niri shell startup", "legacy-startup")
		}
		if !isFile(asset) {
			s.fail("Could not refresh user inir.service from repo")
			return
		}
		if !written && c.serviceSyncChanges(asset, servicePath) {
			c.providerMend(s, "User inir.service differs from repo", "Refreshed user inir.service from repo", "service-sync")
			written = true
			wiringDone = len(expected) > 0
		}
	}
	if !wiringDone && c.wiringChanges(servicePath, written) {
		c.providerMend(s, "inir.service is not wired to "+strings.Join(expected, " and "), "Repaired inir.service compositor wiring", "service-wiring")
		wiringDone = true
	}

	active := systemdShow("ActiveState", true)
	result := systemdShow("Result", true)
	kill := systemdShow("KillMode", false)
	frag := systemdShow("FragmentPath", false)
	if written {
		// After the doctor writes the unit and reloads, systemd reads the repo's.
		kill = unitKillMode(asset)
		frag = servicePath
	}
	if active == "failed" || result == "start-limit-hit" {
		if result == "" {
			result = "unknown result"
		}
		s.mend("The shell gave up ("+result+")", "Started the shell again", c.startService)
	} else if active == "inactive" && c.compositorUp() && c.shellInstances() == 0 {
		s.mend("The shell is not running", "Started the shell", c.startService)
	}
	if kill != "" && kill != "process" {
		s.fail("inir.service KillMode is '" + kill + "'")
		s.hint("Run: inir service install")
	} else {
		s.pass("User service file present")
	}
	if frag != "" && frag != servicePath {
		s.warn("systemd is loading inir.service from " + frag)
	}

	if !wiringDone {
		var stale, missing []string
		dirs, _ := filepath.Glob(filepath.Join(userDir, "*.wants"))
		for _, d := range dirs {
			if !isDir(d) || !exists(filepath.Join(d, "inir.service")) {
				continue
			}
			if name := strings.TrimSuffix(filepath.Base(d), ".wants"); !slices.Contains(expected, name) {
				stale = append(stale, name)
			}
		}
		for _, unit := range expected {
			if exists(filepath.Join(userDir, unit+".wants", "inir.service")) {
				continue
			}
			if strategy == "package-manager" && wiredBySystem(unit) {
				continue
			}
			missing = append(missing, unit)
		}
		if len(missing) > 0 {
			c.providerMend(s, "inir.service not wired to "+strings.Join(missing, " "), "Enabled inir.service for "+strings.Join(missing, " "), "service-wiring")
		}
		if len(stale) > 0 {
			s.mend("inir.service also starts with "+strings.Join(stale, " "), "The shell starts only with your compositor", func() error {
				for _, unit := range stale {
					if err := os.Remove(filepath.Join(userDir, unit+".wants", "inir.service")); err != nil {
						return err
					}
				}
				return userctl("daemon-reload")
			})
		}
	}
	if session.Compositor(c.e.compositorEnv()) == "jay" {
		if active == "active" {
			s.pass("iNiR user service is active; Jay uses compositor startup wiring")
		}
	} else if len(expected) == 0 {
		s.warn("No supported compositor service detected for enablement wiring")
	}
}

// unitKillMode is the KillMode a unit file sets, systemd's default without one.
func unitKillMode(unit string) string {
	data, err := os.ReadFile(unit)
	if err != nil {
		return ""
	}
	mode := "control-group"
	for _, l := range lines(string(data)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "KillMode="); ok {
			mode = strings.TrimSpace(v)
		}
	}
	return mode
}

// systemdShow reads one property of inir.service. value: `--value`, else the
// text after `=` as `cut -d= -f2` gives it.
func systemdShow(prop string, value bool) string {
	args := []string{"--user", "show", "-p", prop}
	if value {
		args = append(args, "--value")
	}
	out, _ := stdout(5*time.Second, "systemctl", append(args, "inir.service")...)
	out = strings.TrimRight(out, "\n")
	if !value {
		parts := strings.SplitN(out, "=", 3)
		if len(parts) < 2 {
			return ""
		}
		return parts[1]
	}
	return out
}

// serviceMasked is inir_user_service_is_masked.
func (c *checker) serviceMasked() bool {
	unit := filepath.Join(c.e.ConfigHome, "systemd", "user", "inir.service")
	if isSymlink(unit) && readlinkF(unit) == "/dev/null" {
		return true
	}
	if !c.systemd() {
		return false
	}
	state, _ := stdout(5*time.Second, "systemctl", "--user", "is-enabled", "inir.service")
	state = strings.TrimSpace(state)
	return state == "masked" || state == "masked-runtime"
}

var legacyStartup = regexp.MustCompile(`^[[:space:]]*spawn-at-startup[[:space:]]+"([^"]*/)?inir"[[:space:]]+"start"([[:space:]]*//.*)?[[:space:]]*$|^[[:space:]]*spawn-at-startup[[:space:]]+"qs"[[:space:]]+"-c"[[:space:]]+"(ii|inir)"([[:space:]]*//.*)?[[:space:]]*$`)

func (c *checker) legacyNiriStartup() bool {
	for _, f := range []string{filepath.Join(c.e.ConfigHome, "niri", "config.d", "50-startup.kdl"), filepath.Join(c.e.ConfigHome, "niri", "config.kdl")} {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, l := range lines(string(data)) {
			if legacyStartup.MatchString(l) {
				return true
			}
		}
	}
	return false
}

// serviceSyncChanges is whether sync_user_inir_service_from_repo_if_present
// would write the unit or its override.
func (c *checker) serviceSyncChanges(asset, target string) bool {
	launcher := filepath.Join(c.e.BinHome, "inir")
	override := filepath.Join(filepath.Dir(target), "inir.service.d", "override.conf")
	if c.e.installModeForSync() == "repo-link" {
		if !isSymlink(target) || readlinkF(asset) != readlinkF(target) {
			return true
		}
		want := "# Managed locally: iNiR repo-link launcher override\n[Service]\nExecStart=\nExecStart=" + launcher +
			" run --session\nExecStopPost=\nExecStopPost=-" + launcher + " cleanup-orphans\n"
		have, err := os.ReadFile(override)
		return err != nil || string(have) != want
	}
	data, err := os.ReadFile(asset)
	if err != nil {
		return false
	}
	data = regexp.MustCompile(`(?m)^ExecStart=.*$`).ReplaceAllLiteral(data, []byte("ExecStart="+launcher+" run --session"))
	data = regexp.MustCompile(`(?m)^ExecStopPost=-.*$`).ReplaceAllLiteral(data, []byte("ExecStopPost=-"+launcher+" cleanup-orphans"))
	have, err := os.ReadFile(target)
	if isSymlink(target) || err != nil || !bytes.Equal(data, have) {
		return true
	}
	if o, err := os.ReadFile(override); err == nil && regexp.MustCompile(`(?m)^# Managed locally:`).Match(o) {
		return true
	}
	return false
}

// compositorUnits is every compositor iNiR runs on as soon as one is
// installed (setup's ensure_user_inir_service_enabled wires the shell under
// each, so one installed after iNiR starts it too), Umbriel's only when the
// person did not pick Niri alone, Hyprland's only when HyprlandWanted; nil when
// none is. Mirrors compositor_units in scripts/lib/compositor.sh.
func compositorUnits(confDir, configHome string) []string {
	units := []string{"niri.service", "umbriel.service"}
	if choice := CompositorChoice(confDir); choice == "niri" || choice == "jay" || choice == "hyprland" {
		units = units[:1]
	}
	if _, code := run(5*time.Second, "systemctl", "--user", "cat", "rin-session.target"); code == 0 {
		units = append(units, "rin-session.target")
	}
	if HyprlandWanted(confDir, configHome) {
		units = append(units, "hyprland-session.target")
	}
	for _, unit := range []string{"niri.service", "umbriel.service", "rin-session.target", "hyprland-session.target"} {
		if _, code := run(5*time.Second, "systemctl", "--user", "cat", unit); code == 0 {
			return units
		}
	}
	return nil
}

// HyprlandWanted is whether iNiR sets itself up on Hyprland: not turned off
// ("hyprland-off" in iNiR's config dir) and hyprland.lua is iNiR's, the one
// Hyprland generates, or none; a person's own is never taken. Mirrors
// compositor_hyprland_wanted in scripts/lib/compositor.sh.
func HyprlandWanted(confDir, configHome string) bool {
	if _, err := os.Stat(filepath.Join(confDir, "hyprland-off")); err == nil {
		return false
	}
	data, err := os.ReadFile(filepath.Join(configHome, "hypr", "hyprland.lua"))
	if err != nil {
		return os.IsNotExist(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "-- iNiR — Hyprland configuration") {
			return true
		}
	}
	return strings.Contains(string(data), "autogenerated = true")
}

// CompositorChoice is the person's pick in iNiR's config dir, the file
// "compositor" (niri, umbriel, both or jay), "" when nobody asked.
func CompositorChoice(confDir string) string {
	data, err := os.ReadFile(filepath.Join(confDir, "compositor"))
	if err != nil {
		return ""
	}
	switch v := strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0]); v {
	case "niri", "umbriel", "both", "jay", "hyprland":
		return v
	}
	return ""
}

// wiringChanges is whether ensure_user_inir_service_enabled would move or
// make a <compositor>.service.wants link.
func (c *checker) wiringChanges(servicePath string, written bool) bool {
	if !c.systemd() || (!isFile(servicePath) && !written) {
		return false
	}
	units := compositorUnits(c.e.ConfDir, c.e.ConfigHome)
	if len(units) == 0 {
		return false
	}
	userDir := filepath.Join(c.e.ConfigHome, "systemd", "user")
	dirs, _ := filepath.Glob(filepath.Join(userDir, "*.wants"))
	for _, d := range dirs {
		if isDir(d) && exists(filepath.Join(d, "inir.service")) && !slices.Contains(units, strings.TrimSuffix(filepath.Base(d), ".wants")) {
			return true
		}
	}
	packaged := c.e.Version().UpdateStrategy() == "package-manager"
	for _, unit := range units {
		link := filepath.Join(userDir, unit+".wants", "inir.service")
		if isSymlink(link) && readlinkF(link) == readlinkF(servicePath) {
			continue
		}
		if packaged && !isSymlink(link) && wiredBySystem(unit) {
			continue
		}
		return true
	}
	return false
}

// nixManaged is setup's nix_managed: a link into the Nix store (a file Home Manager owns).
func nixManaged(path string) bool {
	return isSymlink(path) && strings.HasPrefix(readlinkF(path), "/nix/store/")
}

// wiredBySystem: systemd's own view of a compositor unit, for a package that wires inir.service for everyone
// (NixOS: /etc/systemd/user/niri.service.wants). It wants inir.service wherever the link lives, or it is not
// installed and starts nothing yet.
func wiredBySystem(unit string) bool {
	out, _ := stdout(5*time.Second, "systemctl", "--user", "show", "-p", "LoadState", "-p", "Wants", unit)
	for _, line := range lines(out) {
		if line == "LoadState=not-found" {
			return true
		}
		if v, ok := strings.CutPrefix(line, "Wants="); ok && slices.Contains(strings.Fields(v), "inir.service") {
			return true
		}
	}
	return false
}

// Move only an exact duplicate out of systemd's search path. Preserve it if
// systemd cannot load the packaged unit; do not restart the user's session.
func removePackageShadow(local, packaged, asset string) error {
	if nixManaged(local) || systemdShow("FragmentPath", true) != local ||
		!sameContent(local, asset) || !sameContent(packaged, asset) {
		return fmt.Errorf("service unit changed meanwhile")
	}
	backup, err := os.MkdirTemp(filepath.Dir(local), ".inir-service-")
	if err != nil {
		return err
	}
	saved := filepath.Join(backup, "inir.service")
	if err := os.Rename(local, saved); err != nil {
		os.Remove(backup)
		return err
	}
	if err := userctl("daemon-reload"); err == nil && systemdShow("FragmentPath", true) == packaged {
		if err := os.Remove(saved); err != nil {
			return err
		}
		return os.Remove(backup)
	}
	if _, err := os.Lstat(local); !os.IsNotExist(err) {
		return fmt.Errorf("service changed during reload; original retained at %s", saved)
	}
	if err := os.Rename(saved, local); err != nil {
		return fmt.Errorf("restore service from %s: %w", saved, err)
	}
	os.Remove(backup)
	_ = userctl("daemon-reload")
	return fmt.Errorf("packaged unit did not load; restored local unit")
}
