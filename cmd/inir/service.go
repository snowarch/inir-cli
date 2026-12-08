package main

import (
	"fmt"
	"os"
	"os/exec"
	"time"

	"github.com/snowarch/inir-cli/internal/doctor"
	"github.com/snowarch/inir-cli/internal/session"
)

// Systemd service installation, wiring and control use the same native unit
// owner as Doctor. Runit and legacy removal/full-log adapters remain separate.
func runService(args []string) (int, bool) {
	action := "status"
	if len(args) != 0 {
		action, args = args[0], args[1:]
	}
	switch action {
	case "install", "enable", "start", "restart", "stop":
		if len(args) != 0 {
			return 0, false
		}
	case "status", "logs":
		if action == "logs" && len(args) > 0 && args[0] == "--full" {
			return 0, false
		}
	default:
		return 0, false
	}
	e := doctor.NewEnv()
	sd := session.NewSystemd(e.RuntimeHome)
	if !sd.Usable() {
		return 0, false // runit
	}
	fail := func(err error) (int, bool) {
		fmt.Fprintln(os.Stderr, "inir service:", err)
		return 1, true
	}
	if action == "status" || action == "logs" {
		name, argv := "systemctl", []string{"--user", "status", "inir.service"}
		if action == "logs" {
			name, argv = "journalctl", []string{"--user-unit", "inir.service"}
		}
		cmd := exec.Command(name, append(argv, args...)...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return ee.ExitCode(), true
			}
			return fail(err)
		}
		return 0, true
	}
	if action == "stop" {
		if err := sd.Control(90*time.Second, "stop", "inir.service"); err != nil {
			return fail(err)
		}
		return 0, true
	}
	// Only the explicitly requested install operation can remove a mask;
	// automatic start, restart, enable and Doctor never override that intent.
	if action == "install" && e.ServiceUnit().Mode != "package-managed" {
		props := sd.Show("inir.service", "LoadState", "UnitFileState")
		if props["LoadState"] == "masked" || props["UnitFileState"] == "masked" || props["UnitFileState"] == "masked-runtime" {
			if err := sd.Control(20*time.Second, "unmask", "inir.service"); err != nil {
				return fail(err)
			}
			if err := sd.Control(20*time.Second, "unmask", "--runtime", "inir.service"); err != nil {
				return fail(err)
			}
		}
	}
	path, err := e.SyncServiceUnit(sd)
	if err != nil {
		return fail(err)
	}
	switch action {
	case "install":
		fmt.Println(path)
	case "enable":
		if err := e.EnableService(sd, path); err != nil {
			return fail(err)
		}
		fmt.Println("Enabled inir.service (compositor wiring)")
	case "start", "restart":
		if err := sd.StartService(action); err != nil {
			return fail(err)
		}
	}
	return 0, true
}
