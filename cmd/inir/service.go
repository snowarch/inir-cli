package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/snowarch/inir-cli/internal/doctor"
	"github.com/snowarch/inir-cli/internal/session"
	"github.com/snowarch/inir-cli/internal/shell"
)

// Systemd service installation, wiring and control use the same native unit
// owner as Doctor. The non-systemd tiers use their native sv controller.
func runService(args []string) (int, bool) {
	action := "status"
	if len(args) != 0 {
		action, args = args[0], args[1:]
	}
	switch action {
	case "install", "enable", "disable", "start", "restart", "stop", "uninstall", "remove":
		if len(args) != 0 {
			fmt.Fprintln(os.Stderr, "inir service:", action, "does not accept arguments")
			return 2, true
		}
	case "status", "logs":
	default:
		return 0, false
	}
	e := doctor.NewEnv()
	sd := session.NewSystemd(e.RuntimeHome)
	fail := func(err error) (int, bool) {
		fmt.Fprintln(os.Stderr, "inir service:", err)
		return 1, true
	}
	if !sd.Usable() {
		if st, err := os.Stat(filepath.Join(e.RuntimeHome, "systemd/private")); err == nil && st.Mode()&os.ModeSocket != 0 {
			return fail(fmt.Errorf("systemd user manager is not responding"))
		}
		return runRunitService(e, action, args)
	}
	if action == "status" || action == "logs" {
		name, argv := "systemctl", []string{"--user", "status", "inir.service"}
		if action == "logs" {
			name, argv = "journalctl", []string{"--user-unit", "inir.service"}
		}
		var env []string
		if action == "logs" && len(args) > 0 && args[0] == "--full" {
			props := sd.Show("inir.service", "MainPID", "ActiveState")
			pid, parseErr := strconv.Atoi(props["MainPID"])
			if parseErr != nil || pid < 0 || (pid == 0 && props["ActiveState"] != "inactive" && props["ActiveState"] != "failed") {
				return fail(fmt.Errorf("cannot establish inir.service instance identity"))
			}
			var err error
			name, argv, env, err = fullServiceLog(pid, append([]string{e.RuntimeDir}, shell.ConfigDirs()...), e.DataHome)
			if err != nil {
				return fail(err)
			}
			args = args[1:]
		}
		cmd := exec.Command(name, append(argv, args...)...)
		cmd.Env = env
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return ee.ExitCode(), true
			}
			return fail(err)
		}
		return 0, true
	}
	if action == "uninstall" || action == "remove" {
		changed, err := sd.RemoveService(e.ServiceUnit())
		if err != nil {
			return fail(err)
		}
		if changed {
			fmt.Println("Uninstalled inir.service (personal drop-ins preserved)")
		} else {
			fmt.Println("inir.service was not installed")
		}
		return 0, true
	}
	if action == "disable" {
		changed, err := sd.DisableService(e.ServiceUnit().UserDir)
		if err != nil {
			return fail(err)
		}
		if changed {
			fmt.Println("Disabled inir.service (removed user compositor wiring)")
		} else {
			fmt.Println("inir.service stopped; no user compositor wiring to remove")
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

// Use the supervised process, not a qs on PATH or a different display's shell.
// When stopped, preserve the historical log lookup, provided another live
// instance of the payload cannot shadow the last log.
func fullServiceLog(pid int, dirs []string, dataHome string) (string, []string, []string, error) {
	if pid <= 0 {
		for _, dir := range dirs {
			if dir == "" {
				continue
			}
			real, ok := shell.Installed(dir)
			if !ok {
				continue
			}
			if len(shell.Instances(filepath.Join(real, "shell.qml"))) != 0 {
				return "", nil, nil, fmt.Errorf("another shell is running; use inir service logs for supervisor status")
			}
			name := shell.LaunchRuntime(dataHome, func(n string) string { p, _ := exec.LookPath(n); return p })
			if name == "" {
				return "", nil, nil, fmt.Errorf("qs not found")
			}
			return name, []string{"log", "--path", real, "--rules", "*=true"}, nil, nil
		}
		return "", nil, nil, fmt.Errorf("installed shell not found; use inir service logs for supervisor status")
	}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		real, ok := shell.Installed(dir)
		if !ok || !slices.Contains(shell.Instances(filepath.Join(real, "shell.qml")), pid) {
			continue
		}
		name, ok := shell.Exe(strconv.Itoa(pid))
		if !ok {
			break
		}
		env, err := shell.Environ(pid)
		if err != nil {
			return "", nil, nil, err
		}
		return name, []string{"log", "--pid", strconv.Itoa(pid), "--rules", "*=true"}, env, nil
	}
	return "", nil, nil, fmt.Errorf("cannot identify the shell instance owned by inir.service (PID %d)", pid)
}

// Setup selects and installs the supervisor; the CLI owns service operations.
func runRunitService(e *doctor.Env, action string, args []string) (int, bool) {
	r := session.Runit{Dir: filepath.Join(e.ConfigHome, "service", "inir"), Launcher: e.ServiceUnit().Launcher}
	fail := func(err error) (int, bool) { fmt.Fprintln(os.Stderr, "inir service:", err); return 1, true }
	if action == "logs" && len(args) > 0 && args[0] == "--full" {
		pid, err := r.MainPID()
		if err != nil {
			return fail(err)
		}
		name, argv, env, err := fullServiceLog(pid, append([]string{e.RuntimeDir}, shell.ConfigDirs()...), e.DataHome)
		if err != nil {
			return fail(err)
		}
		cmd := exec.Command(name, append(argv, args[1:]...)...)
		cmd.Env = env
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return ee.ExitCode(), true
			}
			return fail(err)
		}
		return 0, true
	}
	if len(args) != 0 {
		return fail(fmt.Errorf("unsupported runit service arguments: %v", args))
	}
	switch action {
	case "install":
		if err := r.Installed(); err != nil {
			return fail(err)
		}
		fmt.Println("Runit service already installed at", r.Dir)
	case "uninstall", "remove":
		archive, err := r.Remove()
		if err != nil {
			return fail(err)
		}
		if archive == "" {
			fmt.Println("Runit service was not installed")
		} else {
			fmt.Println("Removed runit service; files preserved at", archive)
		}
	case "enable", "disable":
		if err := r.SetEnabled(action == "enable"); err != nil {
			return fail(err)
		}
		if action == "enable" {
			fmt.Println("Enabled runit service")
		} else {
			fmt.Println("Disabled runit service")
		}
	case "status", "logs":
		status, err := r.Status()
		if err != nil {
			return fail(err)
		}
		fmt.Println(status)
	case "start", "stop", "restart":
		status, err := r.Control(action)
		if err != nil {
			return fail(err)
		}
		fmt.Println(status)
	}
	return 0, true
}
