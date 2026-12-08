package doctor

import (
	"bytes"
	"fmt"
	"github.com/snowarch/inir-cli/internal/session"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/snowarch/inir-cli/internal/buildinfo"
	"github.com/snowarch/inir-cli/internal/shell"
)

// Step is one numbered check. Fixer marks the steps whose bash function repairs what it finds; what a check can repair
// itself it adds with step.mend.
type Step struct {
	N     int
	ID    string
	Title string
	Fixer bool
	check func(*checker, *step)
}

// Steps are run_doctor_with_fixes' 25 steps, in its order and with its titles, and the ones only this doctor has.
var Steps = []Step{
	{1, "dependencies", "Checking dependencies", true, (*checker).dependencies},
	{2, "fonts", "Checking fonts", true, (*checker).fonts},
	{3, "repo", "Checking repo checkout", false, (*checker).repo},
	{4, "critical-files", "Checking critical files", false, (*checker).criticalFiles},
	{5, "script-permissions", "Checking script permissions", false, (*checker).scriptPermissions},
	{6, "launcher", "Checking launcher", true, (*checker).launcher},
	{7, "user-config", "Checking user config", false, (*checker).userConfig},
	{8, "state-directories", "Checking state directories", false, (*checker).stateDirectories},
	{9, "version-tracking", "Checking version tracking", false, (*checker).versionTracking},
	{10, "manifest", "Checking file manifest", false, (*checker).manifest},
	{11, "service", "Checking user service", true, (*checker).service},
	{12, "niri", "Checking the compositor", false, (*checker).niriRunning},
	{13, "helpers", "Checking helpers", true, (*checker).helpers},
	{14, "stale-quickshell", "Checking stale local quickshell", false, (*checker).staleQuickshell},
	{15, "qt-abi", "Checking Quickshell/Qt ABI", true, (*checker).qtABI},
	{16, "polkit", "Checking password prompts", false, (*checker).polkit},
	{17, "quickshell", "Checking Quickshell", false, (*checker).quickshellLoads},
	{18, "theme-colors", "Checking theme colors", false, (*checker).themeColors},
	{19, "qt-theming", "Checking Qt theming", false, (*checker).qtTheming},
	{20, "conflicting-services", "Checking conflicting services", false, (*checker).conflictingServices},
	{21, "conflicting-shells", "Checking other shells", false, (*checker).conflictingShells},
	{22, "wallpapers", "Checking wallpapers", false, (*checker).wallpapers},
	{23, "environment", "Checking environment variables", false, (*checker).environment},
	{24, "niri-config", "Checking compositor config", false, (*checker).niriConfig},
	{25, "graphics", "Checking graphics renderer", false, (*checker).graphics},
	{26, "session", "Checking session services", false, (*checker).session},
}

type checker struct {
	e                 *Env
	offline           bool
	runtimeReported   bool
	jq                bool
	usableUserSystemd *bool
	asks              bool      // someone is at the terminal to answer
	out               io.Writer // where a repair that asks shows itself
	procs             func() []process
	repairProviders   *bool
}

func (c *checker) systemd() bool {
	if c.usableUserSystemd == nil {
		v := c.e.usableSystemdUserManager()
		c.usableUserSystemd = &v
	}
	return *c.usableUserSystemd
}

// runtimeOr is doctor_runtime_dir_or_fail: the missing payload fails once.
func (c *checker) runtimeOr(s *step, name string) (string, bool) {
	if c.e.RuntimeDir != "" {
		return c.e.RuntimeDir, true
	}
	if !c.runtimeReported {
		s.fail("Runtime payload missing (run ./setup install)")
		c.runtimeReported = true
	}
	if name != "" {
		s.info(name + " skipped (runtime payload missing)")
	}
	return "", false
}

// repoRoot is doctor_repo_root.
func (c *checker) repoRoot() string {
	if isFile(filepath.Join(c.e.RepoRoot, "shell.qml")) {
		return c.e.RepoRoot
	}
	return ""
}

// --- 1 ------------------------------------------------------------------------

type dep struct{ cmd, name string }

// powerProfilesWanted is power_profiles_wanted (sdata/lib/package-installers.sh): no daemon on the system bus
// and nothing else managing power, whose tools conflict with it.
func powerProfilesWanted() bool {
	for _, m := range []string{"tuned-adm", "tlp", "auto-cpufreq", "system76-power"} {
		if lookPath(m) != "" {
			return false
		}
	}
	return !powerProfilesOnBus()
}

// powerProfilesOnBus is power_profiles_on_bus: the name Quickshell asks for is owned or startable.
func powerProfilesOnBus() bool {
	if lookPath("gdbus") == "" {
		return lookPath("powerprofilesctl") != ""
	}
	for _, m := range []string{"ListNames", "ListActivatableNames"} {
		out, _ := stdout(5*time.Second, "gdbus", "call", "--system", "--dest", "org.freedesktop.DBus",
			"--object-path", "/org/freedesktop/DBus", "--method", "org.freedesktop.DBus."+m)
		if strings.Contains(out, "'org.freedesktop.UPower.PowerProfiles'") {
			return true
		}
	}
	return false
}

// Dependencies is check_dependencies' command list, in its order.
var Dependencies = []dep{
	{"qs", "Quickshell"}, {"niri", "Niri"}, {"nmcli", "NetworkManager"}, {"wpctl", "WirePlumber"},
	{"pw-dump", "PipeWire tools"},
	{"jq", "jq"}, {"file", "file"}, {"rsync", "rsync"}, {"curl", "curl"}, {"unzip", "unzip"}, {"git", "git"}, {"python3", "python3"},
	{"fish", "fish"}, {"magick", "ImageMagick"}, {"grim", "grim"}, {"cliphist", "cliphist"},
	{"wl-copy", "wl-clipboard"}, {"wl-paste", "wl-clipboard"}, {"awww", "awww"}, {"awww-daemon", "awww"},
	{"hyprpicker", "hyprpicker"}, {"playerctl", "playerctl"}, {"notify-send", "libnotify"},
	{"flock", "util-linux"}, {"wlsunset", "wlsunset"}, {"easyeffects", "EasyEffects"},
	{"cava", "cava"}, {"qalc", "qalculate"}, {"yt-dlp", "yt-dlp"}, {"socat", "socat"},
	{"brightnessctl", "brightnessctl"}, {"slurp", "slurp"}, {"wf-recorder", "wf-recorder"},
	{"ffmpeg", "ffmpeg"}, {"swappy", "swappy"}, {"tesseract", "tesseract"},
	{"blueman-manager", "Blueman"}, {"gowall", "gowall"}, {"kwriteconfig6", "KConfig"},
	{"ddcutil", "ddcutil"}, {"missioncenter", "mission-center"},
	{"nm-connection-editor", "nm-connection-editor"}, {"xdg-settings", "xdg-utils"}, {"mpv", "mpv"},
	{"swaylock", "swaylock"}, {"swayidle", "swayidle"}, {"songrec", "SongRec"},
	{"trans", "translate-shell"},
}

var ocrModels = []struct{ lang, id, name string }{
	{"eng", "ocr-eng", "OCR English data"},
	{"spa", "ocr-spa", "OCR Spanish data"},
	{"rus", "ocr-rus", "OCR Russian data"},
	{"jpn", "ocr-jpn", "OCR Japanese data"},
	{"jpn_vert", "ocr-jpn-vert", "OCR Japanese vertical data"},
	{"chi_sim", "ocr-chi-sim", "OCR Simplified Chinese data"},
	{"chi_sim_vert", "ocr-chi-sim-vert", "OCR Simplified Chinese vertical data"},
	{"chi_tra", "ocr-chi-tra", "OCR Traditional Chinese data"},
	{"chi_tra_vert", "ocr-chi-tra-vert", "OCR Traditional Chinese vertical data"},
}

func (c *checker) dependencies(s *step) {
	cmds := append([]dep{}, Dependencies...)
	switch c.e.OS {
	case "arch":
		cmds = append(cmds, dep{"checkupdates", "pacman-contrib"})
	case "void":
		cmds = append(cmds, dep{"ydotool", "ydotool"}, dep{"secret-tool", "libsecret"},
			dep{"gnome-keyring-daemon", "gnome-keyring"}, dep{"powerprofilesctl", "power-profiles-daemon"})
	}
	// the login starts the shell through niri-session and niri.service; Void starts niri itself
	if c.e.OS != "void" {
		cmds = append(cmds, dep{"niri-session", "Niri session"})
	}
	var names, ids []string
	missing := func(name, id string) { names = append(names, name); ids = append(ids, id) }
	for _, d := range cmds {
		// the shell's runtime is qs-rs as setup installs it, or Quickshell
		if d.cmd == "qs" && c.shellQs() != "" {
			continue
		}
		if lookPath(d.cmd) == "" {
			missing(d.name, d.cmd)
		}
	}
	// the profile buttons' daemon where nothing manages power yet; Void lists it above
	switch c.e.OS {
	case "arch", "fedora", "debian", "ubuntu", "aerynos":
		if powerProfilesWanted() {
			missing("power-profiles-daemon", "power-profiles")
		}
	}
	// AerynOS: what setup built into the home links against a /usr that moss replaces whole; a library that moved
	// leaves the command there but unable to start, so it is missing too
	if c.e.OS == "aerynos" {
		for _, cmd := range []string{"hyprpicker", "swappy", "songrec", "blueman-manager"} {
			if path := lookPath(cmd); strings.HasPrefix(path, c.e.Home+"/") && !homeBuildRuns(path) {
				missing(cmd+" (rebuild)", cmd)
			}
		}
	}
	// Umbriel where setup built it (its record exists): again once iNiR pins newer commits, or when it or its portal
	// stopped starting
	if c.e.OS == "aerynos" || c.e.OS == "void" {
		if built, err := os.ReadFile(filepath.Join(c.e.DataHome, "inir", "providers", "umbriel")); err == nil && CompositorChoice(c.e.ConfDir) != "niri" {
			pin := umbrielPin(c.e.RepoRoot)
			if (pin != "" && strings.TrimSpace(string(built)) != pin) || !homeBuildRuns("/usr/local/bin/umbriel") ||
				!homeBuildRuns("/usr/local/libexec/xdg-desktop-portal-umbriel") {
				missing("umbriel (rebuild)", "umbriel")
			}
		}
	}
	if c.e.OS == "void" {
		webengine, layershell := false, false
		for _, root := range []string{"/usr/lib/qt6/qml", "/usr/lib64/qt6/qml", "/usr/local/lib/qt6/qml", "/usr/local/lib64/qt6/qml"} {
			webengine = webengine || isFile(filepath.Join(root, "QtWebEngine", "qmldir"))
			layershell = layershell || isFile(filepath.Join(root, "org", "kde", "layershell", "qmldir"))
		}
		if !webengine {
			missing("Qt WebEngine QML", "qt-webengine")
		}
		if !layershell {
			missing("LayerShellQt QML", "layer-shell-qt")
		}
		kcm := false
		for _, root := range append([]string{qtPluginDir("qtpaths6")}, "/usr/lib64/qt6/plugins", "/usr/lib/qt6/plugins", "/usr/lib/x86_64-linux-gnu/qt6/plugins") {
			if root != "" && isFile(filepath.Join(root, "org.kde.kdecoration3.kcm", "kcm_darklydecoration.so")) {
				kcm = true
				break
			}
		}
		if !kcm {
			missing("Darkly settings KCM", "darkly")
		}
		want := ""
		if data, err := os.ReadFile(filepath.Join(c.e.RepoRoot, "sdata", "dist-void", "install-deps.sh")); err == nil {
			if m := regexp.MustCompile(`(?m)^YDOTOOL_VERSION="([^"]*)"`).FindSubmatch(data); m != nil {
				want = string(m[1])
			}
		}
		have, _ := stdout(10*time.Second, "ydotoold", "--version")
		have = strings.TrimRight(have, "\n")
		if want != "" && have != "v"+want && !contains(ids, "ydotool") {
			missing("ydotool v"+want, "ydotool")
		}
	}

	lv2 := false
	// LV2_PATH first, as LV2 hosts read it, then the Nix profiles (NixOS sets no LV2_PATH and has no /usr/lib/lv2)
	lv2Dirs := filepath.SplitList(os.Getenv("LV2_PATH"))
	for _, p := range nixProfiles() {
		lv2Dirs = append(lv2Dirs, filepath.Join(p, "lib", "lv2"))
	}
	for _, dir := range append(lv2Dirs, "/usr/lib/lv2", "/usr/lib64/lv2", "/usr/local/lib/lv2", "/usr/local/lib64/lv2") {
		if globAny(filepath.Join(dir, "lsp-plugins*.lv2")) || globAny(filepath.Join(dir, "lsp*.lv2")) {
			lv2 = true
			break
		}
	}
	if !lv2 && lookPath("easyeffects") == "" && lookPath("flatpak") != "" {
		if _, code := run(10*time.Second, "flatpak", "info", "com.github.wwmm.easyeffects"); code == 0 {
			lv2 = true
		}
	}
	if !lv2 {
		missing("Linux Studio Plugins LV2", "lsp-plugins-lv2")
	}

	// Not commands either: the platform theme Qt apps take the colors through, and a color emoji font.
	if !anyFile(pluginDirs("platformthemes"), "KDEPlasmaPlatformTheme6.so") {
		missing("plasma-integration", "plasma-integration")
	}
	// The platform theme opens KDE apps' Open With dialog through keditfiletype (the Qt theming step fails without it).
	if lookPath("keditfiletype") == "" && lookPath("keditfiletype6") == "" {
		missing("kde-cli-tools", "kde-cli-tools")
	}
	if lookPath("fc-list") != "" {
		if out, _ := run(10*time.Second, "fc-list", ":", "family"); !strings.Contains(strings.ToLower(out), "noto color emoji") {
			missing("Noto Color Emoji", "font-noto-color-emoji")
		}
	}

	langs := map[string]bool{}
	if lookPath("tesseract") != "" {
		out, _ := stdout(10*time.Second, "tesseract", "--list-langs")
		for i, l := range lines(out) {
			if i > 0 {
				langs[l] = true
			}
		}
		matches, _ := filepath.Glob(filepath.Join(c.e.DataHome, "inir", "tessdata", "*.traineddata"))
		for _, m := range matches {
			langs[strings.TrimSuffix(filepath.Base(m), ".traineddata")] = true
		}
	}
	for _, m := range ocrModels {
		if !langs[m.lang] {
			missing(m.name, m.id)
		}
	}

	if len(names) == 0 {
		s.pass("All dependencies available")
		return
	}
	s.missing = ids
	text := "Missing: " + strings.Join(names, " ")
	switch c.e.OS {
	case "arch", "fedora", "debian", "ubuntu", "void", "aerynos":
		c.providerMend(s, text, "All dependencies available", "dependencies", ids...)
	default:
		s.fail(text)
	}
	switch c.e.OS {
	case "arch":
		s.hint("Run: ./setup install (installs the matching Arch packages)")
	case "fedora":
		s.hint("Run: sudo dnf install ... (see ./setup install)")
	case "debian", "ubuntu":
		s.hint("Run: sudo apt install ... (see ./setup install)")
	case "void":
		s.hint("Run: ./setup install (repairs the matching XBPS providers)")
	case "aerynos":
		s.hint("Run: ./setup install (installs the matching moss packages)")
	default:
		s.hint("Install these tools using your package manager")
		s.info("Automatic install not available for " + c.e.OS + ". Install manually.")
	}
}

// --- 2 ------------------------------------------------------------------------

type font struct{ pattern, display string }

var (
	criticalFonts  = []font{{"Material Symbols Rounded", "Material Symbols Rounded"}, {"JetBrainsMono Nerd", "JetBrainsMono Nerd Font"}}
	importantFonts = []font{{"Roboto Flex", "Roboto Flex"}, {"Gabarito", "Gabarito"}, {"Oxanium", "Oxanium"}, {"Noto Color Emoji", "Noto Color Emoji"}}
	optionalFonts  = []font{{"Rubik", "Rubik"}, {"Space Grotesk", "Space Grotesk"}, {"Readex Pro", "Readex Pro"}}
	// Fonts _try_install_font_package can fetch without an AUR helper.
	downloadableFonts = map[string]bool{"Material Symbols Rounded": true, "JetBrainsMono Nerd Font": true,
		"Roboto Flex": true, "Gabarito": true, "Oxanium": true}
)

func (c *checker) fonts(s *step) {
	if lookPath("fc-list") == "" {
		s.fail("fontconfig not installed (cannot verify fonts)")
		return
	}
	cache, _ := stdout(30*time.Second, "fc-list", ":", "family")
	installed := func(pattern string) bool {
		re, err := regexp.Compile("(?i)" + bre(pattern))
		return err == nil && re.MatchString(cache)
	}
	var crit, imp, opt, configured []string
	for _, f := range criticalFonts {
		if !installed(f.pattern) {
			crit = append(crit, f.display)
		}
	}
	for _, f := range importantFonts {
		if !installed(f.pattern) {
			imp = append(imp, f.display)
		}
	}
	for _, f := range optionalFonts {
		if !installed(f.pattern) {
			opt = append(opt, f.display)
		}
	}
	if cfg := filepath.Join(c.e.ConfDir, "config.json"); isFile(cfg) && c.jq {
		for _, f := range configuredFonts(cfg, c.e.RuntimeDir) {
			switch strings.ToLower(f) {
			case "sans", "sans-serif", "serif", "monospace", "system-ui", "auto":
				continue
			}
			if !installed(f) {
				configured = append(configured, f)
			}
		}
	}
	total := len(crit) + len(imp) + len(configured)
	if total == 0 && len(opt) == 0 {
		s.pass("All fonts installed")
		return
	}
	if total == 0 {
		s.warn("Optional fonts missing: " + strings.Join(opt, " "))
		s.pass("Required and configured fonts OK")
		return
	}
	helper := c.e.OS == "arch" && (lookPath("yay") != "" || lookPath("paru") != "")
	canFix := func(name string) bool { return helper || downloadableFonts[name] }
	report := func(names []string, label, hint string) {
		var fix, stuck []string
		for _, n := range names {
			if canFix(n) {
				fix = append(fix, n)
			} else {
				stuck = append(stuck, n)
			}
		}
		if len(fix) > 0 {
			c.providerMend(s, label+strings.Join(fix, " "), fmt.Sprintf("Installed %d font(s)", len(fix)), "fonts", fix...)
		}
		if len(stuck) > 0 {
			s.fail(label + strings.Join(stuck, " "))
			s.hint(hint)
		}
	}
	report(crit, "CRITICAL fonts missing: ", "Shell icons will be broken without these")
	report(imp, "Important fonts missing: ", "Install manually or run: ./setup install")
	// A configured family the doctor installs anyway (it is one of the above) comes back with it.
	missingNow := map[string]bool{}
	for _, n := range append(append([]string{}, crit...), imp...) {
		missingNow[n] = canFix(n)
	}
	var stuck []string
	for _, f := range configured {
		if !missingNow[f] {
			stuck = append(stuck, f)
		}
	}
	if len(stuck) > 0 {
		problem := "Configured fonts unavailable: " + strings.Join(stuck, " ")
		if c.hasRepairProviders() && c.e.RuntimeDir != "" && isFile(filepath.Join(c.e.RuntimeDir, "scripts/colors/link-bundled-fonts.sh")) {
			c.providerMend(s, problem, "Linked bundled fonts", "bundled-fonts")
		} else {
			s.fail(problem)
		}
		s.hint("Choose an installed family or install the selected font")
	}
	if len(opt) > 0 {
		s.warn("Optional fonts missing: " + strings.Join(opt, " "))
	}
}

// configuredFonts is the jq query of check_fonts, sorted and unique: Material's fonts from
// the base config, every other family's from the key its plugin.json names (settings.font),
// or the font it falls back to when that key is unset.
func configuredFonts(path, runtime string) []string {
	var cfg map[string]any
	if !readJSON(path, &cfg) {
		return nil
	}
	type font struct {
		Key      string
		Fallback any
	}
	keys := []font{{Key: "appearance.typography.mainFont"}, {Key: "appearance.typography.titleFont"}, {Key: "appearance.typography.monospaceFont"}}
	manifests, _ := filepath.Glob(filepath.Join(runtime, "modules", "*", "plugin.json"))
	for _, m := range manifests {
		var p struct {
			Settings struct {
				Font font `json:"font"`
			} `json:"settings"`
		}
		if runtime != "" && readJSON(m, &p) && p.Settings.Font.Key != "" {
			keys = append(keys, p.Settings.Font)
		}
	}
	set := map[string]bool{}
	for _, k := range keys {
		var v any = cfg
		for _, part := range strings.Split(k.Key, ".") {
			m, _ := v.(map[string]any)
			v = m[part]
		}
		if s, ok := v.(string); !ok || s == "" {
			v = k.Fallback
		}
		if s, ok := v.(string); ok && s != "" {
			set[s] = true
		}
	}
	var out []string
	for f := range set {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// bre turns a grep basic regular expression into Go syntax for the plain
// names doctor matches: only `.`, `*`, `^`, `$`, brackets and GNU's `\|`
// (one font under two names) keep a meaning.
func bre(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		switch c := p[i]; {
		case c == '\\' && i+1 < len(p) && p[i+1] == '|':
			b.WriteByte('|')
			i++
		case strings.IndexByte("+?(){}|", c) >= 0:
			b.WriteString(`\` + string(c))
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// --- 3 ------------------------------------------------------------------------

func (c *checker) repo(s *step) {
	if c.e.Version().UpdateStrategy() == "package-manager" {
		s.pass("Repo checkout state not required for package-managed installs")
		return
	}
	root := c.e.RepoRoot
	if !exists(filepath.Join(root, ".git")) {
		s.fail("Repo checkout is missing git metadata")
		s.hint("Run setup from a real iNiR checkout, not a random copy")
		return
	}
	branch, code := stdout(10*time.Second, "git", "-C", root, "rev-parse", "--abbrev-ref", "HEAD")
	branch = strings.TrimSpace(branch)
	if code != 0 || branch == "" {
		branch = "unknown"
	}
	tracked := branch
	if branch == "HEAD" || branch == "unknown" {
		tracked = "main"
	}
	if branch == "HEAD" {
		s.fail("Repo checkout is detached HEAD")
		s.hint("setup update cannot pull automatically until you check out a branch")
		return
	}
	state := 2
	if !c.offline {
		state = remoteState(root, tracked)
	}
	switch state {
	case 0:
		s.pass("Repo checkout behind origin/" + tracked + " (update available)")
		s.hint("Run: ./setup update")
	case 1:
		s.pass("Repo checkout tracks origin/" + tracked)
	case 2:
		s.pass("Repo remote check skipped")
	case 3:
		s.pass("Repo checkout has local commits ahead of origin/" + tracked)
	case 4:
		s.fail("Repo checkout diverged from origin/" + tracked)
		s.hint("Run: inir update --realign")
	}
	if branch != "main" && branch != "master" && branch != "prerelease" {
		s.warn("Tracking neither stable nor prerelease: " + branch)
	}
}

// remoteState is check_remote_updates (sdata/lib/snapshots.sh): 0 behind,
// 1 even, 2 could not check, 3 ahead, 4 diverged.
func remoteState(root, branch string) int {
	if !exists(filepath.Join(root, ".git")) {
		return 2
	}
	if _, code := run(60*time.Second, "git", "-C", root, "fetch", "origin", "--quiet"); code != 0 {
		return 2
	}
	out, code := stdout(10*time.Second, "git", "-C", root, "rev-list", "--left-right", "--count", "HEAD...origin/"+branch)
	if code != 0 {
		return 2
	}
	var local, remote int
	fmt.Sscan(out, &local, &remote)
	switch {
	case local == 0 && remote == 0:
		return 1
	case local == 0:
		return 0
	case remote == 0:
		return 3
	}
	return 4
}

// --- 4, 5 ---------------------------------------------------------------------

func (c *checker) criticalFiles(s *step) {
	target, ok := c.runtimeOr(s, "Critical files")
	if !ok {
		return
	}
	missing := 0
	for _, f := range []string{"shell.qml", "GlobalStates.qml", "modules/common/Config.qml", "services/NiriService.qml"} {
		if !isFile(filepath.Join(target, f)) {
			s.fail("Missing: " + f)
			missing++
		}
	}
	// families come from the hub: the one in use, and every plugin linked in, must reach its plugin.json
	family := "ii"
	if cfg := filepath.Join(c.e.ConfDir, "config.json"); isFile(cfg) {
		// no jq or a broken config: the family can't be told, so it isn't judged (like bash)
		family = ""
		var m struct {
			PanelFamily any `json:"panelFamily"`
		}
		if c.jq && readJSON(cfg, &m) {
			family = "ii"
			if s, ok := m.PanelFamily.(string); ok && s != "" {
				family = s
			}
		}
	}
	if family != "" && !isFile(filepath.Join(target, "modules", family, "plugin.json")) {
		s.fail("Desktop family not installed: " + family + " (run: inir hub install " + family + ")")
		missing++
	}
	modules, _ := os.ReadDir(filepath.Join(target, "modules"))
	for _, m := range modules {
		if _, err := os.Stat(filepath.Join(target, "modules", m.Name())); m.Type()&os.ModeSymlink != 0 && err != nil {
			s.fail("Plugin link broken: modules/" + m.Name() + " (run: inir hub install " + m.Name() + ")")
			missing++
		}
	}
	if missing == 0 {
		s.pass("Critical files present")
	}
}

func (c *checker) scriptPermissions(s *step) {
	target, ok := c.runtimeOr(s, "Script permissions")
	if !ok {
		return
	}
	scripts := filepath.Join(target, "scripts")
	if !isDir(scripts) {
		return
	}
	type scriptFile struct {
		path string
		info fs.FileInfo
	}
	var bad []scriptFile
	err := filepath.WalkDir(scripts, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		script := strings.HasSuffix(name, ".sh") || strings.HasSuffix(name, ".fish") ||
			(strings.HasSuffix(name, ".py") && !matchGlob("test-*.py", name))
		if script && d.Type().IsRegular() && !accessX(p) {
			info, err := d.Info()
			if err != nil {
				return err
			}
			bad = append(bad, scriptFile{p, info})
		}
		return nil
	})
	if err != nil {
		s.fail("Could not inspect script permissions: " + err.Error())
		return
	}
	if len(bad) == 0 {
		s.pass("Script permissions OK")
		return
	}
	if c.e.Version().UpdateStrategy() == "package-manager" {
		s.fail("Packaged scripts are not executable")
		s.hint("Reinstall the iNiR shell package")
		return
	}
	s.mend(fmt.Sprintf("%d script(s) not executable", len(bad)), fmt.Sprintf("Fixed permissions on %d script(s)", len(bad)), func() error {
		for _, f := range bad {
			if err := makeExecutable(f.path, f.info); err != nil {
				return err
			}
		}
		return nil
	})
}

// --- 6 ------------------------------------------------------------------------

func (c *checker) launcher(s *step) {
	if c.binaryBehind() {
		c.providerMend(s, "The inir command is older than this iNiR", "Installed the inir command", "cli-binary")
	}
	strategy := c.e.Version().UpdateStrategy()
	cmd := lookPath("inir")
	expected := filepath.Join(c.e.BinHome, "inir")
	payload := c.e.payloadRoot()
	if payload == "" && strategy != "package-manager" {
		s.fail("Installed payload is missing; repair the installation before refreshing its launcher")
		return
	}
	repoLauncher := filepath.Join(payload, "scripts", "inir")
	runtimeLauncher := filepath.Join(c.e.RuntimeDir, "scripts", "inir")

	if strategy == "package-manager" {
		if cmd != "" {
			s.pass("Launcher available")
		} else {
			s.fail("inir launcher not found in PATH")
			s.hint("Run the package install flow again, or install the launcher manually")
		}
		return
	}
	if !isFile(repoLauncher) {
		if cmd != "" || isExec(runtimeLauncher) {
			s.pass("Launcher available")
		} else {
			s.fail("Launcher missing")
		}
		return
	}
	refreshed := false
	if !isExec(expected) {
		c.providerMend(s, "Launcher missing: "+expected, "Installed launcher to "+expected, "launcher")
		refreshed = true
	} else if !sameContent(repoLauncher, expected) {
		c.providerMend(s, "Launcher content differs from installed payload", "Refreshed launcher from installed payload", "launcher")
		refreshed = true
	}
	if cmd == "" {
		s.fail("Launcher not in PATH")
		s.hint("Expected launcher at " + expected)
	}
	real := readlinkF(cmd)
	if real == "" {
		real = cmd
	}
	// After the refresh the launcher on PATH belongs to the installed payload.
	if cmd != "" && !(refreshed && real == readlinkF(expected)) && !sameContent(repoLauncher, real) {
		s.fail("PATH resolves an outdated launcher: " + cmd)
		s.hint("Expected launcher content from " + repoLauncher)
	}
	if c.desktopIntegrationStale() {
		c.providerMend(s, "Desktop integration out of date", "Refreshed desktop integration", "desktop-integration")
	}
	s.pass("Launcher current")
}

func (c *checker) binaryBehind() bool {
	var pins struct {
		CLI struct{ Version string } `json:"cli"`
	}
	exe, err := os.Executable()
	installed := filepath.Join(c.e.DataHome, "inir", "cli", "inir")
	if err != nil || strings.TrimSuffix(exe, " (deleted)") != installed || buildinfo.Version == "dev" ||
		c.e.Getenv("INIR_FETCH_CLI") == "0" || c.e.payloadRoot() == "" ||
		!readJSON(filepath.Join(c.e.payloadRoot(), "sdata", "prebuilt.json"), &pins) {
		return false
	}
	version, code := stdout(5*time.Second, installed, "cli", "version")
	fields := strings.Fields(version)
	if code != 0 || len(fields) < 2 || fields[0] != "inir-cli" {
		return true
	}
	return buildinfo.Newer(pins.CLI.Version, fields[1])
}

// desktopIntegrationStale is whether sync_user_desktop_integration_from_repo
// (sdata/lib/functions.sh) would write the icon or a .desktop file.
func (c *checker) desktopIntegrationStale() bool {
	launcher := filepath.Join(c.e.BinHome, "inir")
	// The app icon: assets/icons/inir.svg (a base before 2.34 shipped a symbolic one under another name).
	icon := filepath.Join(c.e.payloadRoot(), "assets", "icons", "inir.svg")
	if !isFile(icon) {
		icon = filepath.Join(c.e.payloadRoot(), "assets", "icons", "desktop-symbolic.svg")
	}
	if isFile(icon) {
		target := filepath.Join(c.e.DataHome, "icons", "hicolor", "scalable", "apps", "inir.svg")
		if !isFile(target) || !sameContent(icon, target) {
			return true
		}
	}
	for _, name := range []string{"inir", "inir-settings"} {
		src := filepath.Join(c.e.payloadRoot(), "assets", "applications", name+".desktop")
		data, err := os.ReadFile(src)
		if err != nil {
			continue
		}
		command := "service restart"
		if name == "inir-settings" {
			command = "settings"
		}
		want := regexp.MustCompile(`(?m)^Exec=.*$`).ReplaceAllLiteral(data, []byte("Exec="+launcher+" "+command))
		have, err := os.ReadFile(filepath.Join(c.e.DataHome, "applications", name+".desktop"))
		if err != nil || !bytes.Equal(want, have) {
			return true
		}
	}
	return false
}

// --- 7, 8 ---------------------------------------------------------------------

// --- 9, 10 --------------------------------------------------------------------

// --- 12 -----------------------------------------------------------------------

func (c *checker) niriRunning(s *step) {
	// Resolve afresh on each diagnosis, including the check after a repair.
	// The manager's old environment is not evidence of the current display.
	raw := c.e.processCompositorEnv()
	if raw.Get("RIN_SOCKET") != "" && session.Compositor(raw) == "" {
		s.fail("No supported compositor session detected")
		return
	}
	sd := session.NewSystemd(c.e.RuntimeHome)
	e := session.Resolve(session.NewEnv(raw.List()), sd)
	name := session.Compositor(e)
	if name == "niri" || (name == "" && e.Get("XDG_CURRENT_DESKTOP") == "" &&
		raw.Get("DISPLAY") == "" && raw.Get("RIN_SOCKET") == "") {
		if sock, display, ok := sd.NiriSockets(e); ok {
			if (raw.Get("WAYLAND_DISPLAY") == "" || raw.Get("WAYLAND_DISPLAY") == display) &&
				(raw.Get("NIRI_SOCKET") == "" || raw.Get("NIRI_SOCKET") == sock) {
				e["NIRI_SOCKET"], e["WAYLAND_DISPLAY"], e["XDG_CURRENT_DESKTOP"] = sock, display, "niri"
				if err := session.Probe(e); err != nil {
					s.fail("Niri session detected but its native IPC did not respond")
					s.hint(err.Error())
					return
				}
				if manager := sd.Environment(); manager["NIRI_SOCKET"] != sock || manager["WAYLAND_DISPLAY"] != display {
					s.mend("Niri session environment is missing from the user manager", "Repaired Niri session environment in the user manager", func() error {
						// Never publish a socket of a different service process if
						// Niri restarted after Doctor diagnosed the issue.
						current := session.NewSystemd(c.e.RuntimeHome)
						gotSock, gotDisplay, ok := current.NiriSockets(e)
						if !ok || gotSock != sock || gotDisplay != display {
							return fmt.Errorf("Niri service sockets changed meanwhile")
						}
						if err := session.Probe(e); err != nil {
							return err
						}
						if manager := current.Environment(); manager["NIRI_SOCKET"] == sock && manager["WAYLAND_DISPLAY"] == display {
							return nil
						}
						return userctl("set-environment", "NIRI_SOCKET="+sock, "WAYLAND_DISPLAY="+display)
					})
					return
				}
				// Refresh the in-process snapshot for the remaining Doctor steps.
				if c.e.resolved != nil {
					c.e.resolved["NIRI_SOCKET"], c.e.resolved["WAYLAND_DISPLAY"], c.e.resolved["XDG_CURRENT_DESKTOP"] = sock, display, "niri"
				}
				s.pass("Niri compositor running")
				return
			}
			// An explicit different session (for example a nested Niri)
			// must be probed on its own socket, not imported into systemd.
			if e.Get("NIRI_SOCKET") == "" || e.Get("NIRI_SOCKET") == sock {
				s.fail("Niri session socket does not belong to the current display")
				return
			}
		} else if (raw.Get("NIRI_SOCKET") == "" || e.Get("NIRI_SOCKET") == "") &&
			sd.Show("niri.service", "ActiveState")["ActiveState"] == "active" {
			s.fail("niri.service is running but its session sockets could not be verified")
			return
		}
	}
	label := map[string]string{"jay": "Jay", "niri": "Niri", "hyprland": "Hyprland", "umbriel": "Umbriel"}[name]
	if label == "" {
		s.fail("No supported compositor session detected (Niri, Umbriel, Hyprland or Jay)")
		return
	}
	if err := session.Probe(e); err != nil {
		s.fail(label + " session detected but its native IPC did not respond")
		s.hint(err.Error())
		return
	}
	s.pass(label + " compositor running")
	if name == "jay" && session.JayDisplay(e) == "" {
		s.fail("Jay privileged Wayland socket is missing; iNiR needs it for shell protocols")
	}
}

func envValue(env, key string) string {
	for _, l := range lines(env) {
		if strings.HasPrefix(l, key+"=") {
			return strings.TrimPrefix(l, key+"=")
		}
	}
	return ""
}

// --- 13 -----------------------------------------------------------------------

func (c *checker) helpers(s *step) {
	if !c.accelHooksOK() {
		c.providerMend(s, "inir-accel hooks do not match what is installed", "inir-accel hooks match what is installed again", "accel-hooks")
	}
	// ytdlp_build: upstream builds yt-dlp for these two; elsewhere the distro's is the one
	ownBuild := goruntime.GOARCH == "amd64" || goruntime.GOARCH == "arm64"
	switch {
	case isExec(filepath.Join(c.e.DataHome, "inir", "yt-dlp", "yt-dlp")):
		s.pass("yt-dlp OK")
	case !ownBuild && lookPath("yt-dlp") != "":
		s.pass("yt-dlp OK (the distro's: no upstream build for this machine)")
	default:
		c.providerMend(s, "yt-dlp missing for YT Music", "Installed current yt-dlp for YT Music", "yt-dlp")
	}
	if denoCompatible(lookPath("deno")) {
		s.pass("YT Music JS runtime OK")
	} else {
		c.providerMend(s, "YT Music JS runtime missing or older than Deno 2.3", "Installed current Deno runtime for YT Music", "deno")
	}
}

// denoCompatible is ytmusic-deno-compatible: Deno 2.3.0 or newer.
func denoCompatible(bin string) bool {
	if bin == "" || !accessX(bin) {
		return false
	}
	out, _ := stdout(10*time.Second, bin, "--version")
	ls := lines(out)
	if len(ls) == 0 {
		return false
	}
	f := strings.Fields(ls[0])
	if len(f) < 2 {
		return false
	}
	var v [3]int
	for i, p := range strings.SplitN(f[1], ".", 4) {
		if i >= 3 {
			break
		}
		n := 0
		if _, err := fmt.Sscanf(p, "%d", &n); err != nil || fmt.Sprint(n) != p {
			return false
		}
		v[i] = n
	}
	return v[0] > 2 || (v[0] == 2 && v[1] >= 3)
}

// --- 14, 15, 16, 17 -----------------------------------------------------------

var qsVersion = regexp.MustCompile(`\b0\.\d+\.\d+\b`)

func stringsFirst(bin string, re *regexp.Regexp, whole bool) string {
	out, _ := stdout(30*time.Second, "strings", bin)
	for _, l := range lines(out) {
		if whole {
			if re.MatchString(l) {
				return l
			}
		} else if m := re.FindString(l); m != "" {
			return m
		}
	}
	return ""
}

func (c *checker) staleQuickshell(s *step) {
	qs := lookPath("qs")
	if qs == "" {
		s.pass("No stale local quickshell")
		return
	}
	real := readlinkF(qs)
	if real == "" {
		real = qs
	}
	if !strings.HasPrefix(real, c.e.Home+"/.local/bin/") && !strings.HasPrefix(real, "/usr/local/bin/") {
		s.pass("No stale local quickshell")
		return
	}
	system := ""
	if isExec("/usr/bin/qs") {
		system = "/usr/bin/qs"
	} else if isExec("/usr/bin/quickshell") {
		system = "/usr/bin/quickshell"
	}
	if system == "" {
		s.pass("No stale local quickshell")
		return
	}
	if lookPath("strings") != "" {
		local, sys := stringsFirst(real, qsVersion, false), stringsFirst(system, qsVersion, false)
		if local != "" && sys != "" && local != sys {
			s.fail("Stale local quickshell shadows system package")
			s.warn("Local:  " + real + " (" + local + ")")
			s.warn("System: " + system + " (" + sys + ")")
			s.hint("Fix: rm " + real)
			if isSymlink(qs) && qs != real {
				s.hint("Also: rm " + qs)
			}
			return
		}
	}
	s.pass("No stale local quickshell")
}

var (
	abiMismatch = regexp.MustCompile(`(?i)built against Qt|Qt.*mismatch|incompatible Qt`)
	qtVersion   = regexp.MustCompile(`^6\.\d+\.\d+$`)
	tripleEnd   = regexp.MustCompile(`[0-9]+\.[0-9]+\.[0-9]+$`)
)

// ABIMismatch is _doctor_abi_detect: a message when Quickshell was built for
// another Qt than the one installed, "" when they match or qs is missing.
func ABIMismatch() string {
	qs := lookPath("qs")
	if qs == "" {
		return ""
	}
	env := []string{"QT_QPA_PLATFORM=offscreen"}
	out, _ := runEnv(5*time.Second, env, "qs", "--version")
	for _, l := range lines(out) {
		if abiMismatch.MatchString(l) {
			return l
		}
	}
	build := ""
	if lookPath("strings") != "" {
		build = stringsFirst(qs, qtVersion, true)
	}
	runtime := ""
	if isSymlink("/usr/lib/libQt6Core.so.6") {
		runtime = tripleEnd.FindString(readlinkF("/usr/lib/libQt6Core.so.6"))
	}
	if runtime == "" && lookPath("pkg-config") != "" {
		v, _ := stdout(10*time.Second, "pkg-config", "--modversion", "Qt6Core")
		runtime = strings.TrimSpace(v)
	}
	if build != "" && runtime != "" && build != runtime {
		return "Quickshell built against Qt " + build + " but system has Qt " + runtime
	}
	return ""
}

// _PREBUILT_GO in sdata/lib/prebuilt.sh: the helpers v2.33 compiled from Go, inir-accel's now
var accelGo = []string{"inir-washi", "inir-opencode-themegen", "inir-vscode-themegen", "inir-zed-themegen"}

// accelHooksOK is prebuilt_accel_hooks_ok: the hooks point at accel/current while it is
// there, and none is left pointing at it once it went.
func (c *checker) accelHooksOK() bool {
	bin := filepath.Join(c.e.DataHome, "inir", "accel", "current", "inir-accel")
	state := filepath.Join(c.e.StateHome, "quickshell")
	var hooks []string
	for _, g := range accelGo {
		hooks = append(hooks, filepath.Join(state, "user", "generated", "bin", g))
	}
	if isExec(bin) {
		for _, h := range hooks {
			if t, _ := os.Readlink(h); t != bin {
				return false
			}
		}
		return true
	}
	for _, h := range hooks {
		if t, _ := os.Readlink(h); strings.HasSuffix(t, "/accel/current/inir-accel") {
			return false
		}
	}
	return true
}

// pendingAddons is prebuilt_pending_addons: the titles of the add-ons this machine takes (their
// "when" config key is true) whose part is unpacked and they are not. An add-on has its part's version.
type pendingAddon struct {
	name, title, version string
	repairable           bool
}

func (c *checker) pendingAddons() []pendingAddon {
	if goruntime.GOARCH != "amd64" || (c.e.Getenv("INIR_PREBUILT") != "" && c.e.Getenv("INIR_PREBUILT") != "1") {
		return nil
	}
	var pins struct {
		Parts map[string]struct{ Dest, With, When, Title, Version, Sha256 string } `json:"parts"`
	}
	if c.e.payloadRoot() == "" || !readJSON(filepath.Join(c.e.payloadRoot(), "sdata", "prebuilt.json"), &pins) {
		return nil
	}
	var cfg map[string]any
	readJSON(filepath.Join(c.e.ConfDir, "config.json"), &cfg)
	var out []pendingAddon
	for name, p := range pins.Parts {
		if p.With == "" || p.When == "" || p.Sha256 == "" {
			continue
		}
		var v any = cfg
		for _, k := range strings.Split(p.When, ".") {
			m, _ := v.(map[string]any)
			v = m[k]
		}
		if v != true || p.Dest != "runtime" {
			continue
		}
		parent := pins.Parts[p.With]
		dir := filepath.Join(c.e.DataHome, "inir", p.Dest, "current")
		active, _ := os.Readlink(dir)
		parentMark, _ := os.ReadFile(filepath.Join(dir, ".sha256"))
		matching := active == parent.Version && parent.Version != "" && parent.Sha256 != "" && strings.TrimSpace(string(parentMark)) == parent.Sha256
		mark, _ := os.ReadFile(filepath.Join(dir, "."+name+".sha256"))
		// A local/development runtime is not a target for a published add-on.
		// If it already supplies the feature, no published marker is needed.
		if addonFilesPresent(name, dir) && (!matching || strings.TrimSpace(string(mark)) == p.Sha256) {
			continue
		}
		if p.Title == "" {
			p.Title = name
		}
		out = append(out, pendingAddon{name: name, title: p.Title, version: parent.Version, repairable: matching})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// Keep the installed-file check aligned with the bundle and prebuilt downloader.
func addonFilesPresent(name, dir string) bool {
	if name != "qs-rs-webengine" {
		return true
	}
	for _, file := range []string{"qml/QtWebEngine/qmldir", "qml/QtWebChannel/qmldir", "lib/libQt6WebEngineCore.so.6", "libexec/qt.conf", "resources/qtwebengine_resources.pak"} {
		st, err := os.Stat(filepath.Join(dir, file))
		if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
			return false
		}
	}
	helper := filepath.Join(dir, "libexec/QtWebEngineProcess")
	return isFile(helper) && isExec(helper)
}

// shellQs is _doctor_qs: the qs the shell runs on, or the one the launcher starts when none runs.
func (c *checker) shellQs() string { return shell.Runtime(c.e.DataHome, lookPath) }

// ownRuntime is runtime/current when setup put qs-rs there (sdata/lib/prebuilt.sh): the
// launcher starts it before any qs in PATH, and it carries its own Qt.
func (c *checker) ownRuntime() string {
	if p := filepath.Join(c.e.DataHome, "inir", "runtime", "current"); isSymlink(p) {
		return p
	}
	return ""
}

func (c *checker) qtABI(s *step) {
	if own := c.ownRuntime(); own != "" {
		ver, _ := os.Readlink(own)
		if _, code := runEnv(20*time.Second, []string{"QT_QPA_PLATFORM=offscreen"}, filepath.Join(own, "bin", "qs"), "--version"); code == 0 {
			s.pass("qs-rs " + ver + " runs on its own Qt")
			for _, addon := range c.pendingAddons() {
				if !addon.repairable {
					s.warn(addon.title + " unavailable in active runtime; requires matching runtime " + addon.version)
					continue
				}
				if addon.name == "qs-rs-webengine" {
					s.mend("Missing: "+addon.title, "Got "+addon.title, func() error {
						handled, err := InstallWebEngine(c.e, c.out)
						if !handled {
							return fmt.Errorf("installed setup predates scoped WebEngine repair; use its matching inir webengine command or update")
						}
						return err
					})
				} else {
					c.providerMend(s, "Missing: "+addon.title, "Got "+addon.title, "runtime-addons")
				}
			}
			return
		}
		s.mend("qs-rs "+ver+" does not start here",
			"qs-rs "+ver+" does not start here, so the shell runs on Quickshell; inir update tries qs-rs again", func() error {
				return c.retireFailedRuntime(own, ver)
			})
		return
	}
	if lookPath("qs") == "" {
		return
	}
	if msg := ABIMismatch(); msg != "" {
		s.fail("Quickshell was built for another Qt version: " + msg)
		s.warn("Quickshell uses Qt internals and asks to be rebuilt after every Qt update. Until then it can crash.")
		s.hint("Fix: inir doctor --fix-abi")
		return
	}
	s.pass("Quickshell/Qt ABI compatible")
}

func (c *checker) polkit(s *step) {
	out, _ := stdout(5*time.Second, "pidof", "-s", "polkit-gnome-authentication-agent-1", "lxqt-policykit-agent",
		"polkit-kde-authentication-agent-1", "polkit-mate-authentication-agent-1", "lxpolkit")
	if pid := strings.TrimSpace(out); pid != "" {
		comm, _ := stdout(5*time.Second, "ps", "-o", "comm=", "-p", pid)
		s.pass("Password prompts: your own agent (" + strings.TrimSpace(comm) + ")")
		return
	}
	if cfg := filepath.Join(c.e.ConfDir, "config.json"); isFile(cfg) && c.jq {
		var m struct {
			Modules map[string]any `json:"modules"`
		}
		if readJSON(cfg, &m) {
			if v, ok := m.Modules["polkit"].(bool); ok && !v {
				s.pass("Password prompts: the shell's agent is off (modules.polkit)")
				return
			}
		}
	}
	if c.ownRuntime() != "" {
		s.pass("Password prompts: answered by the shell")
		return
	}
	qs := ""
	if p := lookPath("qs"); p != "" {
		qs = readlinkF(p)
	}
	if qs == "" {
		return
	}
	ldd, code := stdout(10*time.Second, "ldd", qs)
	if code != 0 {
		return
	}
	if strings.Contains(ldd, "libpolkit-agent-1") {
		s.pass("Password prompts: answered by the shell")
		return
	}
	s.fail("Quickshell was built without Polkit: apps asking for your password get no prompt")
	s.warn("Install a Quickshell built with Polkit (your distribution's package has it), or run an agent of your own.")
}

func (c *checker) quickshellLoads(s *step) {
	target, ok := c.runtimeOr(s, "Quickshell")
	if !ok {
		return
	}
	if r := readlinkF(target); r != "" {
		target = r
	}
	if c.e.Getenv("WAYLAND_DISPLAY") == "" && c.e.Getenv("DISPLAY") == "" && c.e.Getenv("NIRI_SOCKET") == "" {
		s.pass("Quickshell (skipped - no display)")
		return
	}
	e := c.e.compositorEnv()
	display := session.ShellDisplay(e)
	if display == "" && session.Compositor(e) == "jay" {
		s.fail("Jay privileged Wayland socket is missing")
		return
	}
	if display == "" {
		s.fail("No supported Wayland display for iNiR")
		return
	}
	if shell.RunningOnDisplay(target, display) {
		s.pass("Quickshell running")
		return
	}
	s.mend("Quickshell is not running", "iNiR started through its launcher", func() error {
		return c.startMissingShell(target, display)
	})
}

// --- 18 -----------------------------------------------------------------------

func (c *checker) themeColors(s *step) {
	colorsJSON := filepath.Join(c.e.StateHome, "quickshell", "user", "generated", "colors.json")
	colorsSCSS := filepath.Join(c.e.StateHome, "quickshell", "user", "generated", "material_colors.scss")
	darkly := filepath.Join(c.e.DataHome, "color-schemes", "Darkly.colors")
	scriptIn := func(rel string) string {
		if c.e.RuntimeDir != "" && isFile(filepath.Join(c.e.RuntimeDir, rel)) {
			return filepath.Join(c.e.RuntimeDir, rel)
		}
		if root := c.repoRoot(); root != "" && isFile(filepath.Join(root, rel)) {
			return filepath.Join(root, rel)
		}
		return ""
	}

	if isFile(colorsJSON) || isFile(colorsSCSS) {
		s.pass("Theme colors generated")
	} else {
		wallpaper, source := "", "configured wallpaper"
		if cfg := filepath.Join(c.e.ConfDir, "config.json"); isFile(cfg) {
			var m struct {
				Background map[string]any `json:"background"`
			}
			if readJSON(cfg, &m) {
				wallpaper, _ = m.Background["wallpaperPath"].(string)
			}
		}
		if wallpaper == "" || !isFile(wallpaper) || !nonEmpty(wallpaper) {
			wallpaper = c.fallbackWallpaper()
			if wallpaper != "" {
				source = "bundled fallback wallpaper"
			}
		}
		switch {
		case wallpaper == "" || !isFile(wallpaper) || !nonEmpty(wallpaper):
			s.fail("Theme colors not generated")
			s.hint("Set a wallpaper via settings, then run: ./setup doctor")
			return
		case !isExec(c.accelBin()):
			s.fail("Theme colors regeneration failed")
			s.hint("inir-accel is missing or failed: run inir update")
			return
		default:
			s.mend("Theme colors not generated", "Regenerated theme colors from "+source, func() error {
				return c.generateThemeColors(wallpaper, colorsJSON, colorsSCSS)
			})
		}
	}

	if isFile(darkly) {
		s.pass("Darkly Qt colors OK")
		return
	}
	var cfg map[string]any
	if readJSON(filepath.Join(c.e.ConfDir, "config.json"), &cfg) && !digBool(cfg, "appearance.wallpaperTheming.enableQtApps", true) {
		s.pass("Qt app theming disabled")
		return
	}
	script := scriptIn("scripts/colors/apply-gtk-theme.sh")
	if script == "" {
		s.fail("Darkly Qt colors missing: app theme helper unavailable")
		return
	}
	s.mend("Darkly Qt colors missing", "Regenerated Darkly Qt colors", func() error {
		if isFile(darkly) {
			return nil
		}
		if !isFile(colorsJSON) && !isFile(colorsSCSS) {
			return fmt.Errorf("theme colors are not generated")
		}
		return c.runThemeRepair("bash", script)
	})
}

// fallbackWallpaper is doctor_fallback_wallpaper: the first non-empty image
// in the shipped wallpapers.
// accelBin is the inir-accel the shell runs (scripts/lib/accel.sh: INIR_ACCEL first).
func (c *checker) accelBin() string {
	if p := c.e.Getenv("INIR_ACCEL"); p != "" {
		return p
	}
	return filepath.Join(c.e.DataHome, "inir", "accel", "current", "inir-accel")
}

func (c *checker) fallbackWallpaper() string {
	var dirs []string
	if c.e.RuntimeDir != "" {
		dirs = append(dirs, filepath.Join(c.e.RuntimeDir, "assets", "wallpapers"))
	}
	if root := c.repoRoot(); root != "" {
		dirs = append(dirs, filepath.Join(root, "assets", "wallpapers"))
	}
	for _, d := range dirs {
		for _, f := range images(d) {
			if nonEmpty(f) {
				return f
			}
		}
	}
	return ""
}

// images lists the jpg, jpeg, png and webp files right inside dir, like
// `find -maxdepth 1 -type f -iname ...` (in directory order).
func images(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, en := range entries {
		if !en.Type().IsRegular() {
			continue
		}
		switch strings.ToLower(filepath.Ext(en.Name())) {
		case ".jpg", ".jpeg", ".png", ".webp":
			out = append(out, filepath.Join(dir, en.Name()))
		}
	}
	return out
}

// --- 19 -----------------------------------------------------------------------

func qtPluginDir(tool string) string {
	if lookPath(tool) == "" {
		return ""
	}
	out, _ := stdout(10*time.Second, tool, "--plugin-dir")
	return strings.TrimSpace(out)
}

func pluginDirs(sub string) []string {
	var dirs []string
	dir := ""
	if lookPath("qtpaths6") != "" {
		dir = qtPluginDir("qtpaths6")
	} else if lookPath("qtpaths") != "" {
		dir = qtPluginDir("qtpaths")
	}
	if dir != "" {
		dirs = append(dirs, filepath.Join(dir, sub))
	}
	// QT_PLUGIN_PATH as Qt itself reads it, then the Nix profiles: NixOS has no plugin dir under /usr, and the shell
	// on its own Qt runs without the session's QT_PLUGIN_PATH
	for _, d := range filepath.SplitList(os.Getenv("QT_PLUGIN_PATH")) {
		dirs = append(dirs, filepath.Join(d, sub))
	}
	for _, p := range nixProfiles() {
		dirs = append(dirs, filepath.Join(p, "lib", "qt-6", "plugins", sub))
	}
	// where setup builds Darkly when /usr belongs to the package manager (AerynOS)
	if home := os.Getenv("HOME"); home != "" {
		dirs = append(dirs, filepath.Join(home, ".local", "lib", "qt6", "plugins", sub))
	}
	for _, d := range []string{"/usr/lib/qt6/plugins", "/usr/lib64/qt6/plugins", "/usr/lib/x86_64-linux-gnu/qt6/plugins"} {
		dirs = append(dirs, filepath.Join(d, sub))
	}
	return dirs
}

// nixProfiles: where Nix installs what a person or the system has (the person's, NixOS's per-user and system ones).
func nixProfiles() []string {
	return []string{
		filepath.Join(os.Getenv("HOME"), ".nix-profile"),
		filepath.Join(os.Getenv("HOME"), ".local", "state", "nix", "profile"),
		filepath.Join("/etc/profiles/per-user", os.Getenv("USER")),
		"/run/current-system/sw",
		"/nix/var/nix/profiles/default",
	}
}

// homeBuildRuns is home_build_runs (sdata/lib/user-providers.sh): a program setup built into the home still finds
// every library it links, and a Python one finds its package for the Python there is now.
func homeBuildRuns(path string) bool {
	if !isELF(path) {
		py, err := filepath.EvalSymlinks("/usr/bin/python3")
		if err != nil {
			return true
		}
		site := filepath.Join(os.Getenv("HOME"), ".local", "lib", filepath.Base(py), "site-packages")
		mods, _ := filepath.Glob(filepath.Join(site, "_"+strings.TrimSuffix(filepath.Base(path), "-manager")+"*.so"))
		if len(mods) == 0 {
			return false
		}
		path = mods[0]
	}
	out, _ := run(5*time.Second, "ldd", path)
	return !strings.Contains(out, "not found")
}

// umbrielPin is the record a current Umbriel build leaves where setup builds it (AerynOS, Void): UMBRIEL_COMMIT and
// UMBRIEL_PORTAL_COMMIT of sdata/lib/user-providers.sh, "umbriel:portal".
func umbrielPin(repo string) string {
	data, _ := os.ReadFile(filepath.Join(repo, "sdata", "lib", "user-providers.sh"))
	pins := map[string]string{}
	for _, l := range strings.Split(string(data), "\n") {
		if k, v, ok := strings.Cut(l, `="`); ok && (k == "UMBRIEL_COMMIT" || k == "UMBRIEL_PORTAL_COMMIT") {
			pins[k] = strings.TrimSuffix(v, `"`)
		}
	}
	if pins["UMBRIEL_COMMIT"] == "" || pins["UMBRIEL_PORTAL_COMMIT"] == "" {
		return ""
	}
	return pins["UMBRIEL_COMMIT"] + ":" + pins["UMBRIEL_PORTAL_COMMIT"]
}

func isELF(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	magic := make([]byte, 4)
	n, _ := f.Read(magic)
	return n == 4 && string(magic) == "\x7fELF"
}

func anyFile(dirs []string, name string) bool {
	for _, d := range dirs {
		if isFile(filepath.Join(d, name)) {
			return true
		}
	}
	return false
}

func (c *checker) qtTheming(s *step) {
	plugin := anyFile(pluginDirs("platformthemes"), "KDEPlasmaPlatformTheme6.so")
	if !plugin {
		s.fail("plasma-integration not installed (Qt apps will have broken colors)")
		switch c.e.OS {
		case "arch":
			s.hint("Run: sudo pacman -S plasma-integration")
		case "fedora":
			s.hint("Run: sudo dnf install plasma-integration")
		case "debian", "ubuntu":
			s.hint("Run: sudo apt install plasma-integration")
		case "void":
			s.hint("Run: ./setup install (repairs the managed Void provider)")
		case "aerynos":
			s.hint("Run: sudo moss pkg add plasma-integration")
		default:
			s.hint("Install plasma-integration using your package manager")
		}
	} else {
		c.qtPlatformTheme(s)
	}
	if !anyFile(pluginDirs("styles"), "darkly6.so") {
		s.fail("Darkly Qt style not installed (Qt apps won't have Material You style)")
		switch c.e.OS {
		case "arch":
			s.hint("Run: yay -S darkly-bin")
		case "void", "aerynos":
			s.hint("Run: ./setup install (repairs the pinned Darkly provider)")
		default:
			s.hint("Install darkly from: https://github.com/AlessioC31/darkly")
		}
	} else {
		s.pass("Darkly Qt style OK")
	}
	if plugin {
		if lookPath("keditfiletype") != "" || lookPath("keditfiletype6") != "" {
			s.pass("kde-cli-tools OK")
		} else {
			s.fail("kde-cli-tools not installed (Dolphin 'Open With' dialog won't work)")
			switch c.e.OS {
			case "arch":
				s.hint("Run: sudo pacman -S kde-cli-tools")
			case "fedora":
				s.hint("Run: sudo dnf install kde-cli-tools")
			case "debian", "ubuntu":
				s.hint("Run: sudo apt install kde-cli-tools")
			case "opensuse":
				s.hint("Run: sudo zypper install kde-cli-tools6")
			case "void":
				s.hint("Run: sudo xbps-install -S kde-cli-tools")
			case "aerynos":
				s.hint("Run: sudo moss pkg add kde-cli-tools")
			default:
				s.hint("Install kde-cli-tools using your package manager")
			}
		}
	}
}

// --- 20, 21, 22 ---------------------------------------------------------------

var conflictingShellPackages = []string{"cachyos-niri-noctalia", "noctalia-shell", "noctalia-qs", "noctalia-qs-git",
	"dms-shell", "dms-shell-git", "caelestia-shell", "caelestia-shell-git", "bms-shell-bin"}

// --- 23 -----------------------------------------------------------------------

var (
	legacyMallocLine = regexp.MustCompile(`(?m)^[[:space:]]*MALLOC_ARENA_MAX=2[[:space:]]*$|^[[:space:]]*MALLOC_MMAP_THRESHOLD_=131072[[:space:]]*$`)
)

func (c *checker) environment(s *step) {
	c.legacyAllocatorEnvironment(s)
	profiles := 0
	// bash and zsh carry the iNiR environment block (terminal colours, prompt)
	for _, shellName := range []string{"bash", "zsh"} {
		path := filepath.Join(c.e.Home, "."+shellName+"rc")
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			s.fail("Could not read shell profile: " + err.Error())
			continue
		}
		if slices.Contains(strings.Split(string(data), "\n"), "# iNiR environment") || nixManaged(path) {
			continue
		}
		profiles++
		s.mend("Shell profile missing iNiR environment: "+path, "Added iNiR environment to "+path, func() error {
			return repairShellProfile(path, shellName, data)
		})
	}
	if profiles == 0 {
		s.pass("Shell environment variables OK")
	}
}

// --- 24, 25 -------------------------------------------------------------------

func (c *checker) graphics(s *step) {
	if c.e.OS != "void" {
		name := c.e.OS
		if name == "" {
			name = "this distro"
		}
		s.pass("Graphics preflight not required for " + name)
		return
	}
	probe := filepath.Join(c.e.ConfDir, "scripts", "check-void-graphics.sh")
	if !isFile(probe) {
		probe = filepath.Join(c.e.RepoRoot, "scripts", "check-void-graphics.sh")
	}
	if !isFile(probe) {
		s.fail("Void graphics preflight helper is missing")
		return
	}
	out, code := run(60*time.Second, "bash", probe)
	first, rest, _ := strings.Cut(strings.TrimRight(out, "\n"), "\n")
	if code == 0 {
		s.pass(first)
		return
	}
	s.fail(first)
	if rest != "" {
		s.hint(rest)
	}
}

// --- helpers --------------------------------------------------------------------

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func globAny(pattern string) bool {
	m, _ := filepath.Glob(pattern)
	return len(m) > 0
}

func matchGlob(pattern, name string) bool {
	ok, _ := filepath.Match(pattern, name)
	return ok
}
