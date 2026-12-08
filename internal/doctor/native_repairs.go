package doctor

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/snowarch/inir-cli/internal/session"
	"github.com/snowarch/inir-cli/internal/shell"
)

var modularQtEnvironment = regexp.MustCompile(`(?m)^[\t ]*include[\t ]+"config\.d/40-environment\.kdl"[\t ]*(?://[^\n]*)?$`)
var legacyQtPlatform = regexp.MustCompile(`(?m)^([\t ]*QT_QPA_PLATFORMTHEME[\t ]+)"qt6ct"([\t ]*(?://[^\n]*)?)$`)

func (c *checker) qtPlatformTheme(s *step) {
	path := filepath.Join(c.e.ConfigHome, "niri", "config.kdl")
	modular := filepath.Join(c.e.ConfigHome, "niri", "config.d", "40-environment.kdl")
	data, err := os.ReadFile(path)
	if isFile(modular) && (os.IsNotExist(err) || modularQtEnvironment.Match(data)) {
		path = modular
		data, err = os.ReadFile(path)
	}
	if err != nil && !os.IsNotExist(err) {
		s.fail("Could not inspect Qt platform theme: " + err.Error())
		return
	}
	if !legacyQtPlatform.Match(data) {
		s.pass("Qt theming OK (plasma-integration + kde platform)")
		return
	}
	if nixManaged(path) {
		s.fail("QT_QPA_PLATFORMTHEME is qt6ct in a Nix-managed config")
		s.hint("Set the platform theme in the Home Manager configuration")
		return
	}
	s.mend("QT_QPA_PLATFORMTHEME is qt6ct", "Switched QT_QPA_PLATFORMTHEME from qt6ct to kde", func() error {
		current, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(data, current) {
			return fmt.Errorf("%s changed meanwhile", path)
		}
		if err := keepCopy(path); err != nil {
			return err
		}
		return replaceFile(path, legacyQtPlatform.ReplaceAll(current, []byte(`${1}"kde"${2}`)))
	})
}

// Start through the existing launcher, which still owns supervisor selection.
// A successful start command alone does not prove that the shell loaded.
func (c *checker) startMissingShell(target, expectedDisplay string) error {
	e := c.e.compositorEnv()
	if err := session.Probe(e); err != nil {
		return fmt.Errorf("cannot start iNiR: %w", err)
	}
	display := session.ShellDisplay(e)
	if display == "" || display != expectedDisplay {
		return fmt.Errorf("cannot start iNiR: shell display changed or unavailable")
	}
	running := func() bool {
		return shell.RunningOnDisplay(target, display)
	}
	if running() {
		return nil
	}
	launcher := filepath.Join(c.e.BinHome, "inir")
	if !isExec(launcher) {
		return fmt.Errorf("iNiR launcher missing: %s", launcher)
	}
	if out, code := runEnv(30*time.Second, e.List(), launcher, "start", "-c", target); code != 0 {
		return fmt.Errorf("launcher failed (%d): %s", code, strings.TrimSpace(out))
	}
	if !waitFor(10*time.Second, running) {
		return fmt.Errorf("iNiR did not appear on %s", display)
	}
	return nil
}

// The accelerator owns palette generation; Doctor only supplies the inputs.
func (c *checker) generateThemeColors(wallpaper, colorsJSON, colorsSCSS string) error {
	if isFile(colorsJSON) || isFile(colorsSCSS) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(colorsJSON), 0o755); err != nil {
		return err
	}
	args := []string{"material-colors", "--path", wallpaper, "--mode", "dark", "--json-output", colorsJSON}
	templates := filepath.Join(c.e.ConfigHome, "matugen")
	if isFile(filepath.Join(templates, "templates.json")) {
		args = append(args, "--render-templates", templates)
	}
	return c.runThemeRepair(c.accelBin(), args...)
}

func (c *checker) runThemeRepair(name string, args ...string) error {
	e := []string{"HOME=" + c.e.Home, "XDG_CONFIG_HOME=" + c.e.ConfigHome,
		"XDG_DATA_HOME=" + c.e.DataHome, "XDG_STATE_HOME=" + c.e.StateHome,
		"XDG_CACHE_HOME=" + c.e.CacheHome, "DOTS_CORE_CONFDIR=" + c.e.ConfDir}
	if out, code := runEnv(60*time.Second, e, name, args...); code != 0 {
		return fmt.Errorf("%s failed (%d): %s", filepath.Base(name), code, strings.TrimSpace(out))
	}
	return nil
}

var legacyAllocatorKeys = []struct{ name, value string }{
	{"MALLOC_ARENA_MAX", "2"}, {"MALLOC_MMAP_THRESHOLD_", "131072"},
}

var legacyAllocatorComment = regexp.MustCompile(`^(# Quickshell/iNiR memory optimization|# Prevents glibc malloc arenas from retaining freed wallpaper textures\.|# See: scripts/quickshell-env\.sh for details\.)[\t ]*$`)

func (c *checker) legacyAllocatorEnvironment(s *step) {
	path := filepath.Join(c.e.ConfigHome, "environment.d", "quickshell-mem.conf")
	data, err := os.ReadFile(path)
	if err == nil && legacyMallocLine.Match(data) {
		if nixManaged(path) {
			s.fail("Legacy allocator tuning in Nix-managed config: " + path)
		} else {
			s.mend("Legacy allocator tuning in "+path, "Removed legacy allocator tuning from "+path, func() error {
				var kept []string
				for _, line := range strings.Split(string(data), "\n") {
					if !legacyMallocLine.MatchString(line) && !legacyAllocatorComment.MatchString(line) {
						kept = append(kept, line)
					}
				}
				return replaceInspectedUserFile(path, data, []byte(strings.Join(kept, "\n")))
			})
		}
	} else if err != nil && !os.IsNotExist(err) {
		s.fail("Could not inspect allocator config: " + err.Error())
	}
	if c.systemd() {
		env, code := stdout(5*time.Second, "systemctl", "--user", "show-environment")
		if code != 0 {
			s.fail("Could not read the user manager's environment")
		} else {
			for _, key := range legacyAllocatorKeys {
				pair := key.name + "=" + key.value
				if !slices.Contains(lines(env), pair) {
					continue
				}
				s.mend("Legacy user manager environment: "+pair, "Removed "+pair+" from the user manager", func() error {
					current, code := stdout(5*time.Second, "systemctl", "--user", "show-environment")
					if code != 0 {
						return fmt.Errorf("cannot recheck the user manager's environment")
					}
					if slices.Contains(lines(current), pair) {
						return userctl("unset-environment", key.name)
					}
					return nil
				})
			}
		}
	}
	for _, key := range legacyAllocatorKeys {
		if c.e.Getenv(key.name) != key.value {
			continue
		}
		s.mend("Legacy allocator environment: "+key.name, "Cleared inherited "+key.name+" in this Doctor process", func() error {
			if os.Getenv(key.name) == key.value {
				if err := os.Unsetenv(key.name); err != nil {
					return err
				}
			}
			if c.e.resolved.Get(key.name) == key.value {
				delete(c.e.resolved, key.name)
			}
			return nil
		})
	}
}

// Preserve unrelated profile bytes and dotfile-manager links. The installer
// still uses the same marked block contract on older CLI versions.
func repairShellProfile(path, shellName string, data []byte) error {
	if shellName != "bash" && shellName != "zsh" {
		return fmt.Errorf("unsupported shell profile: %s", shellName)
	}
	var kept []string
	for _, line := range strings.Split(string(data), "\n") {
		// Only drop the obsolete source command, not arbitrary comments or
		// commands mentioning the old file.
		trimmed := strings.TrimSpace(line)
		if strings.Contains(trimmed, "iNiR-env.sh") && (strings.HasPrefix(trimmed, "source ") || strings.HasPrefix(trimmed, ". ")) {
			continue
		}
		kept = append(kept, line)
	}
	block := `# iNiR environment
# Terminal colors (Material You from the wallpaper) and the prompt only where someone types: ssh commands, scp and
# scripts that read this file get clean output
case $- in *i*)
  if [ -f ~/.local/state/quickshell/user/generated/terminal/sequences.txt ]; then
    cat ~/.local/state/quickshell/user/generated/terminal/sequences.txt
  fi
  # Starship prompt (fish is wired via config.fish; ` + shellName + ` needs its own init)
  if command -v starship >/dev/null 2>&1; then
    eval "$(starship init ` + shellName + `)"
  fi
  ;;
esac
# end iNiR
`
	content := strings.TrimRight(strings.Join(kept, "\n"), "\n")
	if content != "" {
		content += "\n\n"
	}
	return replaceInspectedUserFile(path, data, []byte(content+block))
}

func replaceInspectedUserFile(path string, before, after []byte) error {
	if nixManaged(path) {
		return fmt.Errorf("%s is Nix-managed", path)
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(real)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("not a regular file: %s", path)
	}
	current, err := os.ReadFile(real)
	if err != nil || !bytes.Equal(current, before) {
		return fmt.Errorf("%s changed meanwhile", path)
	}
	return replaceFile(real, after)
}
