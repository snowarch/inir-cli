package prebuilt

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/snowarch/inir-cli/internal/buildinfo"
	"github.com/snowarch/inir-cli/internal/events"
)

var versionNumber = regexp.MustCompile("^[0-9]+[.][0-9]+[.][0-9]+$")

func cliVersion(ctx context.Context, file string) (string, error) {
	child, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(child, file, "cli", "version").Output()
	fields := strings.Fields(string(out))
	if err != nil || len(fields) < 2 || fields[0] != "inir-cli" {
		return "", fmt.Errorf("CLI candidate does not run: %s", file)
	}
	version, _, _ := strings.Cut(fields[1], "-")
	if !versionNumber.MatchString(version) {
		return "", fmt.Errorf("CLI candidate has no version")
	}
	return version, nil
}

func InstallCLI(ctx context.Context, pinsFile, dest, releases string) error {
	pins, before, err := ReadManifest(pinsFile)
	if err != nil {
		return err
	}
	if !versionNumber.MatchString(pins.CLI.Version) || !filepath.IsAbs(dest) {
		return fmt.Errorf("invalid CLI pin or destination")
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return fmt.Errorf("no pinned CLI for %s", runtime.GOARCH)
	}
	target := filepath.Join(dest, "inir")
	if have, err := cliVersion(ctx, target); err == nil && buildinfo.Newer(have, pins.CLI.Version) {
		return nil
	}
	if releases == "" {
		releases = "https://github.com/snowarch/inir-cli/releases/download/v" + pins.CLI.Version
	} else {
		// INIR_CLI_RELEASES explicitly selects a release directory, including
		// local development candidates. Preserve the published bootstrap
		// contract: that directory's checksum list identifies its artifacts.
		// Default official releases remain bound to the base's checksum pin.
		pins.CLI.Sha256 = nil
	}
	if filepath.IsAbs(releases) {
		releases = (&url.URL{Scheme: "file", Path: releases}).String()
	}
	name := "inir_linux_" + runtime.GOARCH + ".tar.gz"
	want := pins.CLI.Sha256[runtime.GOARCH]
	if want == "" {
		// Historical bases predate CLI checksum pins. Their release checksum
		// list remains the bootstrap contract; a modern pin is never replaced.
		raw, err := url.JoinPath(releases, "checksums.txt")
		if err != nil {
			return err
		}
		body, _, err := openURL(ctx, raw)
		if err != nil {
			return err
		}
		data, err := io.ReadAll(io.LimitReader(body, 1024*1024+1))
		body.Close()
		if err != nil || len(data) > 1024*1024 {
			return fmt.Errorf("invalid release checksum list")
		}
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name {
				if want != "" {
					return fmt.Errorf("duplicate release checksum")
				}
				want = fields[0]
			}
		}
	}
	if !checksum.MatchString(want) {
		return fmt.Errorf("no verified CLI checksum for %s", runtime.GOARCH)
	}
	raw, err := url.JoinPath(releases, name)
	if err != nil {
		return err
	}
	ctx = context.WithValue(events.WithMeter(ctx), partKey{}, "the inir command")
	_, err = InstallFile(ctx, FileOptions{URL: raw, SHA256: want, Target: target, Member: "inir", Mode: 0755,
		Marker: filepath.Join(dest, ".inir-cli"), Identity: pins.CLI.Version + ":" + want, ReplaceLink: true, AllowUnmarked: true,
		Verify: func(candidate string) error {
			version, err := cliVersion(ctx, candidate)
			if err != nil {
				return err
			}
			if version != pins.CLI.Version {
				return fmt.Errorf("CLI candidate version %s differs from pin %s", version, pins.CLI.Version)
			}
			return samePins(pinsFile, before)
		}})
	return err
}
