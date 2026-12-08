package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/snowarch/inir-cli/internal/prebuilt"
)

func runRuntimeAddon(args []string) int {
	if len(args) == 1 && args[0] == "--probe" {
		fmt.Println("runtime-addon-v1")
		return 0
	}
	if len(args) != 3 || args[0] != "install" {
		fmt.Fprintln(os.Stderr, "runtime-addon: expected install PINFILE PART")
		return 2
	}
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		data = filepath.Join(os.Getenv("HOME"), ".local", "share")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 16*time.Minute)
	defer cancel()
	_, err := prebuilt.InstallAddon(ctx, prebuilt.Options{
		Pins: args[1], DataHome: data, From: os.Getenv("INIR_PREBUILT_FROM"), Store: os.Getenv("INIR_PREBUILT_STORE"),
		Disabled: os.Getenv("INIR_PREBUILT") != "" && os.Getenv("INIR_PREBUILT") != "1", Out: os.Stdout,
	}, args[2])
	if err != nil {
		fmt.Fprintln(os.Stderr, "runtime-addon:", err)
		if errors.Is(err, prebuilt.ErrDownload) {
			return 25
		}
		return 1
	}
	return 0
}
