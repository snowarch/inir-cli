package main

import (
	"bytes"
	"context"
	"fmt"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/snowarch/inir-cli/internal/session"
)

type clipboardOptions struct {
	primary, screen bool
	mime            string
	text            []string
}

func parseClipboard(args []string) (clipboardOptions, error) {
	o := clipboardOptions{}
	for len(args) > 0 {
		a := args[0]
		args = args[1:]
		switch {
		case a == "--primary":
			o.primary = true
		case a == "--screen":
			o.screen = true
		case a == "--type":
			if len(args) == 0 || args[0] == "" {
				return o, fmt.Errorf("missing clipboard MIME type")
			}
			o.mime = args[0]
			args = args[1:]
		case strings.HasPrefix(a, "--type="):
			o.mime = strings.TrimPrefix(a, "--type=")
		case a == "--":
			o.text = args
			args = nil
		default:
			o.text = append([]string{a}, args...)
			args = nil
		}
	}
	if o.screen && (len(o.text) > 0 || o.mime != "" && o.mime != "image/png") {
		return o, fmt.Errorf("screen capture accepts only PNG data")
	}
	if o.screen {
		o.mime = "image/png"
	}
	return o, nil
}

func clipboardMIME(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte{137, 80, 78, 71, 13, 10, 26, 10}):
		return "image/png"
	case bytes.HasPrefix(b, []byte{255, 216, 255}):
		return "image/jpeg"
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "image/webp"
	case bytes.HasPrefix(b, []byte("GIF8")):
		return "image/gif"
	}
	return ""
}

// Copying a screen is a single operation: a failed capture must not replace
// the user's selection with an empty image or invalid PNG header. The same clipboard
// owner is used for text, edited screenshots and the overlay.
func runClipboard(args []string) int {
	fail := func(err error) int { fmt.Fprintln(os.Stderr, "inir clipboard:", err); return 1 }
	o, err := parseClipboard(args)
	if err != nil {
		return fail(err)
	}
	e := session.NewEnv(os.Environ())
	run := e.Get("XDG_RUNTIME_DIR")
	if run == "" {
		run = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	display := e.Get("WAYLAND_DISPLAY")
	if display == "" {
		return fail(fmt.Errorf("missing Wayland display"))
	}
	socket := display
	if !filepath.IsAbs(socket) {
		socket = filepath.Join(run, socket)
	}
	if st, err := os.Stat(socket); err != nil || st.Mode()&os.ModeSocket == 0 {
		return fail(fmt.Errorf("Wayland socket unavailable: %s", socket))
	}
	e["XDG_RUNTIME_DIR"] = run
	e.Unset("WAYLAND_SOCKET")
	bin, err := exec.LookPath("wl-copy")
	if err != nil {
		return fail(err)
	}
	dir := filepath.Join(run, "inir-clipboard")
	if err = os.MkdirAll(dir, 0700); err != nil {
		return fail(err)
	}
	f, err := os.CreateTemp(dir, "copy.*")
	if err != nil {
		return fail(err)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if o.screen {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(ctx, "grim", "-")
		cmd.Env = e.List()
		cmd.Stdout = f
		cmd.Stderr = os.Stderr
		err = cmd.Run()
		cancel()
		if err != nil {
			return fail(fmt.Errorf("screen capture: %w", err))
		}
	} else if len(o.text) > 0 {
		_, err = io.WriteString(f, strings.Join(o.text, " "))
	} else {
		_, err = io.Copy(f, os.Stdin)
	}
	if err != nil {
		return fail(err)
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return fail(err)
	}
	var head [12]byte
	n, err := io.ReadFull(f, head[:])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return fail(err)
	}
	sniffed := clipboardMIME(head[:n])
	if o.screen && sniffed != "image/png" {
		return fail(fmt.Errorf("capture did not return a PNG"))
	}
	if o.screen {
		if _, err = f.Seek(0, io.SeekStart); err != nil {
			return fail(err)
		}
		if _, err = png.DecodeConfig(f); err != nil {
			return fail(fmt.Errorf("invalid captured PNG: %w", err))
		}
	}
	if o.mime == "" {
		o.mime = sniffed
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return fail(err)
	}
	argv := []string{}
	if o.primary {
		argv = append(argv, "--primary")
	}
	if o.mime != "" {
		argv = append(argv, "--type", o.mime)
	}
	// A foreground owner in its own transient service survives shell restarts.
	// Explicit session variables prevent a nested shell from copying to the
	// manager's other Wayland display.
	if session.NewSystemd(run).Usable() {
		unit := fmt.Sprintf("inir-clipboard-owner-%d-%d", os.Getpid(), time.Now().UnixNano())
		cmdArgs := []string{"--user", "--quiet", "--unit=" + unit, "--collect", "--service-type=exec", "--property=StandardInput=file:" + f.Name(), "--setenv=WAYLAND_DISPLAY=" + display, "--setenv=XDG_RUNTIME_DIR=" + run, "--property=UnsetEnvironment=WAYLAND_SOCKET", bin, "--foreground"}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "systemd-run", append(cmdArgs, argv...)...)
		cmd.Env = e.List()
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err = cmd.Run(); err != nil {
			return fail(fmt.Errorf("clipboard owner: %w", err))
		}
		return 0
	}
	if st, err := os.Stat(filepath.Join(run, "systemd", "private")); err == nil && st.Mode()&os.ModeSocket != 0 {
		return fail(fmt.Errorf("systemd user manager is unavailable"))
	}
	// Runit/Turnstile has no user systemd manager. wl-copy's normal daemon is
	// the selection owner, exactly as on the compatibility path.
	cmd := exec.Command(bin, argv...)
	cmd.Env = e.List()
	cmd.Stdin = f
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err = cmd.Run(); err != nil {
		return fail(err)
	}
	return 0
}
