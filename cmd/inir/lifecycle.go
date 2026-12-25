package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/snowarch/inir-cli/internal/doctor"
	"github.com/snowarch/inir-cli/internal/session"
	"github.com/snowarch/inir-cli/internal/shell"
	"golang.org/x/sys/unix"
)

type lifecycleOptions struct {
	dir               string
	foreground, quiet bool
	debug             bool
}

func parseLifecycle(action string, args []string) (lifecycleOptions, bool) {
	o := lifecycleOptions{foreground: action == "run"}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-c", "--config":
			if i+1 >= len(args) || args[i+1] == "" {
				return o, false
			}
			i++
			o.dir = args[i]
		case "--foreground", "--daemon":
			if action != "run" {
				return o, false
			}
			o.foreground = args[i] == "--foreground"
		case "--debug":
			if action != "run" {
				return o, false
			}
			o.debug = true
		case "-q", "--quiet":
			if action != "restart" {
				return o, false
			}
			o.quiet = true
		default:
			return o, false
		}
	}
	if o.debug {
		o.foreground = true
	}
	return o, true
}

// Debug logging uses the same session ownership and environment as every
// other native launch. It never delegates a failed stop or launch to Bash.
func runDebugLogs(args []string) int {
	opts, ok := parseLifecycle("run", append([]string{"--debug"}, args...))
	if !ok {
		fmt.Fprintln(os.Stderr, "usage: inir logs --debug [-c DIR]")
		return 2
	}
	var stopArgs []string
	if opts.dir != "" {
		stopArgs = []string{"-c", opts.dir}
	}
	if code, _ := runLifecycle("stop", stopArgs); code != 0 {
		return code
	}
	fmt.Fprintln(os.Stderr, "Starting foreground debug logging. Ctrl+C stops it; 'inir restart' resumes the shell.")
	code, _ := runLifecycle("run", append(stopArgs, "--debug"))
	return code
}

// Repair uses the same Doctor, session ownership and log reader as the
// individual native commands. A failed repair must not restart the shell.
func runRepair(args []string) int {
	opts, ok := parseLifecycle("repair", args)
	if !ok {
		fmt.Fprintln(os.Stderr, "usage: inir repair [-c DIR]")
		return 2
	}
	env := doctor.NewEnv()
	desktop := session.Resolve(session.NewEnv(os.Environ()), session.NewSystemd(env.RuntimeHome))
	named := opts.dir
	if named == "" {
		named = env.Getenv("INIR_RUNTIME_DIR")
	}
	dir, err := lifecycleDir(named, session.ShellDisplay(desktop), shell.ConfigDirs())
	if err != nil {
		fmt.Fprintln(os.Stderr, "inir repair:", err)
		return 1
	}
	// All three operations must address the same payload, including explicit
	// -c paths. Do not let the log reader fall back to another live instance.
	if err := os.Setenv("INIR_RUNTIME_DIR", dir); err != nil {
		fmt.Fprintln(os.Stderr, "inir repair:", err)
		return 1
	}
	if st, err := os.Stat(filepath.Join(dir, "setup")); err == nil && st.Mode().IsRegular() && st.Mode()&0111 != 0 {
		if err := os.Setenv("INIR_SETUP_DIR", dir); err != nil {
			fmt.Fprintln(os.Stderr, "inir repair:", err)
			return 1
		}
	}
	fmt.Println("\n== running doctor ==")
	if code, _ := runDoctor(nil); code != 0 {
		return code
	}
	if session.ShellDisplay(desktop) == "" {
		fmt.Println("\n== no graphical session ==")
		fmt.Println("doctor finished, but restart was skipped because there is no live display.")
		return 0
	}
	fmt.Println("\n== restarting shell ==")
	if code, _ := runLifecycle("restart", []string{"-c", dir}); code != 0 {
		return code
	}
	fmt.Println("repair restart finished\n\n== recent logs ==")
	if code := runLogs(nil); code != 0 {
		return code
	}
	fmt.Println("\n== filtered errors ==")
	return runLogs([]string{"--issues"})
}

// Explicit payloads always win. Otherwise prefer an instance on this display,
// not merely a live instance somewhere in the user's runtime directory.
func lifecycleDir(named, display string, dirs []string) (string, error) {
	if named != "" {
		return sessionDir(named, "", dirs)
	}
	for _, d := range dirs {
		if real, ok := shell.Installed(d); ok && len(shell.DisplayInstances(filepath.Join(real, "shell.qml"), display)) > 0 {
			return real, nil
		}
	}
	return sessionDir("", "", dirs)
}

func sameDisplay(e session.Env, sd *session.Systemd) bool {
	manager := session.Env(sd.Environment())
	return session.ShellDisplay(e) != "" && session.ShellDisplay(e) == session.ShellDisplay(manager)
}

func serviceWanted(props map[string]string) bool {
	for _, unit := range strings.Fields(props["WantedBy"]) {
		switch unit {
		case "niri.service", "umbriel.service", "hyprland-session.target":
			return true
		}
	}
	return false
}

func runLifecycle(action string, args []string) (int, bool) {
	o, ok := parseLifecycle(action, args)
	if !ok {
		fmt.Fprintf(os.Stderr, "inir %s: unexpected arguments: %s\nUsage: inir help %s\n", action, strings.Join(args, " "), action)
		return 1, true
	}
	return runLifecycleOptions(action, o)
}

func runLifecycleOptions(action string, o lifecycleOptions) (int, bool) {
	e := session.NewEnv(os.Environ())
	run := e.Get("XDG_RUNTIME_DIR")
	if run == "" {
		run = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	sd := session.NewSystemd(run)
	e = session.Resolve(e, sd)
	display := session.ShellDisplay(e)
	fail := func(err error) (int, bool) { fmt.Fprintln(os.Stderr, "inir "+action+":", err); return 1, true }
	if display == "" && (action == "stop" || action == "kill") {
		// A rollback from a TTY, with the desktop down, has nothing to stop.
		named := o.dir
		if named == "" {
			named = e.Get("INIR_RUNTIME_DIR")
		}
		if dir, err := lifecycleDir(named, "", shell.ConfigDirs()); err == nil && len(shell.Instances(filepath.Join(dir, "shell.qml"))) == 0 {
			return 0, true
		}
	}
	if display == "" {
		return fail(errors.New("no Wayland session (or Jay privileged socket); use inir service for administrative control"))
	}
	e["WAYLAND_DISPLAY"] = display
	var ru *session.Runit
	if !sd.Usable() {
		if st, err := os.Stat(filepath.Join(run, "systemd/private")); err == nil && st.Mode()&os.ModeSocket != 0 {
			return fail(errors.New("systemd user manager is not responding"))
		}
		cfg := e.Get("XDG_CONFIG_HOME")
		if cfg == "" {
			cfg = filepath.Join(e.Get("HOME"), ".config")
		}
		r := session.Runit{Dir: filepath.Join(cfg, "service/inir"), Launcher: doctor.NewEnv().ServiceUnit().Launcher}
		if r.Installed() == nil {
			ru = &r
		}
	}
	if action == "run" {
		if err := syncLaunchPackage(e); err != nil {
			return fail(err)
		}
	}
	named := o.dir
	if named == "" {
		named = e.Get("INIR_RUNTIME_DIR")
	}
	dir, err := lifecycleDir(named, display, shell.ConfigDirs())
	if err != nil {
		return fail(err)
	}
	// Serialize start/stop/restart only for this payload and Wayland session.
	key := sha256.Sum256([]byte(dir + "\x00" + display))
	locks := filepath.Join(run, "inir")
	if err := os.MkdirAll(locks, 0700); err != nil {
		return fail(err)
	}
	lock, err := os.OpenFile(filepath.Join(locks, fmt.Sprintf("lifecycle-%x.lock", key[:12])), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fail(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fail(errors.New("another lifecycle operation is in progress"))
	}
	path := filepath.Join(dir, "shell.qml")
	instances := func() []int { return shell.DisplayInstances(path, display) }
	running := instances()
	stopping := action == "stop" || action == "kill"
	if ru != nil {
		handled, err := runRunitLifecycle(*ru, e, o, action, dir, display, running)
		if err != nil {
			return fail(err)
		}
		if handled {
			return 0, true
		}
	}
	if sd.Usable() && !sameDisplay(e, sd) {
		// A stale manager environment is not permission to signal the
		// supervised PID directly.
		if sd.Environment() == nil || slices.Contains(running, sd.MainPID("inir.service")) {
			return fail(errors.New("cannot establish service session ownership"))
		}
	}
	if sd.Usable() && sameDisplay(e, sd) {
		if err := session.MatchManagerSession(e, sd); err != nil {
			return fail(err)
		}
		props := sd.Show("inir.service", "LoadState", "ActiveState", "MainPID", "WantedBy")
		if props == nil {
			return fail(errors.New("cannot inspect iNiR service"))
		}
		pid, _ := strconv.Atoi(props["MainPID"])
		owns := pid > 0 && slices.Contains(running, pid)
		// The service starts its installed payload, not an arbitrary -c path.
		manager := session.Env(sd.Environment())
		defaults := shell.ConfigDirs()
		if e.Get("INIR_RUNTIME_DIR") != "" && len(defaults) > 0 {
			defaults = defaults[1:]
		}
		installed, _ := sessionDir("", manager.Get("INIR_RUNTIME_DIR"), defaults)
		managed := owns || (dir == installed && (serviceWanted(props) || props["ActiveState"] == "active" || session.Compositor(e) == "jay"))
		// An inactive service does not prohibit an explicit foreground run.
		if o.foreground && pid == 0 && props["ActiveState"] != "active" {
			managed = false
		}
		if managed {
			if pid > 0 && !owns {
				return fail(errors.New("service owns a different or not yet indexed shell; refusing to change it"))
			}
			if o.foreground && !stopping {
				return fail(errors.New("iNiR is supervised; stop it before a manual foreground run"))
			}
			if stopping {
				if pid > 0 || props["ActiveState"] == "active" || props["ActiveState"] == "activating" {
					if err := sd.Control(90*time.Second, "stop", "inir.service"); err != nil {
						return fail(err)
					}
				}
				if err := shell.StopDisplay(path, display); err != nil {
					return fail(err)
				}
				if err := waitLifecycle(func() bool { return len(instances()) == 0 }); err != nil {
					return fail(err)
				}
				return 0, true
			}
			if len(running) > 0 && action != "restart" {
				fmt.Fprintln(os.Stderr, "iNiR is already running. Use 'inir restart' to restart.")
				return 0, true
			}
			if _, err := doctor.NewEnv().SyncServiceUnit(sd); err != nil {
				return fail(err)
			}
			if len(running) > 0 && !owns {
				// Restart can adopt the exact manually started shell; the
				// service must not compete for the tray watcher.
				if err := shell.StopDisplay(path, display); err != nil {
					return fail(err)
				}
				if err := waitLifecycle(func() bool { return len(instances()) == 0 }); err != nil {
					return fail(err)
				}
			}

			_ = sd.Control(10*time.Second, "reset-failed", "inir.service")
			verb := "start"
			if action == "restart" {
				verb = "restart"
			}
			if err := sd.StartService(verb); err != nil {
				return fail(err)
			}
			pid = sd.MainPID("inir.service")
			if err := waitLifecycle(func() bool {
				return pid > 0 && slices.Contains(instances(), pid) && shell.RunningOnDisplay(dir, display)
			}); err != nil {
				return fail(err)
			}
			if !o.quiet {
				fmt.Println("iNiR service running")
			}
			return 0, true
		}
	}
	if stopping {
		if err := shell.StopDisplay(path, display); err != nil {
			return fail(err)
		}
		if err := waitLifecycle(func() bool { return len(instances()) == 0 }); err != nil {
			return fail(err)
		}
		return 0, true
	} else if action != "restart" && len(running) > 0 {
		fmt.Fprintln(os.Stderr, "iNiR is already running. Use 'inir restart' to restart.")
		return 0, true
	}
	data := e.Get("XDG_DATA_HOME")
	if data == "" {
		data = filepath.Join(e.Get("HOME"), ".local/share")
	}
	qs := shell.LaunchRuntime(data, func(n string) string { p, _ := exec.LookPath(n); return p })
	if qs == "" {
		return fail(errors.New("qs not found"))
	}
	if code, err := os.ReadFile(filepath.Join(dir, "VERSION")); err == nil {
		if words := strings.Fields(string(code)); len(words) > 0 {
			if installed := doctor.NewEnv().Version().Field("version"); installed != "" && installed != words[0] {
				fmt.Fprintf(os.Stderr, "WARNING: code version (%s) differs from installed version (%s); run inir update\n", words[0], installed)
			}
		}
	}
	if err := prepareLaunch(e, qs, dir, run, e.Get("INIR_BASH_LAUNCHER"), sd); err != nil {
		return fail(err)
	}
	if o.debug {
		e["QS_DEBUG"] = "1"
		e["QT_LOGGING_RULES"] = ""
	}
	if action == "restart" {
		if err := shell.StopDisplay(path, display); err != nil {
			return fail(err)
		}
		if err := waitLifecycle(func() bool { return len(instances()) == 0 }); err != nil {
			return fail(err)
		}
	}
	bin := shellExecBin(qs, run)
	if o.foreground {
		return fail(syscall.Exec(bin, []string{bin, "-n", "-p", dir}, e.List()))
	}
	cmd := exec.Command(bin, "-n", "-d", "-p", dir)
	cmd.Env = e.List()
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if o.quiet {
		cmd.Stdout = os.Stderr
	}
	if err := cmd.Run(); err != nil {
		return fail(err)
	}
	if err := waitLifecycle(func() bool { return shell.RunningOnDisplay(dir, display) }); err != nil {
		return fail(err)
	}
	if !o.quiet {
		fmt.Println("iNiR running")
	}
	return 0, true
}

func waitLifecycle(ready func() bool) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		if ready() {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("timed out waiting for the selected shell")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Compare the actual supervisor login, never the caller's default payload or
// a similarly named Wayland socket in another runtime directory.
func runitSameSession(e, manager session.Env) bool {
	runtime := func(env session.Env) string {
		if path := env.Get("XDG_RUNTIME_DIR"); path != "" {
			return filepath.Clean(path)
		}
		return fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	if runtime(e) != runtime(manager) || session.ShellDisplay(e) == "" || session.ShellDisplay(e) != session.ShellDisplay(manager) || session.Compositor(e) == "" || session.Compositor(e) != session.Compositor(manager) {
		return false
	}
	for _, key := range []string{"NIRI_SOCKET", "UMBRIEL_SOCKET", "HYPRLAND_INSTANCE_SIGNATURE"} {
		if e.Get(key) != "" && manager.Get(key) != "" && e.Get(key) != manager.Get(key) {
			return false
		}
	}
	return true
}

func runRunitLifecycle(r session.Runit, e session.Env, o lifecycleOptions, action, dir, display string, running []int) (bool, error) {
	pid, err := r.MainPID()
	if err != nil {
		return true, fmt.Errorf("cannot establish runit service identity: %w", err)
	}
	owns := pid > 0 && slices.Contains(running, pid)
	stopping := action == "stop" || action == "kill"
	manager, err := r.Environment()
	if err != nil && !(owns && stopping) {
		return true, err
	}
	installed, _ := sessionDir("", manager.Get("INIR_RUNTIME_DIR"), shell.ConfigDirsFrom(manager.Get))
	same := runitSameSession(e, manager)
	managed := owns || (same && dir == installed)
	// The actual child may still belong to an older display after Turnstile
	// changes its envdir. Do not start a competing copy on that display.
	if pid > 0 && !owns {
		childEnv, childErr := shell.Environ(pid)
		if managed || (dir == installed && (childErr != nil || runitSameSession(e, session.NewEnv(childEnv)))) {
			return true, errors.New("runit owns a different or not yet indexed shell; refusing to change it")
		}
	}
	if !managed {
		return false, nil
	}
	if o.foreground && !stopping {
		if pid == 0 {
			return false, nil
		}
		return true, errors.New("iNiR is supervised; stop it before a manual foreground run")
	}
	path := filepath.Join(dir, "shell.qml")
	instances := func() []int { return shell.DisplayInstances(path, display) }
	if stopping {
		if current, err := r.MainPID(); err != nil || current != pid {
			return true, errors.New("runit child changed during stop")
		}
		if owns {
			if !slices.Contains(instances(), pid) {
				return true, errors.New("runit child changed during stop")
			}
			if _, err := r.Control("stop"); err != nil {
				return true, err
			}
		}
		if err := shell.StopDisplay(path, display); err != nil {
			return true, err
		}
		return true, waitLifecycle(func() bool { return len(instances()) == 0 })
	}
	if !same || dir != installed {
		return true, errors.New("runit supervisor would start another payload or graphical session")
	}
	if err := session.Probe(e); err != nil {
		return true, err
	}
	if len(running) > 0 && action != "restart" {
		if !o.quiet {
			fmt.Fprintln(os.Stderr, "iNiR is already running. Use 'inir restart' to restart.")
		}
		return true, nil
	}
	if len(running) > 0 && !owns {
		if err := shell.StopDisplay(path, display); err != nil {
			return true, err
		}
		if err := waitLifecycle(func() bool { return len(instances()) == 0 }); err != nil {
			return true, err
		}
	}
	verb := "start"
	if action == "restart" {
		verb = "restart"
	}
	if _, err := r.Control(verb); err != nil {
		return true, err
	}
	err = waitLifecycle(func() bool {
		child, err := r.MainPID()
		return err == nil && child > 0 && slices.Contains(instances(), child) && shell.RunningOnDisplay(dir, display)
	})
	if err != nil {
		return true, err
	}
	if !o.quiet {
		fmt.Println("iNiR runit service running")
	}
	return true, nil
}
