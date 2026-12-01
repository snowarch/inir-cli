package doctor

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/snowarch/inir-cli/internal/shell"
)

// wallpaperPrograms draw a wallpaper of their own over or under the shell's.
var wallpaperPrograms = []string{"swaybg", "swww-daemon", "hyprpaper", "wpaperd", "mpvpaper", "wbg", "glpaper", "oguri",
	"linux-wallpaperengine", "variety"}

func (c *checker) wallpapers(s *step) {
	if c.e.RuntimeDir == "" && c.repoRoot() == "" {
		c.runtimeOr(s, "Wallpaper health")
		return
	}
	cfg := c.config()
	found := len(s.lines)
	c.emptyPictures(s)
	c.lostPictures(s, cfg)
	c.otherWallpapers(s, cfg)
	c.daemon(s, cfg)
	if len(s.lines) == found {
		s.pass("Wallpapers healthy")
	}
	c.wallpaperChoices(s, cfg)
}

func (c *checker) pictures() string {
	dir := filepath.Join(c.e.Home, "Pictures")
	if lookPath("xdg-user-dir") != "" {
		if out, code := stdout(5*time.Second, "xdg-user-dir", "PICTURES"); code == 0 {
			dir = strings.TrimRight(out, "\n")
		}
	}
	return filepath.Join(dir, "Wallpapers")
}

func (c *checker) bundledWallpaper(name string) string {
	for _, root := range []string{c.e.RuntimeDir, c.repoRoot()} {
		if f := filepath.Join(root, "assets", "wallpapers", name); root != "" && isFile(f) && nonEmpty(f) {
			return f
		}
	}
	return ""
}

func (c *checker) emptyPictures(s *step) {
	var empty []string
	for _, f := range images(c.pictures()) {
		if !nonEmpty(f) {
			empty = append(empty, f)
		}
	}
	if len(empty) == 0 {
		return
	}
	s.mend(fmt.Sprintf("%d empty picture(s) in %s", len(empty), c.pictures()),
		fmt.Sprintf("Restored or removed %d empty picture(s)", len(empty)), func() error {
			for _, f := range empty {
				if from := c.bundledWallpaper(filepath.Base(f)); from != "" {
					data, err := os.ReadFile(from)
					if err != nil {
						return err
					}
					if err := replaceFile(f, data); err != nil {
						return err
					}
				} else if err := os.Remove(f); err != nil {
					return err
				}
			}
			return nil
		})
}

func localFile(path string) string {
	path = strings.TrimPrefix(path, "file://")
	if !strings.HasPrefix(path, "/") {
		return ""
	}
	return path
}

func (c *checker) firstPicture() string {
	for _, f := range images(c.pictures()) {
		if nonEmpty(f) {
			return f
		}
	}
	return c.fallbackWallpaper()
}

// lostPictures are the configured files that are gone: the main one becomes the first picture there is, a screen's or
// a family's own gives way to the main one.
func (c *checker) lostPictures(s *step, cfg map[string]any) {
	gone := func(path string) bool { f := localFile(path); return f != "" && !isFile(f) }
	if main := digString(cfg, "background.wallpaperPath"); gone(main) {
		next := c.firstPicture()
		if next == "" {
			s.fail("The wallpaper file is gone: " + main)
			s.hint("Choose another one: inir wallpaperSelector open")
		} else {
			s.mend("The wallpaper file is gone: "+main, "Set the wallpaper to "+next, func() error { return c.setWallpaper(next) })
		}
	}
	for _, key := range []string{"waffles.background.wallpaperPath", "waffles.background.backdrop.wallpaperPath", "background.backdrop.wallpaperPath"} {
		if path := digString(cfg, key); gone(path) {
			s.mend("A wallpaper file is gone: "+path, "It follows the main wallpaper again", func() error {
				return c.setConfig(func(m map[string]any) { put(m, strings.Split(key, "."), "") })
			})
		}
	}
	screens, _ := dig(cfg, "background.wallpapersByMonitor").([]any)
	for _, screen := range screens {
		path, name := digString(screen, "path"), digString(screen, "monitor")
		if !gone(path) {
			continue
		}
		s.mend(fmt.Sprintf("The wallpaper file of %s is gone: %s", name, path), name+" follows the main wallpaper again", func() error {
			return c.setConfig(func(m map[string]any) {
				all, _ := dig(m, "background.wallpapersByMonitor").([]any)
				var kept []any
				for _, v := range all {
					if digString(v, "path") != path || digString(v, "monitor") != name {
						kept = append(kept, v)
					}
				}
				put(m, []string{"background", "wallpapersByMonitor"}, kept)
			})
		})
	}
}

// setWallpaper goes through the shell, so colours follow; without one it is written for the next start.
func (c *checker) setWallpaper(path string) error {
	if c.shellRunning() {
		if _, code := c.ipc("wallpaperSelector", "set", path); code == 0 {
			return nil
		}
	}
	return c.setConfig(func(m map[string]any) {
		put(m, []string{"background", "wallpaperPath"}, path)
		put(m, []string{"background", "thumbnailPath"}, "")
	})
}

func (c *checker) shellRunning() bool {
	if c.e.RuntimeDir == "" {
		return false
	}
	real, ok := shell.Installed(c.e.RuntimeDir)
	return ok && shell.Running(real)
}

func (c *checker) ipc(args ...string) (string, int) {
	self, err := os.Executable()
	if err != nil {
		return "", 1
	}
	return stdout(5*time.Second, self, args...)
}

// backgroundOff is the person turning the shell's desktop off to use another program's.
func backgroundOff(cfg map[string]any) bool {
	panels, ok := dig(cfg, "enabledPanels").([]any)
	if !ok {
		return false
	}
	for _, p := range panels {
		if name, _ := p.(string); strings.HasSuffix(name, "Background") {
			return false
		}
	}
	return true
}

func (c *checker) otherWallpapers(s *step, cfg map[string]any) {
	if backgroundOff(cfg) {
		return
	}
	others := c.running(wallpaperPrograms...)
	if len(others) == 0 {
		return
	}
	names := strings.Join(namesOf(others), ", ")
	s.mend("Another program draws the wallpaper and hides yours: "+names,
		"Stopped "+names+" and its start at login (a copy of each file it changed is beside it)",
		func() error { return c.retire(others) })
}

var awwwShows = regexp.MustCompile(`(?m)^(?:\S*: )?([^:\s]+): \d+x\d+, .*currently displaying: (?:image: )?(.*)$`)

// daemon is awww, which draws the still pictures: one that does not answer, or shows another picture than the shell
// asked for, is stopped, and the shell starts a new one and paints again.
func (c *checker) daemon(s *step, cfg map[string]any) {
	provider := digString(cfg, "background.backend.provider")
	if (provider != "" && provider != "awww") || backgroundOff(cfg) || lookPath("awww") == "" || !c.shellRunning() {
		return
	}
	var daemons []process
	for _, p := range c.running("awww-daemon") {
		if !contains(p.args, "-n") && !contains(p.args, "--namespace") && sameDisplay(p.pid, c.e.Getenv("WAYLAND_DISPLAY")) {
			daemons = append(daemons, p)
		}
	}
	if len(daemons) == 0 {
		return
	}
	restart := func() error {
		for _, d := range daemons {
			syscall.Kill(d.pid, syscall.SIGKILL)
		}
		answers, wrong := false, ""
		if waitFor(20*time.Second, func() bool {
			answers, wrong = c.painted(cfg)
			return answers && wrong == ""
		}) {
			return nil
		}
		if !answers {
			return errors.New("awww did not start again: inir restart")
		}
		return errors.New(wrong + ": inir restart")
	}
	answers, wrong := c.painted(cfg)
	if !answers {
		s.mend("The wallpaper daemon (awww) does not answer", "Restarted the wallpaper daemon", restart)
		return
	}
	if len(daemons) > 1 {
		s.mend(fmt.Sprintf("%d wallpaper daemons (awww) run at once", len(daemons)), "Restarted the wallpaper daemon", restart)
		return
	}
	if wrong != "" {
		s.mend(wrong, "Painted the wallpaper again", restart)
	}
}

// painted is whether awww answers, and the screen that shows another picture than the shell asked for.
func (c *checker) painted(cfg map[string]any) (answers bool, wrong string) {
	out, code := stdout(3*time.Second, "awww", "query")
	if code != 0 {
		return false, ""
	}
	if fill := digString(cfg, "background.fillMode"); fill != "" && fill != "fill" || digBool(cfg, "background.backdrop.hideWallpaper", false) {
		return true, ""
	}
	wants := c.shownWallpapers()
	for _, m := range awwwShows.FindAllStringSubmatch(out, -1) {
		if want := wants[m[1]]; want != "" && isStill(want) && m[2] != want && !c.madeByShell(m[2]) {
			return true, fmt.Sprintf("%s shows %s instead of %s", m[1], m[2], want)
		}
	}
	return true, ""
}

func (c *checker) shownWallpapers() map[string]string {
	var status struct {
		Shown map[string]string `json:"shown"`
	}
	if out, code := c.ipc("wallpaperSelector", "status"); code == 0 {
		json.Unmarshal([]byte(out), &status)
	}
	return status.Shown
}

func isStill(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg", ".png", ".webp":
		return true
	}
	return false
}

// madeByShell is a still of something else (a video's frame, a copy with a plain name) in the shell's own folders.
func (c *checker) madeByShell(path string) bool {
	for _, d := range []string{c.e.CacheHome, c.e.StateHome} {
		if strings.HasPrefix(path, d+"/") {
			return true
		}
	}
	return false
}

func sameDisplay(pid int, display string) bool {
	env, err := shell.Environ(pid)
	return err == nil && (display == "" || contains(env, "WAYLAND_DISPLAY="+display))
}

// wallpaperChoices are the settings that make a pick look like it did nothing; they stay, and are named.
func (c *checker) wallpaperChoices(s *step, cfg map[string]any) {
	live := isLive(digString(cfg, "background.wallpaperPath"))
	if backgroundOff(cfg) {
		s.info("The desktop background is off in Settings: the shell draws no wallpaper")
		return
	}
	if digString(cfg, "background.backend.provider") == "web" && digString(cfg, "background.backend.web.source") != "" {
		s.info("A web page is the wallpaper; choosing a picture replaces it")
	}
	if digBool(cfg, "background.backdrop.hideWallpaper", false) {
		s.info("The desktop shows only the backdrop (Settings, Background): a new wallpaper shows through its blur")
	}
	if digBool(cfg, "background.multiMonitor.enable", false) {
		s.info("Each screen has its own wallpaper: choosing one changes the screen you choose it for")
	}
	if live && !digBool(cfg, "background.enableAnimation", true) {
		s.info("Live wallpapers are set to stay still (Settings, Background)")
	}
	if live && digBool(cfg, "background.pauseAnimationOnBattery", true) && onBattery() {
		s.info("On battery, live wallpapers stay still (Settings, Background)")
	}
	if file := localFile(digString(cfg, "background.wallpaperPath")); live && isFile(file) && lookPath("ffprobe") != "" {
		if out, code := stdout(10*time.Second, "ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=codec_name", "-of", "csv=p=0", file); code != 0 || strings.TrimSpace(out) == "" {
			s.fail("The live wallpaper cannot be played, its file is damaged: " + file)
			s.hint("Choose another one: inir wallpaperSelector open")
		}
	}
}

func isLive(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".webm", ".mkv", ".avi", ".mov", ".m4v", ".gif":
		return true
	}
	return false
}

func onBattery() bool {
	found, _ := filepath.Glob("/sys/class/power_supply/*/status")
	for _, f := range found {
		if data, err := os.ReadFile(f); err == nil && strings.TrimSpace(string(data)) == "Discharging" {
			if kind, _ := os.ReadFile(filepath.Join(filepath.Dir(f), "scope")); strings.TrimSpace(string(kind)) != "Device" {
				return true
			}
		}
	}
	return false
}
