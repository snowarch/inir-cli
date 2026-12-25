package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/snowarch/inir-cli/internal/look"
	"github.com/snowarch/inir-cli/internal/session"
	"github.com/snowarch/inir-cli/internal/shell"
)

func terminalExecutable(configPath string) (string, error) {
	var cfg struct {
		Apps struct {
			Terminal string `json:"terminal"`
		} `json:"apps"`
	}
	if data, err := os.ReadFile(configPath); err == nil {
		_ = json.Unmarshal(data, &cfg)
	}
	for _, name := range []string{cfg.Apps.Terminal, "kitty", "foot", "ghostty", "alacritty", "wezterm", "konsole", "xterm"} {
		if name != "" {
			if path, err := exec.LookPath(name); err == nil {
				return path, nil
			}
		}
	}
	return "", fmt.Errorf("no terminal emulator found")
}

func runTerminal(args []string) int {
	args, help, ok := browserArgs(args)
	if !ok || help {
		fmt.Fprintln(os.Stderr, "Usage: inir terminal [-c PATH] [args...]")
		if help {
			return 0
		}
		return 2
	}
	bin, err := terminalExecutable(look.ConfigPath())
	if err == nil {
		err = syscall.Exec(bin, append([]string{bin}, args...), os.Environ())
	}
	fmt.Fprintln(os.Stderr, "inir terminal:", err)
	return 1
}

type focusedWindow struct {
	ID    int64  `json:"id"`
	AppID string `json:"app_id"`
}

func captureNiriWindow(env []string) (focusedWindow, error) {
	var win focusedWindow
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "niri", "msg", "-j", "focused-window")
	cmd.Env = env
	data, err := cmd.Output()
	if err == nil {
		err = json.Unmarshal(data, &win)
	}
	return win, err
}

func closeNiriArgs(win focusedWindow) []string {
	id := strconv.FormatInt(win.ID, 10)
	if strings.EqualFold(win.AppID, "spotify") {
		return []string{"msg", "action", "move-window-to-workspace", "--window-id", id, "--focus", "false", "99"}
	}
	return []string{"msg", "action", "close-window", "--id", id}
}

func runCloseWindow(args []string) int {
	opts, ok := parseLifecycle("start", args)
	if !ok {
		fmt.Fprintln(os.Stderr, "Usage: inir close-window [-c PATH]")
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "inir close-window:", err)
		return 1
	}
	env := shellIPCEnv()
	compositor := session.Compositor(session.NewEnv(env))
	var win focusedWindow
	if compositor == "niri" {
		var err error
		win, err = captureNiriWindow(env)
		if err != nil {
			return fail(err)
		}
		if win.ID <= 0 {
			return 0
		}
	}
	if _, pid, running := windowShell(opts.dir); running {
		if qs, found := shell.Exe(strconv.Itoa(pid)); found {
			argv := []string{"ipc", "--pid", strconv.Itoa(pid), "call", "closeConfirm", "trigger"}
			if win.ID > 0 {
				argv = []string{"ipc", "--pid", strconv.Itoa(pid), "call", "closeConfirm", "triggerWindow", strconv.FormatInt(win.ID, 10), win.AppID}
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			cmd := exec.CommandContext(ctx, qs, argv...)
			cmd.Env = env
			err := cmd.Run()
			cancel()
			if err == nil {
				return 0
			}
			if win.ID == 0 {
				return fail(err)
			}
		}
	}
	var bin string
	var argv []string
	switch compositor {
	case "niri":
		bin, argv = "niri", closeNiriArgs(win)
	case "umbriel":
		bin, argv = "umbriel", []string{"msg", "window-close"}
	case "hyprland":
		bin, argv = "hyprctl", []string{"dispatch", "killactive"}
	default:
		return fail(fmt.Errorf("no supported compositor or running shell"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, argv...)
	cmd.Env, cmd.Stdout, cmd.Stderr = env, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fail(err)
	}
	return 0
}
