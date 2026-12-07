package session

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func Probe(e Env) error {
	name := Compositor(e)
	var args []string
	switch name {
	case "jay":
		if e.Get("WAYLAND_DISPLAY") == "" {
			return fmt.Errorf("Jay display is missing")
		}
		socket := e.Get("WAYLAND_DISPLAY")
		if !filepath.IsAbs(socket) {
			socket = filepath.Join(runtimeDirOf(e), socket)
		}
		if !isSocket(socket) {
			return fmt.Errorf("Jay display socket is missing")
		}
		args = []string{"jay", "pid"}
	case "hyprland":
		if e.Get("HYPRLAND_INSTANCE_SIGNATURE") == "" {
			return fmt.Errorf("Hyprland instance signature is missing")
		}
		args = []string{"hyprctl", "-j", "monitors"}
	case "umbriel":
		if e.Get("UMBRIEL_SOCKET") == "" {
			if e.Get("WAYLAND_DISPLAY") == "" {
				return fmt.Errorf("Umbriel display is missing")
			}
			e["UMBRIEL_SOCKET"] = filepath.Join(runtimeDirOf(e), "umbriel-"+filepath.Base(e.Get("WAYLAND_DISPLAY"))+".sock")
		}
		if !isSocket(e.Get("UMBRIEL_SOCKET")) {
			return fmt.Errorf("Umbriel IPC socket is missing")
		}
		args = []string{"umbriel", "outputs", "--json"}
	case "niri":
		if !isSocket(e.Get("NIRI_SOCKET")) {
			return fmt.Errorf("Niri IPC socket is missing")
		}
		args = []string{"niri", "msg", "-j", "outputs"}
	default:
		return fmt.Errorf("no supported compositor session detected")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env = e.List()
	out, err := cmd.Output()
	if err != nil {
		return err
	}
	if name == "jay" {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(out))); err == nil && pid > 0 {
			return nil
		}
	} else if name == "niri" {
		var outputs map[string]json.RawMessage
		if json.Unmarshal(out, &outputs) == nil && outputs != nil {
			return nil
		}
	} else {
		var outputs []json.RawMessage
		if json.Unmarshal(out, &outputs) == nil && outputs != nil {
			return nil
		}
	}
	return fmt.Errorf("invalid %s IPC response", name)
}
