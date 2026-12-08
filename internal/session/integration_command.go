package session

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/snowarch/inir-cli/internal/complete"
)

func InstallLauncher(e Env, payload, mode string) (bool, error) {
	changed, err := SyncLauncher(e, payload, mode)
	if err != nil || mode == "package-managed" {
		return changed, err
	}
	bin, err := integrationPath(e, "XDG_BIN_HOME", ".local/bin")
	if err != nil {
		return changed, err
	}
	data, err := integrationPath(e, "XDG_DATA_HOME", ".local/share")
	if err != nil {
		return changed, err
	}
	config, err := integrationPath(e, "XDG_CONFIG_HOME", ".config")
	if err != nil {
		return changed, err
	}
	if _, err := SyncShellPath(e, bin); err != nil {
		return changed, err
	}
	shell := filepath.Base(e["SHELL"])
	if shell == "." {
		shell = "bash"
	}
	if shell == "bash" || shell == "zsh" || shell == "fish" {
		err = complete.InstallAt(shell, data, config, io.Discard)
	}
	return changed, err
}

func IntegrationCommand(ctx context.Context, e Env, args []string, input io.Reader, output, stderr io.Writer) int {
	if len(args) == 1 && args[0] == "--probe" {
		fmt.Fprintln(output, "integration-v1")
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	count := 0
	var err error
	switch {
	case len(args) == 3 && args[0] == "launcher":
		_, err = InstallLauncher(e, args[1], args[2])
		if err == nil {
			fmt.Fprintln(output, filepath.Join(e.home("XDG_BIN_HOME", ".local/bin"), "inir"))
		}
	case len(args) == 2 && args[0] == "desktop-integration":
		count, err = SyncDesktopIntegration(e, args[1])
		if err == nil {
			fmt.Fprintln(output, count)
		}
	case len(args) == 1 && args[0] == "accel-hooks":
		_, err = SyncAccelHooks(e)
	case len(args) == 2 && args[0] == "bundled-fonts":
		_, err = SyncBundledFonts(ctx, e, args[1])
	case len(args) == 1 && args[0] == "legacy-startup":
		count, err = RemoveLegacyNiriStartup(e)
		if err == nil {
			fmt.Fprintln(output, count)
		}
	case len(args) == 2 && args[0] == "shell-path":
		_, err = SyncShellPath(e, args[1])
	case len(args) == 4 && args[0] == "rc-block" && args[1] == "set":
		var body []byte
		body, err = io.ReadAll(io.LimitReader(input, 1024*1024+1))
		if err == nil && len(body) > 1024*1024 {
			err = fmt.Errorf("shell profile block is too large")
		}
		if err == nil {
			_, err = SyncRCBlock("set", args[2], args[3], body)
		}
	case len(args) == 3 && args[0] == "rc-block" && (args[1] == "remove" || args[1] == "prune"):
		_, err = SyncRCBlock(args[1], "", args[2], nil)
	default:
		fmt.Fprintln(stderr, "integration: expected launcher PAYLOAD MODE, desktop-integration PAYLOAD, bundled-fonts PAYLOAD, accel-hooks, legacy-startup, shell-path BIN or rc-block set NAME FILE")
		return 2
	}
	if err != nil {
		fmt.Fprintln(stderr, "integration:", err)
		return 1
	}
	return 0
}
