package doctor

import (
	"fmt"
	"github.com/snowarch/inir-cli/internal/session"
	"os"
	"path/filepath"
	"regexp"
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
	expected := c.e.compositorUnits(servicePath)
	if c.serviceMasked() {
		s.fail("User inir.service is masked")
		s.hint("Run: inir service install && inir service enable")
		return
	}

	asset := c.e.ServiceUnit().Asset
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
		expected = c.e.compositorUnits(servicePath)
	} else if !isFile(servicePath) {
		if !isFile(asset) {
			s.fail("User inir.service missing")
			s.hint("Run: inir service install")
			return
		}
		s.mend("User inir.service missing", "Restored missing user inir.service", func() error { return c.syncService(true) })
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
		if changed, err := c.e.ServiceUnit().NeedsSync(); !written && err != nil {
			s.fail("Cannot inspect service unit: " + err.Error())
			return
		} else if !written && changed {
			s.mend("User inir.service differs from installed payload", "Refreshed user inir.service from installed payload", func() error { return c.syncService(true) })
			written = true
			wiringDone = len(expected) > 0
		}
	}
	if !wiringDone && c.wiringChanges(servicePath, written) {
		s.mend("inir.service is not wired to "+strings.Join(expected, " and "), "Repaired inir.service compositor wiring", func() error { return c.syncService(true) })
		wiringDone = true
	}

	active := systemdShow("ActiveState", true)
	result := systemdShow("Result", true)
	kill := systemdShow("KillMode", false)
	frag := systemdShow("FragmentPath", false)
	if written {
		// After the doctor writes the unit and reloads, systemd reads the installed payload's.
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

// ServiceUnit is the common installed-unit contract for Doctor and the CLI.
func (e *Env) ServiceUnit() session.ServiceUnit {
	mode := e.installModeForSync()
	if e.Version().UpdateStrategy() == "package-manager" {
		mode = "package-managed"
	}
	launcher := filepath.Join(e.BinHome, "inir")
	if override := e.Getenv("INIR_LAUNCHER_PATH"); override != "" {
		launcher = override
	}
	asset := ""
	if root := e.payloadRoot(); root != "" {
		asset = filepath.Join(root, "assets", "systemd", "inir.service")
	}
	return session.ServiceUnit{Asset: asset,
		UserDir: filepath.Join(e.ConfigHome, "systemd", "user"), Launcher: launcher, Mode: mode}
}

func (e *Env) SyncServiceUnit(sd *session.Systemd) (string, error) {
	u := e.ServiceUnit()
	props := sd.Show("inir.service", "LoadState", "UnitFileState", "NeedDaemonReload")
	if props == nil {
		return "", fmt.Errorf("cannot inspect inir.service")
	}
	if props["LoadState"] == "masked" || strings.HasPrefix(props["UnitFileState"], "masked") {
		return "", fmt.Errorf("inir.service is masked")
	}
	if u.Mode != "package-managed" && (!isFile(u.Launcher) || !isExec(u.Launcher)) {
		return "", fmt.Errorf("service launcher is missing or not executable: %s", u.Launcher)
	}
	changed, err := u.Sync()
	if err != nil {
		return "", err
	}
	if changed || props["NeedDaemonReload"] == "yes" || u.Mode == "repo-link" || u.Mode == "package-managed" {
		if err := sd.Reload(); err != nil {
			return "", err
		}
	}
	props = sd.Show("inir.service", "LoadState", "FragmentPath")
	fragment := props["FragmentPath"]
	if props["LoadState"] != "loaded" || !isFile(fragment) {
		return "", fmt.Errorf("inir.service did not load; run inir service status")
	}
	if u.Mode != "package-managed" && readlinkF(fragment) != readlinkF(u.Path()) {
		return "", fmt.Errorf("systemd loaded an unexpected service unit: %s", fragment)
	}
	if u.Mode == "package-managed" && fragment == u.Path() && !nixManaged(fragment) {
		return "", fmt.Errorf("local unit shadows the package: %s; run inir doctor service", fragment)
	}
	if u.Mode != "package-managed" {
		if err := sd.PruneWants(u.UserDir, fragment, e.compositorUnits(fragment)); err != nil {
			return "", err
		}
	}
	return fragment, nil
}

func (e *Env) WireService(sd *session.Systemd, servicePath string) error {
	units := e.compositorUnits(servicePath)
	if len(units) == 0 {
		return nil
	}
	return sd.SyncWants(e.ServiceUnit().UserDir, servicePath, units, e.ServiceUnit().Mode == "package-managed")
}

func (e *Env) EnableService(sd *session.Systemd, servicePath string) error {
	units := e.compositorUnits(servicePath)
	if len(units) == 0 {
		return fmt.Errorf("no supported compositor service installed")
	}
	return sd.SyncWants(e.ServiceUnit().UserDir, servicePath, units, e.ServiceUnit().Mode == "package-managed")
}

func (c *checker) syncService(wire bool) error {
	sd := session.NewSystemd(c.e.RuntimeHome)
	path, err := c.e.SyncServiceUnit(sd)
	if err != nil {
		return err
	}
	if wire {
		return c.e.WireService(sd, path)
	}
	return nil
}

// compositorUnits is every compositor iNiR runs on as soon as one is
// installed (setup's ensure_user_inir_service_enabled wires the shell under
// each, so one installed after iNiR starts it too), Umbriel's only when the
// person did not pick Niri alone, Hyprland's only when HyprlandWanted; nil when
// none is. Mirrors compositor_units in scripts/lib/compositor.sh.
func (e *Env) compositorUnits(servicePath string) []string {
	asset := e.ServiceUnit().Asset
	if e.ServiceUnit().Mode == "package-managed" {
		asset = servicePath
	}
	data, err := os.ReadFile(asset)
	if err != nil {
		return nil
	}
	return compositorUnits(e.ConfDir, e.ConfigHome, string(data))
}

// Only wire compositors advertised by the installed unit, not by this CLI's
// generation. In particular, a restored older service cannot start Hyprland.
func compositorUnits(confDir, configHome, unitContent string) []string {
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
	units = supportedCompositorUnits(units, unitContent)
	for _, unit := range units {
		if _, code := run(5*time.Second, "systemctl", "--user", "cat", unit); code == 0 {
			return units
		}
	}
	return nil
}

// The managed service declares its compositor lifecycle through PartOf and
// After in [Unit]. Both are required to avoid wiring an unrelated target.
func supportedCompositorUnits(candidates []string, content string) []string {
	partOf, after := map[string]bool{}, map[string]bool{}
	section := ""
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			section = line
		}
		if section != "[Unit]" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		var set map[string]bool
		switch strings.TrimSpace(key) {
		case "PartOf":
			set = partOf
		case "After":
			set = after
		default:
			continue
		}
		for _, unit := range strings.Fields(value) {
			set[unit] = true
		}
	}
	var result []string
	for _, unit := range candidates {
		if partOf[unit] && after[unit] {
			result = append(result, unit)
		}
	}
	return result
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
	sd := session.NewSystemd(c.e.RuntimeHome)
	changed, err := sd.WantsChanges(c.e.ServiceUnit().UserDir, servicePath, c.e.compositorUnits(servicePath), c.e.ServiceUnit().Mode == "package-managed")
	return err != nil || changed
}

// nixManaged is setup's nix_managed: a link into the Nix store (a file Home Manager owns).
func nixManaged(path string) bool {
	return isSymlink(path) && strings.HasPrefix(readlinkF(path), "/nix/store/")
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
