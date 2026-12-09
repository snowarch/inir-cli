package prebuilt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func Command(ctx context.Context, args []string, out, errOut io.Writer) int {
	if len(args) == 1 && args[0] == "--probe" {
		fmt.Fprintln(out, "runtime-bundle-v1")
		return 0
	}
	if len(args) < 2 {
		fmt.Fprintln(errOut, "runtime-bundle: expected ACTION PINFILE [LINKS_FILE]")
		return 2
	}
	data, config := os.Getenv("XDG_DATA_HOME"), os.Getenv("DOTS_CORE_CONFDIR")
	if data == "" {
		data = filepath.Join(os.Getenv("HOME"), ".local/share")
	}
	if config == "" {
		config = os.Getenv("XDG_CONFIG_HOME")
		if config == "" {
			config = filepath.Join(os.Getenv("HOME"), ".config")
		}
		config = filepath.Join(config, "inir")
	}
	o := Options{Pins: args[1], DataHome: data, Config: filepath.Join(config, "config.json"), Want: os.Getenv("INIR_PREBUILT_WANT"),
		From: os.Getenv("INIR_PREBUILT_FROM"), Store: os.Getenv("INIR_PREBUILT_STORE"), Disabled: os.Getenv("INIR_PREBUILT") != "" && os.Getenv("INIR_PREBUILT") != "1", Out: out}
	var err error
	switch {
	case len(args) == 3 && args[0] == "cli":
		if os.Getenv("INIR_FETCH_CLI") != "" && os.Getenv("INIR_FETCH_CLI") != "1" {
			return 0
		}
		err = InstallCLI(ctx, args[1], args[2], os.Getenv("INIR_CLI_RELEASES"))
	case len(args) == 2 && args[0] == "fetch":
		err = Fetch(ctx, o)
	case len(args) == 2 && args[0] == "activate":
		err = Activate(ctx, o)
	case len(args) == 2 && args[0] == "parts":
		var pins Manifest
		pins, _, err = ReadManifest(o.Pins)
		if err == nil {
			var parts []Selection
			parts, err = Selected(o, pins)
			if err == nil {
				for _, part := range parts {
					fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", part.Name, part.Dest, part.Version, part.File, part.Sha256, part.Repo, part.With)
				}
			}
		}
	case len(args) == 2 && args[0] == "links":
		var lines []string
		lines, err = Links(o)
		if err == nil {
			for _, line := range lines {
				fmt.Fprintln(out, line)
			}
		}
	case len(args) == 2 && args[0] == "behind":
		var lines []string
		lines, err = Behind(o)
		if err == nil {
			for _, line := range lines {
				fmt.Fprintln(out, line)
			}
		}
	case len(args) == 3 && (args[0] == "restore-links" || args[0] == "validate-links"):
		err = RestoreLinks(ctx, o, args[2], args[0] == "validate-links")
	default:
		fmt.Fprintln(errOut, "runtime-bundle: invalid action or arguments")
		return 2
	}
	if err != nil {
		fmt.Fprintln(errOut, "runtime-bundle:", err)
		if errors.Is(err, ErrDownload) {
			return 25
		}
		return 1
	}
	return 0
}
