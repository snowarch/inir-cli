package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/snowarch/inir-cli/internal/session"
	"github.com/snowarch/inir-cli/internal/shell"
)

// windows are the shell's own windows that run beside it as qs processes of their own, by the word that opens each.
var windows = map[string]string{
	"settings-window":        "settings.qml",
	"waffle-settings-window": "settings.qml", // its old name
	"welcome":                "welcome.qml",
	"kill-dialog":            "killDialog.qml", // services/ConflictKiller.qml
}

// serviceEnv describes inir.service's own process; a window of the shell is not the service.
var serviceEnv = []string{"NOTIFY_SOCKET", "INVOCATION_ID", "JOURNAL_STREAM", "MANAGERPID", "SYSTEMD_EXEC_PID",
	"WATCHDOG_PID", "WATCHDOG_USEC"}

// runWindow opens one of the shell's windows (settings-window --toggle closes it when open) on the running shell's
// own runtime and environment: the launcher set that environment up when it started the shell (GPU policy, Qt
// paths, allocator, logging rules), so the window gets it with no work here. A window starts alone at most once at
// a time, with a session-local lock and launch reservation that survives exec.
// Unsupported flags and windows without a running shell retain the bootstrap fallback.
func runWindow(word string, args []string) (int, bool) {
	entry := windows[word]
	toggle, config := false, ""
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--toggle" && entry == "settings.qml":
			toggle = true
		case (a == "-c" || a == "--config") && word != "kill-dialog" && i+1 < len(args):
			config = args[i+1]
			i++
		default:
			return 0, false
		}
	}
	dir, pid, ok := windowShell(config)
	if !ok {
		return 0, false
	}
	exe, ok := shell.Exe(fmt.Sprint(pid))
	if !ok {
		return 0, false
	}
	env, err := shell.Environ(pid)
	if err != nil {
		return 0, false
	}
	qml := filepath.Join(dir, entry)
	if _, err := os.Stat(qml); err != nil {
		fmt.Fprintf(os.Stderr, "Could not find %s in %s\n", entry, dir)
		return 1, true
	}

	owner := session.NewEnv(env)
	display := session.ShellDisplay(owner)
	run := owner.Get("XDG_RUNTIME_DIR")
	if run == "" {
		run = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	if display == "" || !slices.Contains(shell.DisplayInstances(filepath.Join(dir, "shell.qml"), display), pid) {
		fmt.Fprintln(os.Stderr, "Cannot verify the owning shell instance")
		return 1, true
	}
	lock, err := windowLock(run, qml, display)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			fmt.Fprintf(os.Stderr, "%s launch already in progress\n", entry)
			return 0, true
		}
		fmt.Fprintln(os.Stderr, "Cannot lock window:", err)
		return 1, true
	}
	defer lock.Close()
	if open := shell.DisplayInstances(qml, display); len(open) > 0 {
		if !toggle {
			if id := os.Getenv("QS_SETTINGS_HUB_ITEM"); entry == "settings.qml" && id != "" {
				if len(open) != 1 {
					fmt.Fprintln(os.Stderr, "Multiple Settings windows; cannot route Hub item")
					return 1, true
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, exe, "ipc", "--pid", fmt.Sprint(open[0]), "call", "settingsWindow", "openHubItem", id)
				cmd.Env = env
				cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
				if err := cmd.Run(); err != nil {
					fmt.Fprintf(os.Stderr, "Could not open Hub item in Settings: %v\n", err)
					return 1, true
				}
			}
			return 0, true
		}
		for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
			if err := shell.SignalDisplay(qml, display, open, sig); err != nil {
				fmt.Fprintln(os.Stderr, "Cannot close window:", err)
				return 1, true
			}
			for poll := 0; poll < 60; poll++ {
				current := shell.DisplayInstances(qml, display)
				if !slices.ContainsFunc(open, func(pid int) bool { return slices.Contains(current, pid) }) {
					return 0, true
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
		fmt.Fprintf(os.Stderr, "Timed out waiting for %s to stop\n", entry)
		return 1, true
	}

	keep := env[:0]
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(serviceEnv, name) && !strings.HasPrefix(name, "QS_SETTINGS_") {
			keep = append(keep, kv)
		}
	}
	// The page, section and Hub item a caller asks Settings to open on.
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "QS_SETTINGS_") {
			keep = append(keep, kv)
		}
	}
	// A reservation survives exec without retaining a Go process for the life
	// of the window. Between exec and QML's runtime registration, a duplicate
	// request sees the same live PID/start time instead of creating another.
	pending, err := windowPending(lock)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Cannot inspect window launch:", err)
		return 1, true
	}
	if pending {
		fmt.Fprintf(os.Stderr, "%s launch already in progress\n", entry)
		return 0, true
	}
	if err := reserveWindow(lock, os.Getpid()); err != nil {
		fmt.Fprintln(os.Stderr, "Cannot reserve window:", err)
		return 1, true
	}
	bin := shellExecBin(exe, run)
	if err := syscall.Exec(bin, []string{bin, "-n", "-p", qml}, keep); err != nil {
		_ = lock.Truncate(0)
		fmt.Fprintf(os.Stderr, "inir %s: %v\n", word, err)
		return 1, true
	}
	return 0, true
}

// procStart uses the kernel process start time, not only a PID that can be
// reused. The comm field can contain spaces and parentheses.
func procStart(pid int) (string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", err
	}
	at := strings.LastIndex(string(data), ") ")
	if at < 0 {
		return "", fmt.Errorf("invalid process stat")
	}
	fields := strings.Fields(string(data[at+2:]))
	if len(fields) < 20 {
		return "", fmt.Errorf("incomplete process stat")
	}
	if fields[0] == "Z" || fields[0] == "X" {
		return "", os.ErrNotExist
	}
	return fields[19], nil
}

func windowPending(lock *os.File) (bool, error) {
	if _, err := lock.Seek(0, 0); err != nil {
		return false, err
	}
	data, err := io.ReadAll(io.LimitReader(lock, 128))
	if err != nil {
		return false, err
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return false, nil
	}
	if len(fields) != 2 {
		return false, fmt.Errorf("invalid window reservation")
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		return false, fmt.Errorf("invalid reserved PID")
	}
	start, err := procStart(pid)
	if os.IsNotExist(err) {
		return false, nil
	}
	return start == fields[1], err
}

func reserveWindow(lock *os.File, pid int) error {
	start, err := procStart(pid)
	if err != nil {
		return err
	}
	if err = lock.Truncate(0); err != nil {
		return err
	}
	if _, err = lock.Seek(0, 0); err != nil {
		return err
	}
	_, err = fmt.Fprintf(lock, "%d %s\n", pid, start)
	return err
}

func windowLock(run, path, display string) (*os.File, error) {
	key := sha256.Sum256([]byte(path + "\x00" + display))
	dir := filepath.Join(run, "inir")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("window-%x.lock", key[:12])), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

// windowShell is the shell a window belongs to and the pid of its running instance: the one -c or INIR_RUNTIME_DIR
// names, else the launcher's own shell (a shell's buttons call its scripts/inir), else the first installed one that
// runs.
func windowShell(config string) (string, int, bool) {
	ctx := session.NewEnv(shellIPCEnv())
	display := session.ShellDisplay(ctx)
	if display == "" {
		return "", 0, false
	}
	var dirs []string
	if config == "" {
		config = os.Getenv("INIR_RUNTIME_DIR")
	}
	if config != "" {
		abs, err := filepath.Abs(config)
		if err != nil {
			return "", 0, false
		}
		dirs = []string{abs}
	} else {
		if l := os.Getenv("INIR_BASH_LAUNCHER"); l != "" {
			dirs = append(dirs, filepath.Dir(filepath.Dir(l)))
		}
		dirs = append(dirs, shell.ConfigDirs()...)
	}
	for _, d := range dirs {
		real, ok := shell.Installed(d)
		if !ok {
			continue
		}
		if pids := shell.DisplayInstances(filepath.Join(real, "shell.qml"), display); len(pids) == 1 {
			return real, pids[0], true
		}
	}
	return "", 0, false
}
