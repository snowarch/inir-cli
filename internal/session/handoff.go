package session

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Handoff is the login-time counterpart of the native service controller.
// The compositor's environment, not that of an old shell, is authoritative.
func Handoff(e Env, mode string) error {
	if mode == "systemd" {
		if _, err := systemctl(10*time.Second, "--user", "import-environment", "XDG_MENU_PREFIX"); err != nil {
			return err
		}
		bin, err := exec.LookPath("kbuildsycoca6")
		if err != nil {
			return err
		}
		return syscall.Exec(bin, []string{bin}, e.List())
	}
	run := runtimeDirOf(e)
	if mode == "" {
		if NewSystemd(run).Usable() {
			return nil
		}
		if st, err := os.Stat(filepath.Join(run, "systemd/private")); err == nil && st.Mode()&os.ModeSocket != 0 {
			return fmt.Errorf("user manager unavailable")
		}
		mode = "runsvdir"
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if exec.CommandContext(ctx, "pgrep", "-x", "turnstiled").Run() == nil {
			mode = "turnstile"
		}
		cancel()
	}
	services := filepath.Join(e.home("XDG_CONFIG_HOME", ".config"), "service")
	if mode == "runsvdir" {
		if !isDir(services) {
			return fmt.Errorf("user service directory missing: %s", services)
		}
		p, err := exec.LookPath("runsvdir")
		if err != nil {
			return err
		}
		return syscall.Exec(p, []string{p, services}, e.List())
	}
	if mode != "turnstile" {
		return fmt.Errorf("unknown session supervisor %q", mode)
	}
	e["PATH"] = filepath.Join(e.Get("HOME"), ".local/bin") + ":" + e.Get("PATH")
	display := e.Get("WAYLAND_DISPLAY")
	if display == "" || e.Get("XDG_RUNTIME_DIR") == "" || e.Get("DBUS_SESSION_BUS_ADDRESS") == "" {
		return fmt.Errorf("incomplete compositor environment")
	}
	if !filepath.IsAbs(display) {
		display = filepath.Join(run, display)
	}
	if st, err := os.Stat(display); err != nil || st.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("Wayland socket unavailable: %s", display)
	}
	keys := []string{"PATH", "WAYLAND_DISPLAY", "DISPLAY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "XDG_CURRENT_DESKTOP", "NIRI_SOCKET", "UMBRIEL_SOCKET", "HYPRLAND_INSTANCE_SIGNATURE", "XDG_MENU_PREFIX"}
	// Explicit empty values clear a previous login's compositor variables.
	for _, key := range keys {
		if !e.Has(key) {
			e[key] = ""
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	cmd := exec.CommandContext(ctx, "turnstile-update-runit-env", keys...)
	cmd.Env = e.List()
	out, err := cmd.CombinedOutput()
	cancel()
	if err != nil {
		return fmt.Errorf("publish session environment: %w: %s", err, strings.TrimSpace(string(out)))
	}
	service := filepath.Join(services, "inir")
	if isDir(service) {
		if _, err := os.Lstat(filepath.Join(service, "down")); os.IsNotExist(err) {
			r := Runit{Dir: service}
			if _, err = r.Control("restart"); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	// The service is outside the PAM seat, so its polkit agent is disabled.
	// No external agent installed is not a failed environment handoff.
	for _, agent := range []string{"/usr/libexec/polkit-gnome-authentication-agent-1", "/usr/lib/polkit-gnome/polkit-gnome-authentication-agent-1"} {
		if st, err := os.Stat(root + agent); err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0111 != 0 {
			return syscall.Exec(root+agent, []string{agent}, e.List())
		}
	}
	return nil
}
