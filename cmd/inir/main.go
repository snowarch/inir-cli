// Command inir is the iNiR command line. IPC calls to a running shell are made
// here directly; everything else is handed to the shell's bash launcher
// (scripts/inir) until it moves into this binary.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/snowarch/inir-cli/internal/buildinfo"
	"github.com/snowarch/inir-cli/internal/ui"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/snowarch/inir-cli/internal/activity"
	"github.com/snowarch/inir-cli/internal/cli"
	"github.com/snowarch/inir-cli/internal/deps"
	"github.com/snowarch/inir-cli/internal/doctor"
	"github.com/snowarch/inir-cli/internal/hub"
	"github.com/snowarch/inir-cli/internal/installer"
	"github.com/snowarch/inir-cli/internal/ipc"
	"github.com/snowarch/inir-cli/internal/payload"
	"github.com/snowarch/inir-cli/internal/prebuilt"
	"github.com/snowarch/inir-cli/internal/session"
	"github.com/snowarch/inir-cli/internal/shell"
)

func main() {
	args := os.Args[1:]
	// A failed native operation must never run a second implementation.
	defer func() {
		if r := recover(); r != nil {
			ui.Log("inir").Error("native operation crashed", "err", r)
			os.Exit(1)
		}
	}()
	if query, ok := menuOpens(args); ok {
		os.Exit(runMenu(query))
	}
	if path, ok := wantsHelp(args); ok {
		if code, handled := runHelp(path); handled {
			os.Exit(code)
		}
	}
	if len(args) > 0 {
		switch args[0] {
		case "man":
			if len(args) == 1 {
				os.Exit(runMan())
			}
		case "__complete":
			os.Exit(runComplete(args[1:]))
		case "__commands":
			os.Exit(runCommands())
		case "completions":
			os.Exit(runCompletions(args[1:]))
		case "doctor":
			if code, handled := runDoctor(args[1:]); handled {
				os.Exit(code)
			}
		case "channel":
			os.Exit(installer.Channel(args[1:]))
		case "find":
			os.Exit(runFind(strings.Join(args[1:], " ")))
		case "deps":
			os.Exit(runDeps(args[1:]))
		case "hub":
			if code, handled := runHub(args[1:]); handled {
				os.Exit(code)
			}
		case "run":
			if argv, title, ok := activityArgs(args[1:]); ok {
				os.Exit(runActivity(argv, title))
			}
			if code, handled := runSession(args[1:]); handled {
				os.Exit(code)
			}
			if code, handled := runLifecycle("run", args[1:]); handled {
				os.Exit(code)
			}
		case "logs":
			if len(args) > 1 && args[1] == "--debug" {
				os.Exit(runDebugLogs(args[2:]))
			}
		case "start", "stop", "restart", "kill":
			if code, handled := runLifecycle(args[0], args[1:]); handled {
				os.Exit(code)
			}
		case "hook":
			os.Exit(runHook(args[1:]))
		case "__hook":
			os.Exit(activity.Hook(args[1:]))
		case "look":
			os.Exit(runLook(args[1:]))
		case "theme":
			if code, handled := runTheme(args[1:]); handled {
				os.Exit(code)
			}
		case "install":
			if installer.Interactive(args[1:]) {
				os.Exit(installer.Main(args[1:]))
			}
		case "update":
			installer.KeepCLI()
			if installer.Interactive(args[1:]) {
				os.Exit(installer.Update(args[1:]))
			}
		case "setup":
			if len(args) > 1 && args[1] == "install" && installer.Interactive(args[2:]) {
				os.Exit(installer.Main(args[2:]))
			}
			if len(args) > 1 && args[1] == "update" {
				installer.KeepCLI()
				if installer.Interactive(args[2:]) {
					os.Exit(installer.Update(args[2:]))
				}
			}
		case "settings-window", "waffle-settings-window", "welcome", "kill-dialog":
			if code, handled := runWindow(args[0], args[1:]); handled {
				os.Exit(code)
			}
		case "__compositor-install":
			if len(args) != 5 {
				fmt.Fprintln(os.Stderr, "inir compositor: expected kind, defaults, config and take flag")
				os.Exit(2)
			}
			result, err := session.InstallCompositorConfig(args[1], args[2], args[3], args[4] == "take")
			if err != nil {
				fmt.Fprintln(os.Stderr, "inir compositor:", err)
				os.Exit(1)
			}
			fmt.Printf("%s\n%s\n%s\n", result.State, strings.Join(result.Kept, " "), result.Backup)
			os.Exit(0)
		case "__compositor-login":
			if len(args) != 2 {
				os.Exit(2)
			}
			if err := session.CompositorLogin(session.NewEnv(os.Environ()), args[1]); err != nil {
				fmt.Fprintln(os.Stderr, "inir compositor:", err)
				os.Exit(1)
			}
			os.Exit(0)
		case "__compositor-sync":
			if len(args) != 4 {
				fmt.Fprintln(os.Stderr, "inir compositor: expected kind, payload and config")
				os.Exit(2)
			}
			if err := session.SyncCompositor(session.NewEnv(os.Environ()), args[1], args[2], args[3]); err != nil {
				fmt.Fprintln(os.Stderr, "inir compositor:", err)
				os.Exit(1)
			}
			os.Exit(0)
		case "__session-handoff":
			mode := ""
			if len(args) > 2 {
				fmt.Fprintln(os.Stderr, "inir session: expected one supervisor mode")
				os.Exit(2)
			}
			if len(args) == 2 {
				mode = args[1]
			}
			if err := session.Handoff(session.NewEnv(os.Environ()), mode); err != nil {
				fmt.Fprintln(os.Stderr, "inir session:", err)
				os.Exit(1)
			}
			os.Exit(0)
		case "__record", "__record-gsr":
			os.Exit(runRecord(args[1:]))
		case "__recorder-pids", "__recorder-gsr-pids":
			pids := recorderPIDs(session.NewEnv(os.Environ()))
			for _, pid := range pids {
				fmt.Println(pid)
			}
			if len(pids) == 0 {
				os.Exit(1)
			}
			os.Exit(0)
		case "__clipboard-copy":
			os.Exit(runClipboard(args[1:]))
		case "cleanup-orphans":
			if len(args) == 1 {
				os.Exit(runCleanupOrphans())
			}
		case "webengine":
			if len(args) == 1 {
				e := doctor.NewEnv()
				if err := doctor.InstallWebEngine(e, os.Stdout); err != nil {
					fmt.Fprintln(os.Stderr, "inir webengine:", err)
					if errors.Is(err, prebuilt.ErrDownload) {
						os.Exit(25)
					}
					os.Exit(1)
				}
				fmt.Println("Qt WebEngine installed; restarting the selected shell")
				args := []string{}
				if e.RuntimeDir != "" {
					args = []string{"-c", e.RuntimeDir}
				}
				code, handled := runLifecycle("restart", args)
				if !handled {
					fmt.Fprintln(os.Stderr, "WebEngine installed; restart iNiR in its graphical session")
					os.Exit(1)
				}
				os.Exit(code)
			}
		case "service":
			if code, handled := runService(args[1:]); handled {
				os.Exit(code)
			}
		case "ipc":
			// `inir ipc TARGET FUNCTION ARGS` names a target outright, so a command of the same name
			// (settings, hub) does not shadow it; the shell's own calls take this form.
			if dir, targetArgs, ok := ipcArgs(args[1:]); ok {
				if code, handled := callTargetIn(dir, targetArgs); handled {
					os.Exit(code)
				}
			}
		case "cli":
			if len(args) >= 2 && args[1] == "widgets" {
				os.Exit(hub.WidgetCommand(hub.Default(), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "runtime-maintenance" {
				os.Exit(payload.MaintenanceCommand(context.Background(), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "restart-verify" {
				os.Exit(session.RestartVerifyCommand(context.Background(), session.NewEnv(os.Environ()), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "cli-stage" {
				os.Exit(prebuilt.CLIStageCommand(context.Background(), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "version-record" {
				os.Exit(doctor.InstallVersionCommand(args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "snapshot" {
				os.Exit(installer.SnapshotCommand(context.Background(), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "snapshot-restore" {
				os.Exit(installer.SnapshotRestoreCommand(context.Background(), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "launch-environment" {
				os.Exit(session.LaunchEnvironmentCommand(session.NewEnv(os.Environ()), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "update-context" {
				if len(args) == 3 && args[2] == "--probe" {
					fmt.Println("update-context-v1")
					os.Exit(0)
				}
				if len(args) != 3 {
					fmt.Fprintln(os.Stderr, "usage: inir cli update-context PAYLOAD")
					os.Exit(2)
				}
				result, err := doctor.NewEnv().ResolveUpdateContext(args[2])
				if err != nil {
					fmt.Fprintln(os.Stderr, "update context:", err)
					os.Exit(1)
				}
				if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
					fmt.Fprintln(os.Stderr, "update context:", err)
					os.Exit(1)
				}
				os.Exit(0)
			}
			if len(args) >= 2 && args[1] == "runtime-bundle" {
				os.Exit(prebuilt.Command(context.Background(), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "third-party" {
				os.Exit(deps.ExternalCommand(context.Background(), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "dependency-provider" {
				os.Exit(deps.Command(context.Background(), args[2:], os.Stdin, os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "runtime-addon" {
				os.Exit(runRuntimeAddon(args[2:]))
			}
			if len(args) >= 2 && args[1] == "integration" {
				os.Exit(session.IntegrationCommand(context.Background(), session.NewEnv(os.Environ()), args[2:], os.Stdin, os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "runtime-payload" {
				os.Exit(payload.Command(context.Background(), args[2:], os.Stdin, os.Stdout, os.Stderr))
			}
			if len(args) == 2 && args[1] == "version" {
				fmt.Println("inir-cli", buildinfo.String())
				os.Exit(0)
			}
			fmt.Fprintln(os.Stderr, "usage: inir cli version")
			os.Exit(2)
		}
	}
	if code, handled := callIPC(args); handled {
		os.Exit(code)
	}
	delegate(args)
}

// callIPC runs `inir <target> <function> [args]` against a live shell. It only
// takes calls whose target and function the shell declares and whose shell is
// already running; the launcher keeps everything that needs a decision
// (starting the shell, help, errors, flags, special cases).
func callIPC(args []string) (int, bool) {
	if len(args) < 2 || strings.HasPrefix(args[0], "-") || strings.HasPrefix(args[1], "-") {
		return 0, false
	}
	if _, ok := cli.Lookup(args[0]); ok {
		return 0, false
	}
	return callTarget(args)
}

// callTarget makes `TARGET FUNCTION ARGS` an IPC call on the running shell when the shell
// declares both; anything else goes to the launcher.
func callTarget(args []string) (int, bool) {
	return callTargetIn("", args)
}

func ipcArgs(args []string) (string, []string, bool) {
	var dir string
	for len(args) > 0 {
		switch args[0] {
		case "-c", "--config":
			if len(args) < 2 || args[1] == "" {
				return "", nil, false
			}
			dir, args = args[1], args[2:]
		case "--":
			args = args[1:]
			return dir, args, len(args) >= 2 && !strings.HasPrefix(args[0], "-") && !strings.HasPrefix(args[1], "-")
		default:
			return dir, args, len(args) >= 2 && !strings.HasPrefix(args[0], "-") && !strings.HasPrefix(args[1], "-")
		}
	}
	return "", nil, false
}

func callTargetIn(config string, args []string) (int, bool) {
	if len(args) < 2 {
		return 0, false
	}
	dir, pid, ok := windowShell(config)
	if !ok {
		return 0, false
	}
	reg, err := ipc.Load(filepath.Join(dir, "scripts", "lib", "ipc.json"))
	if err != nil {
		return 0, false
	}
	target, ok := reg.Target(args[0])
	if !ok {
		return 0, false
	}
	if _, ok := target.Function(args[1]); !ok {
		return 0, false
	}
	if target.Name == "lock" && args[1] == "prepareSleep" {
		return 0, false
	}
	qs, ok := shell.Exe(fmt.Sprint(pid))
	if !ok {
		return 0, false
	}
	argv := append([]string{"ipc", "--pid", fmt.Sprint(pid), "call", target.Name}, args[1:]...)
	env := shellIPCEnv()
	code := runTargetCommand(func() *exec.Cmd {
		cmd := exec.Command(qs, argv...)
		cmd.Env = env
		return cmd
	}, os.Stdin, os.Stdout, os.Stderr, 500*time.Millisecond)
	return code, true
}

func runTargetCommand(command func() *exec.Cmd, in io.Reader, out, errOut io.Writer, readinessDelay time.Duration) int {
	for attempt := 0; ; attempt++ {
		var stdout, stderr bytes.Buffer
		cmd := command()
		cmd.Stdin, cmd.Stdout, cmd.Stderr = in, &stdout, &stderr
		err := cmd.Run()
		var exit *exec.ExitError
		if attempt == 0 && errors.As(err, &exit) && exit.ExitCode() == 255 && stdout.Len() == 0 {
			message := strings.TrimSpace(stderr.String())
			if message == "Target not found." || message == "Not ready to accept queries yet." {
				time.Sleep(readinessDelay)
				continue
			}
		}
		out.Write(stdout.Bytes())
		errOut.Write(stderr.Bytes())
		if err == nil {
			return 0
		}
		if errors.As(err, &exit) {
			if code := exit.ExitCode(); code >= 0 {
				return code
			}
			if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				return 128 + int(status.Signal())
			}
		}
		fmt.Fprintln(errOut, "inir ipc:", err)
		return 1
	}
}

func runningShell() (string, bool) {
	dir, _, ok := windowShell("")
	return dir, ok
}

// shellCall makes one IPC call on the running shell; false when none runs or
// the call fails.
func shellCall(target string, args ...string) bool {
	_, pid, ok := windowShell("")
	if !ok {
		return false
	}
	qs, ok := shell.Exe(fmt.Sprint(pid))
	if !ok {
		return false
	}
	cmd := exec.Command(qs, append([]string{"ipc", "--pid", fmt.Sprint(pid), "call", target}, args...)...)
	cmd.Env = shellIPCEnv()
	return cmd.Run() == nil
}

func shellIPCEnv() []string {
	e := session.NewEnv(os.Environ())
	run := e.Get("XDG_RUNTIME_DIR")
	if run == "" {
		run = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	e = session.Resolve(e, session.NewSystemd(run))
	if display := session.ShellDisplay(e); display != "" {
		e["WAYLAND_DISPLAY"] = display
	}
	return e.List()
}

// delegate replaces this process with the shell's bash launcher.
func delegate(args []string) {
	launcher, err := bashLauncher()
	if err != nil {
		ui.Log("inir").Error(err)
		os.Exit(1)
	}
	argv := append([]string{launcher}, args...)
	if err := syscall.Exec(launcher, argv, delegatedEnv()); err != nil {
		ui.Log("inir").Error(err)
		os.Exit(1)
	}
}

// delegatedEnv tells scripts/inir (and setup) that the binary already had its
// turn, so they do not hand the command back.
func delegatedEnv() []string {
	return append(os.Environ(), "INIR_CLI_DELEGATED=1")
}

// bashLauncher is the scripts/inir that execed this binary (INIR_BASH_LAUNCHER),
// or the installed shell's.
func bashLauncher() (string, error) {
	if l := os.Getenv("INIR_BASH_LAUNCHER"); l != "" {
		return l, nil
	}
	for _, dir := range shell.ConfigDirs() {
		if real, ok := shell.Installed(dir); ok {
			l := filepath.Join(real, "scripts", "inir")
			if st, err := os.Stat(l); err == nil && st.Mode()&0o111 != 0 {
				return l, nil
			}
		}
	}
	return "", errors.New("no iNiR shell installed (looked for scripts/inir next to shell.qml)")
}
