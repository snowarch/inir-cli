package doctor

import (
	"fmt"
	"github.com/BurntSushi/toml"
	"github.com/snowarch/inir-cli/internal/session"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/snowarch/inir-cli/internal/shell"
)

// --- 8 ------------------------------------------------------------------------

func (c *checker) stateDirectories(s *step) {
	var missing []string
	for _, d := range []string{filepath.Join(c.e.StateHome, "quickshell", "user"), filepath.Join(c.e.CacheHome, "quickshell"), c.e.ConfDir} {
		if !isDir(d) {
			missing = append(missing, d)
		}
	}
	if len(missing) > 0 {
		s.mend(fmt.Sprintf("%d state directory(ies) missing", len(missing)), fmt.Sprintf("Created %d directory(ies)", len(missing)), func() error {
			for _, dir := range missing {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return err
				}
			}
			return nil
		})
	} else {
		s.pass("State directories exist")
	}
	c.foreignFiles(s)
	c.freeSpace(s)
}

// foreignFiles are another user's files where the shell writes, usually root's after a `sudo inir`: settings, colours
// and caches then fail to save.
func (c *checker) foreignFiles(s *step) {
	var roots []string
	count := 0
	for _, root := range []string{c.e.ConfDir, filepath.Join(c.e.StateHome, "quickshell"), filepath.Join(c.e.CacheHome, "quickshell"),
		filepath.Join(c.e.StateHome, "inir"), filepath.Join(c.e.DataHome, "inir"), filepath.Join(c.e.ConfigHome, "niri"), filepath.Join(c.e.ConfigHome, "umbriel")} {
		before, seen := count, 0
		filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if seen++; seen > 50000 {
				return fs.SkipAll
			}
			if err != nil {
				return nil
			}
			var st syscall.Stat_t
			if syscall.Lstat(path, &st) == nil && int(st.Uid) != os.Getuid() && !c.ownedElsewhere(path, st.Uid) {
				count++
			}
			return nil
		})
		if count > before {
			roots = append(roots, root)
		}
	}
	if count == 0 {
		return
	}
	s.mend(fmt.Sprintf("%d of the shell's files belong to another user: nothing saves there", count),
		"Gave the shell's files back to you", func() error {
			return c.sudo(append([]string{"chown", "-hR", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())}, roots...)...)
		})
}

// ownedElsewhere is a link into a package's store, which is root's on purpose.
func (c *checker) ownedElsewhere(path string, uid uint32) bool {
	return nixManaged(path) || (uid == 65534 && os.Getuid() != 0 && isSymlink(path))
}

func (c *checker) freeSpace(s *step) {
	for _, d := range []string{c.e.ConfigHome, c.e.StateHome} {
		var fs syscall.Statfs_t
		if syscall.Statfs(d, &fs) != nil {
			continue
		}
		if free := fs.Bavail * uint64(fs.Bsize) >> 20; free < 200 {
			s.fail(fmt.Sprintf("The disk of %s has %d MB left: settings, colours and pictures cannot be saved", d, free))
			s.hint("Free some space; ~/.cache can always go: du -sh ~/.cache/* | sort -h")
			return
		}
	}
}

// --- 11 -----------------------------------------------------------------------

// startService brings back a shell that gave up, and says what it printed when it gives up again.
func (c *checker) startService() error {
	sd := session.NewSystemd(c.e.RuntimeHome)
	if err := session.MatchManagerSession(c.e.compositorEnv(), sd); err != nil {
		return err
	}
	_ = sd.Control(10*time.Second, "reset-failed", "inir.service")
	since := time.Now().Format("2006-01-02 15:04:05")
	if err := sd.StartService("restart"); err != nil {
		return fmt.Errorf("%w%s", err, c.lastWords(since))
	}
	time.Sleep(4 * time.Second)
	if state := systemdShow("ActiveState", true); state != "active" {
		return fmt.Errorf("it stopped again%s", c.lastWords(since))
	}
	return nil
}

var badLine = regexp.MustCompile(`(?i)\b(error|fatal|failed|cannot|could not|not found|no such|segfault|core dumped)\b`)

// lastWords is the last line of the shell's log that names a problem.
func (c *checker) lastWords(since string) string {
	out, _ := stdout(10*time.Second, "journalctl", "--user", "-u", "inir.service", "--since", since, "-n", "200", "-o", "cat", "--no-pager")
	said := ""
	for _, l := range lines(out) {
		if l = strings.TrimSpace(ansi.ReplaceAllString(l, "")); badLine.MatchString(l) {
			said = l
		}
	}
	if said == "" {
		return " (inir logs)"
	}
	if len(said) > 220 {
		said = said[:220] + "…"
	}
	return ": " + said
}

var ansi = regexp.MustCompile("\x1b\\[[0-9;]*m")

// --- 20 -----------------------------------------------------------------------

var notifiers = []string{"dunst", "mako", "swaync", "fnott", "xfce4-notifyd", "notify-osd", "deadd-notification-center", "wired"}

func (c *checker) conflictingServices(s *step) {
	others := c.running(notifiers...)
	if owner := c.notificationOwner(); owner != nil && !containsProcess(others, owner.pid) && !isShellProcess(*owner) {
		others = append(others, *owner)
	}
	if len(others) == 0 {
		s.pass("No conflicting notification daemons")
		return
	}
	names := strings.Join(namesOf(others), " ")
	s.mend("Another program takes the notifications: "+names,
		"Stopped "+names+" and its start at login (iNiR has built-in notifications)", func() error { return c.retire(others) })
}

func containsProcess(ps []process, pid int) bool {
	for _, p := range ps {
		if p.pid == pid {
			return true
		}
	}
	return false
}

func isShellProcess(p process) bool {
	return p.name == "qs" || p.name == "quickshell" || p.name == "inir"
}

// notificationOwner is who answers for notifications on the session bus.
func (c *checker) notificationOwner() *process {
	if lookPath("busctl") == "" || !c.systemd() {
		return nil
	}
	out, code := stdout(5*time.Second, "busctl", "--user", "call", "org.freedesktop.DBus", "/org/freedesktop/DBus",
		"org.freedesktop.DBus", "GetConnectionUnixProcessID", "s", "org.freedesktop.Notifications")
	if code != 0 {
		return nil
	}
	pid, _ := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(out), "u "))
	for _, p := range c.processes() {
		if p.pid == pid {
			return &p
		}
	}
	return nil
}

// --- 21 -----------------------------------------------------------------------

// otherShells are whole shells and bars, by the name they run under or the Quickshell config they run.
var (
	otherShells      = []string{"dms", "waybar", "ironbar", "hyprpanel", "nwg-panel", "sfwbar", "yambar", "ags"}
	otherShellConfig = regexp.MustCompile(`(?i)(noctalia|caelestia|dankmaterialshell|(^|/)dms(/|$)|^bms$|(^|/)bms(/|$)|end-4)`)
)

// runningShells are the ones drawing beside iNiR now.
func (c *checker) runningShells(cfg map[string]any) []process {
	out := c.running(otherShells...)
	if barOff(cfg) {
		out = c.running("dms", "hyprpanel", "ags")
	}
	for _, p := range c.processes() {
		if p.name != "qs" && p.name != "quickshell" {
			continue
		}
		for i, a := range p.args {
			if (a == "-c" || a == "--config" || a == "-p" || a == "--path") && i+1 < len(p.args) && otherShellConfig.MatchString(p.args[i+1]) {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

// barOff is a person who turned the shell's bar off, whose own bar then stays.
func barOff(cfg map[string]any) bool {
	panels, ok := dig(cfg, "enabledPanels").([]any)
	if !ok {
		return false
	}
	for _, p := range panels {
		if name, _ := p.(string); strings.HasSuffix(name, "Bar") {
			return false
		}
	}
	return true
}

func (c *checker) conflictingShells(s *step) {
	if now := c.runningShells(c.config()); len(now) > 0 {
		names := strings.Join(describe(now), ", ")
		s.mend("Another shell runs beside iNiR and takes its bar, notifications or keys: "+names,
			"Stopped "+names+" and its start at login", func() error { return c.retire(now) })
		return
	}
	var found []string
	for _, p := range conflictingShellPackages {
		code := 1
		switch {
		case lookPath("pacman") != "":
			_, code = run(10*time.Second, "pacman", "-Qi", p)
		case lookPath("xbps-query") != "":
			_, code = run(10*time.Second, "xbps-query", "-p", "pkgver", p)
		}
		if code == 0 {
			found = append(found, p)
		}
	}
	// They can stay: iNiR runs on its own runtime and config; only two shells in one session clash.
	if len(found) > 0 {
		s.pass("Other shells installed: " + strings.Join(found, " ") + " (fine; don't start them in iNiR's session)")
		return
	}
	s.pass("No other shells running")
}

func describe(ps []process) []string {
	var out []string
	for _, p := range ps {
		name := p.name
		for i, a := range p.args {
			if (a == "-c" || a == "--config" || a == "-p" || a == "--path") && i+1 < len(p.args) && isShellProcess(p) {
				name += " " + p.args[i+1]
			}
		}
		if !contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// --- 24 -----------------------------------------------------------------------

var niriInclude = regexp.MustCompile(`(?m)^\s*include\s+(?:optional=\S+\s+)?"([^"]+)"`)

func (c *checker) niriConfig(s *step) {
	e := c.e.compositorEnv()
	switch session.Compositor(e) {
	case "jay":
		path, code := runEnv(5*time.Second, e.List(), "jay", "config", "path")
		if code != 0 {
			s.fail("Could not locate Jay config")
			return
		}
		path = strings.TrimSpace(path)
		if !isFile(path) {
			s.warn("Jay is using its built-in configuration")
			return
		}
		var cfg map[string]any
		if _, err := toml.DecodeFile(path, &cfg); err != nil {
			s.fail("Jay config TOML is invalid")
			s.hint(err.Error())
			return
		}
		s.pass("Jay config TOML syntax valid")
		s.hint("Jay has no standalone schema validator; use its native log for config diagnostics")
		return
	case "umbriel":
		path := filepath.Join(c.e.ConfigHome, "umbriel", "config.toml")
		if !isFile(path) {
			s.warn("Umbriel config not installed; using compositor defaults")
			return
		}
		if out, code := runEnv(10*time.Second, e.List(), "umbriel", "config", "validate", "-c", path); code != 0 {
			s.fail("Umbriel config has errors")
			s.hint(strings.TrimSpace(out))
		} else {
			s.pass("Umbriel config valid")
		}
		return
	case "hyprland":
		out, code := runEnv(5*time.Second, e.List(), "hyprctl", "configerrors")
		if code != 0 {
			s.fail("Could not query Hyprland config errors")
			return
		}
		if strings.TrimSpace(out) != "" {
			s.fail("Hyprland config has errors")
			s.hint(strings.TrimSpace(out))
		} else {
			s.pass("Hyprland reports no config errors")
		}
		return
	}
	root := filepath.Join(c.e.ConfigHome, "niri")
	main := filepath.Join(root, "config.kdl")
	if !isFile(main) {
		s.pass("Niri config (not installed)")
		return
	}
	c.missingIncludes(s, root, main)
	if lookPath("niri") == "" {
		s.pass("Niri config (niri not installed, skipping validation)")
		return
	}
	out, code := run(30*time.Second, "niri", "validate", "-c", main)
	if code == 0 {
		s.pass("Niri config valid")
	} else if s.status() == StatusPass {
		s.fail("Niri config has errors: Niri keeps the last one that worked, and none at the next login")
		for _, l := range niriErrors(out) {
			s.hint(l)
		}
	}
	if !c.niriKeys(root) {
		s.warn("Niri has none of the shell's keys")
		s.hint("Add them with: inir bind")
	}
}

// missingIncludes are the files config.kdl reads that are gone; the ones iNiR ships come back.
func (c *checker) missingIncludes(s *step, root, main string) {
	data, err := os.ReadFile(main)
	if err != nil {
		return
	}
	for _, m := range niriInclude.FindAllStringSubmatch(string(data), -1) {
		path := m[1]
		if !filepath.IsAbs(path) {
			path = filepath.Join(root, path)
		}
		if strings.HasPrefix(m[1], "~") || exists(path) || strings.Contains(m[0], "optional=") {
			continue
		}
		for _, from := range []string{c.repoRoot(), c.e.RuntimeDir} {
			shipped := filepath.Join(from, "defaults", "niri", m[1])
			if from == "" || !isFile(shipped) {
				continue
			}
			s.mend("Niri reads a file that is gone: "+path, "Restored "+path, func() error {
				body, err := os.ReadFile(shipped)
				if err != nil {
					return err
				}
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					return err
				}
				return os.WriteFile(path, body, 0o644)
			})
			break
		}
	}
}

// niriErrors are the lines of `niri validate` that say what and where.
func niriErrors(out string) []string {
	var found []string
	for _, l := range lines(ansi.ReplaceAllString(out, "")) {
		l = strings.TrimSpace(l)
		if (strings.Contains(strings.ToLower(l), "error") || strings.Contains(l, ".kdl:")) && len(found) < 4 {
			found = append(found, l)
		}
	}
	return found
}

func (c *checker) niriKeys(root string) bool {
	files, _ := filepath.Glob(filepath.Join(root, "config.d", "*.kdl"))
	for _, f := range append([]string{filepath.Join(root, "config.kdl")}, files...) {
		if data, err := os.ReadFile(f); err == nil && shellKey.Match(data) {
			return true
		}
	}
	return false
}

var shellKey = regexp.MustCompile(`(?m)^[^/\n]*\{[^}\n]*spawn(-sh)?\s+"([^"]*/)?inir[" ]`)

// --- 26 -----------------------------------------------------------------------

// sessionUnits answer for sound, file pickers and screen sharing, files and secrets.
var sessionUnits = map[string]string{
	"pipewire.service": "sound", "pipewire-pulse.service": "sound", "wireplumber.service": "sound",
	"xdg-desktop-portal.service": "file pickers and screen sharing", "xdg-desktop-portal-gtk.service": "file pickers",
	"xdg-desktop-portal-gnome.service": "screen sharing", "xdg-desktop-portal-umbriel.service": "screen sharing",
	"xdg-document-portal.service": "file pickers", "gnome-keyring-daemon.service": "saved passwords",
	"gvfs-daemon.service": "the trash and network folders",
}

func (c *checker) session(s *step) {
	if !c.systemd() {
		s.pass("Session services (no systemd user manager)")
		return
	}
	found := len(s.lines)
	out, code := stdout(5*time.Second, "systemctl", "--user", "list-units", "--failed", "--plain", "--no-legend", "--no-pager")
	if code != 0 {
		s.fail(fmt.Sprintf("Cannot inspect failed session services (systemctl exit %d)", code))
		return
	}
	for _, l := range lines(out) {
		unit := strings.Fields(l + " ")
		if len(unit) == 0 {
			continue
		}
		what, ok := sessionUnits[unit[0]]
		if !ok {
			continue
		}
		name := unit[0]
		detail, status := stdout(5*time.Second, "systemctl", "--user", "show", "-p", "Result,ExecMainStatus", name)
		reason := ""
		if status == 0 && envValue(detail, "Result") != "" {
			reason = fmt.Sprintf("; %s, exit %s", envValue(detail, "Result"), envValue(detail, "ExecMainStatus"))
		}
		s.mend(fmt.Sprintf("%s failed (%s%s)", name, what, reason), "Started "+name+" again", func() error { return restartUnit(name) })
	}
	c.soundServer(s)
	c.sessionEnvironment(s)
	c.bluetooth(s)
	if len(s.lines) == found {
		s.pass("Session services running")
	}
}

func restartUnit(name string) error {
	if err := userctl("reset-failed", name); err != nil {
		return err
	}
	if err := userctl("restart", name); err != nil {
		return err
	}
	time.Sleep(time.Second)
	if _, code := run(5*time.Second, "systemctl", "--user", "is-active", "--quiet", name); code != 0 {
		return fmt.Errorf("it stopped again (journalctl --user -u %s)", name)
	}
	return nil
}

// soundServer is PipeWire installed and nobody starting it.
func (c *checker) soundServer(s *step) {
	var off []string
	for _, u := range []string{"pipewire.socket", "pipewire-pulse.socket", "wireplumber.service"} {
		state, code := stdout(5*time.Second, "systemctl", "--user", "show", "-p", "LoadState,ActiveState", u)
		if code != 0 {
			s.fail("Cannot inspect sound service " + u)
			return
		}
		if envValue(state, "LoadState") == "loaded" && envValue(state, "ActiveState") == "inactive" {
			off = append(off, u)
		}
	}
	if len(off) == 0 || len(c.running("pipewire")) > 0 && len(c.running("wireplumber", "pipewire-media-session")) > 0 {
		return
	}
	s.mend("Sound is not running: "+strings.Join(off, ", "), "Started sound, now and at login", func() error {
		if err := userctl(append([]string{"enable", "--now"}, off...)...); err != nil {
			return err
		}
		for _, unit := range off {
			if _, code := run(5*time.Second, "systemctl", "--user", "is-active", "--quiet", unit); code != 0 {
				return fmt.Errorf("%s did not become active", unit)
			}
		}
		return nil
	})
}

// sessionEnvironment is what services started by systemd need to find this session; without it file pickers and
// screen sharing wait for a timeout.
func (c *checker) sessionEnvironment(s *step) {
	if c.e.Getenv("WAYLAND_DISPLAY") == "" {
		return
	}
	env, code := stdout(5*time.Second, "systemctl", "--user", "show-environment")
	if code != 0 {
		s.fail("Cannot inspect the session environment published to services")
		return
	}
	if display := envValue(env, "WAYLAND_DISPLAY"); display != "" && display != c.e.Getenv("WAYLAND_DISPLAY") {
		// A nested compositor is not permission to replace the login session.
		s.warn("Services belong to a different Wayland display; preserving their session environment")
		return
	}
	var lost []string
	wanted := map[string]string{}
	for _, k := range []string{"WAYLAND_DISPLAY", "XDG_CURRENT_DESKTOP"} {
		if c.e.Getenv(k) != "" && envValue(env, k) != c.e.Getenv(k) {
			lost = append(lost, k)
			wanted[k] = c.e.Getenv(k)
		}
	}
	if len(lost) == 0 {
		return
	}
	s.mend("Services do not know this session ("+strings.Join(lost, ", ")+"): file pickers and screen sharing hang",
		"Told the services about this session", func() error {
			now, code := stdout(5*time.Second, "systemctl", "--user", "show-environment")
			if code != 0 {
				return fmt.Errorf("cannot recheck the session environment")
			}
			for _, key := range []string{"WAYLAND_DISPLAY", "XDG_CURRENT_DESKTOP"} {
				if envValue(now, key) != envValue(env, key) {
					return fmt.Errorf("session environment changed after diagnosis; run doctor again")
				}
			}
			var values []string
			for _, key := range lost {
				values = append(values, key+"="+wanted[key])
			}
			if err := userctl(append([]string{"set-environment"}, values...)...); err != nil {
				return err
			}
			if lookPath("dbus-update-activation-environment") != "" {
				if out, code := run(5*time.Second, "dbus-update-activation-environment", append([]string{"--systemd"}, values...)...); code != 0 {
					return fmt.Errorf("D-Bus environment update failed (%d): %s", code, strings.TrimSpace(out))
				}
			}
			now, code = stdout(5*time.Second, "systemctl", "--user", "show-environment")
			for _, key := range lost {
				if code != 0 || envValue(now, key) != wanted[key] {
					return fmt.Errorf("services did not retain %s", key)
				}
			}
			if _, code := run(5*time.Second, "systemctl", "--user", "is-active", "--quiet", "xdg-desktop-portal.service"); code == 0 {
				return restartUnit("xdg-desktop-portal.service")
			}
			return nil
		})
}

func (c *checker) bluetooth(s *step) {
	if adapters, _ := filepath.Glob("/sys/class/bluetooth/hci*"); len(adapters) == 0 {
		return
	}
	state, _ := stdout(5*time.Second, "systemctl", "show", "-p", "LoadState,ActiveState", "--value", "bluetooth.service")
	if f := strings.Fields(state); len(f) == 2 && f[0] == "loaded" && f[1] != "active" {
		s.mend("Bluetooth is installed and not running", "Started Bluetooth, now and at boot", func() error {
			if err := c.sudo("systemctl", "enable", "--now", "bluetooth.service"); err != nil {
				return err
			}
			if _, code := run(5*time.Second, "systemctl", "is-active", "--quiet", "bluetooth.service"); code != 0 {
				return fmt.Errorf("Bluetooth did not become active")
			}
			return nil
		})
	}
}

// compositorUp is a session the shell could run in.
func (c *checker) compositorUp() bool {
	e := c.e.compositorEnv()
	return session.Probe(e) == nil && (session.Compositor(e) != "jay" || session.JayDisplay(e) != "")
}

// shellInstances counts the shells running from the installed folder.
func (c *checker) shellInstances() int {
	real, ok := shell.Installed(c.e.RuntimeDir)
	if !ok {
		return 0
	}
	return len(shell.Instances(filepath.Join(real, "shell.qml")))
}
