// Command inir is the iNiR command line. The shell's scripts/inir only finds
// and execs it.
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
	"github.com/snowarch/inir-cli/internal/look"
	"github.com/snowarch/inir-cli/internal/payload"
	"github.com/snowarch/inir-cli/internal/prebuilt"
	"github.com/snowarch/inir-cli/internal/session"
	"github.com/snowarch/inir-cli/internal/shell"
	"github.com/snowarch/inir-cli/internal/updatecheck"
)

func main() {
	args := os.Args[1:]
	switch filepath.Base(os.Args[0]) {
	case "rofi":
		os.Exit(runAniMenu(args))
	case "inir-mpv":
		os.Exit(runAniMpv(args))
	}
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
		case "settings", "open", "path":
			if len(args) > 2 && (args[len(args)-1] == "-h" || args[len(args)-1] == "--help") {
				if _, ok := parseLifecycle("start", args[1:len(args)-1]); ok {
					code, _ := runHelp(nil)
					os.Exit(code)
				}
			}
			if args[0] == "path" {
				os.Exit(runPath(args[1:]))
			}
			os.Exit(runOverlay(args[0], args[1:]))
		case "dev":
			if len(args) > 1 && args[1] == "audit" {
				os.Exit(runDevAudit(args[2:]))
			}
		case "colorpicker":
			os.Exit(runOverlay(args[0], args[1:]))
		case "browser":
			os.Exit(runBrowser(args[1:]))
		case "terminal":
			os.Exit(runTerminal(args[1:]))
		case "close-window":
			os.Exit(runCloseWindow(args[1:]))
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
		case "repair":
			os.Exit(runRepair(args[1:]))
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
			os.Exit(runLogs(args[1:]))
		case "status":
			os.Exit(runStatus(args[1:]))
		case "info":
			os.Exit(runInfo(args[1:]))
		case "bind":
			e := session.Resolve(session.NewEnv(os.Environ()), session.NewSystemd(doctor.NewEnv().RuntimeHome))
			family := "ii"
			if cfg, err := loadConfig(); err == nil {
				if value, ok := cfg.Get("panelFamily"); ok {
					if name, ok := value.(string); ok && name != "" {
						family = name
					}
				}
			}
			os.Exit(session.BindCommand(e, installedRegistry(), family, args[1:], os.Stdout, os.Stderr))
		case "config":
			os.Exit(runConfig(args[1:]))
		case "my-changes":
			os.Exit(runMyChanges(args[1:]))
		case "version":
			os.Exit(runVersion(args[1:]))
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
		case "wallpaper":
			os.Exit(runWallpaper(args[1:]))
		case "install":
			if installer.Interactive(args[1:]) {
				os.Exit(installer.Main(args[1:]))
			}
			runSetup(args, "")
		case "reinstall", "uninstall":
			runSetupCommand(args[0], args[1:])
		case "update":
			installer.KeepCLI()
			os.Exit(installer.Update(args[1:]))
		case "backup":
			os.Exit(installer.Backup(args[1:]))
		case "rollback":
			os.Exit(installer.Rollback(args[1:]))
		case "setup":
			if len(args) > 1 && args[1] == "info" {
				os.Exit(runInfo(args[2:]))
			}
			if len(args) > 1 && args[1] == "config" {
				os.Exit(runConfig(args[2:]))
			}
			if len(args) > 1 && args[1] == "my-changes" {
				os.Exit(runMyChanges(args[2:]))
			}
			if len(args) > 1 && args[1] == "install" && installer.Interactive(args[2:]) {
				os.Exit(installer.Main(args[2:]))
			}
			if len(args) > 1 && args[1] == "update" {
				installer.KeepCLI()
				os.Exit(installer.Update(args[2:]))
			}
			if len(args) > 1 && args[1] == "backup" {
				os.Exit(installer.Backup(args[2:]))
			}
			if len(args) > 1 && args[1] == "rollback" {
				os.Exit(installer.Rollback(args[2:]))
			}
			runSetupCommand("", args[1:])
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
		case "__ai-request":
			os.Exit(runAIRequest())
		case "__compositor-settings":
			if err := session.CompositorSettings(args[1:], os.Stdout, os.Stderr); err != nil {
				fmt.Fprintln(os.Stderr, "inir compositor settings:", err)
				os.Exit(1)
			}
			os.Exit(0)
		case "__private-file":
			os.Exit(runPrivateFile(args[1:]))
		case "__cliphist":
			os.Exit(runClipHistory(args[1:]))
		case "__latency-monitor":
			os.Exit(runLatencyMonitor(args[1:]))
		case "__network-details":
			os.Exit(runNetworkDetails(args[1:]))
		case "__clipboard-copy":
			os.Exit(runClipboard(args[1:]))
		case "__launch-app":
			os.Exit(runLaunchApp(args[1:]))
		case "__exec-at":
			os.Exit(runExecAt(args[1:]))
		case "__parent-bound":
			os.Exit(runParentBound(args[1:]))
		case "__awww":
			os.Exit(runAwwwBackend(args[1:]))
		case "__web-wallpaper-runner":
			os.Exit(runWebWallpaperRunner())
		case "__web-wallpaper-stop":
			os.Exit(runWebWallpaperStop(args[1:]))
		case "__open-directory":
			os.Exit(runOpenDirectory(args[1:]))
		case "__power":
			os.Exit(runPowerAction(args[1:]))
		case "__has-command":
			if len(args) != 2 {
				os.Exit(2)
			}
			if _, err := exec.LookPath(args[1]); err != nil {
				os.Exit(1)
			}
			os.Exit(0)
		case "__easyeffects-eq":
			os.Exit(runEasyEffects(args[1:]))
		case "__window-capture":
			os.Exit(runWindowCapture(args[1:]))
		case "__clipboard-image-store":
			os.Exit(runClipboardImageStore())
		case "__gemini-categorize-wallpaper":
			os.Exit(runGeminiWallpaper(args[1:]))
		case "__gemini-translate":
			os.Exit(runGeminiTranslate(args[1:]))
		case "__ani-run":
			os.Exit(runAni(args[1:]))
		case "__ani-find":
			os.Exit(runAniFind(args[1:]))
		case "__ani-detect":
			os.Exit(runAniDetect())
		case "__anime-cover":
			os.Exit(runAnimeCover(args[1:]))
		case "__ocr":
			os.Exit(runOCR(args[1:]))
		case "__recognize-music":
			os.Exit(runSongRec(args[1:]))
		case "__void-graphics", "__void-release-profile":
			os.Exit(runVoidPreflight(args[0][2:], args[1:]))
		case "__set-avatar":
			os.Exit(runSetAvatar(args[1:]))
		case "__keyring-lookup":
			os.Exit(runKeyringLookup())
		case "__keyring-unlock":
			os.Exit(runKeyringUnlock())
		case "__record-voice":
			os.Exit(runVoiceRecord(args[1:]))
		case "__plugin-entries":
			if err := session.SyncPluginEntries(session.NewEnv(os.Environ()), args[1:]); err != nil {
				fmt.Fprintln(os.Stderr, "inir plugin entries:", err)
				os.Exit(1)
			}
			return
		case "__package-catalog":
			os.Exit(runCatalogQuery(args[1:]))
		case "__package-terminal":
			os.Exit(runCatalogTerminal(args[1:]))
		case "__media-probe":
			os.Exit(runMediaProbe(args[1:]))
		case "__media-browser-key":
			os.Exit(runMediaBrowserKey(args[1:]))
		case "__media-with-cookies":
			os.Exit(runMediaWithCookies(args[1:]))
		case "__xembed-proxy":
			os.Exit(runXembedProxy(args[1:]))
		case "__yt-dlp":
			os.Exit(runYtDlp(args[1:]))
		case "__launch-privileged-gui":
			os.Exit(runPrivilegedGUI(args[1:]))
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
		case "compositor":
			os.Exit(runCompositor(args[1:]))
		case "ipc":
			// `inir ipc TARGET FUNCTION ARGS` names a target outright, so a command of the same name
			// (settings, hub) does not shadow it; the shell's own calls take this form.
			if dir, targetArgs, ok := ipcArgs(args[1:]); ok {
				if code, handled := dispatchIPC(dir, targetArgs, true); handled {
					os.Exit(code)
				}
			} else {
				fmt.Fprintln(os.Stderr, "Usage: inir ipc [-c PATH] <target> <function> [args...]")
				os.Exit(2)
			}
		case "cli":
			if len(args) >= 2 && args[1] == "setup-config" {
				os.Exit(payload.SetupConfigCommand(context.Background(), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "void-warp" {
				os.Exit(deps.WarpCommand(context.Background(), args[2:], os.Stdin, os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "setup-assets" {
				os.Exit(payload.SetupAssetsCommand(context.Background(), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "setup-stages" {
				os.Exit(installer.SetupStagesCommand(args[2:], os.Stdout, os.Stderr))
			}

			if len(args) >= 2 && args[1] == "install-conflicts" {
				os.Exit(installer.ConflictCommand(context.Background(), args[2:], os.Stdout))
			}
			if len(args) >= 2 && args[1] == "uninstall-cleanup" {
				if len(args) == 3 && args[2] == "--probe" {
					fmt.Println("uninstall-cleanup-v1")
					return
				}
				os.Exit(installer.UninstallFilesCommand(context.Background(), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "uninstall-files" {
				os.Exit(installer.UninstallFilesCommand(context.Background(), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "compositor-package" {
				os.Exit(deps.CompositorPackageCommand(context.Background(), args[2:], os.Stdin, os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "compositor-policy" {
				os.Exit(session.CompositorPolicyCommand(session.NewEnv(os.Environ()), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "sddm-theme" {
				os.Exit(session.SDDMThemeCommand(context.Background(), session.NewEnv(os.Environ()), args[2:], os.Stdin, os.Stdout, os.Stderr))
			}

			if len(args) >= 2 && args[1] == "install-files" {
				os.Exit(payload.InstallFilesCommand(context.Background(), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "user-modifications" {
				os.Exit(payload.UserChangesCommand(context.Background(), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 {
				switch args[1] {
				case "void-graphics", "void-release-profile":
					os.Exit(runVoidPreflight(args[1], args[2:]))
				case "config", "backup", "rollback", "my-changes", "info":
					if len(args) == 3 && args[2] == "--probe" {
						fmt.Println(args[1] + "-v1")
						return
					}
					switch args[1] {
					case "info":
						os.Exit(runInfo(args[2:]))
					case "config":
						os.Exit(runConfig(args[2:]))
					case "my-changes":
						os.Exit(runMyChanges(args[2:]))
					case "backup":
						os.Exit(installer.Backup(args[2:]))
					case "rollback":
						os.Exit(installer.Rollback(args[2:]))
					}
				}
			}
			if len(args) >= 2 && args[1] == "widgets" {
				os.Exit(hub.WidgetCommand(hub.Default(), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "hub-plugins" {
				os.Exit(hub.InstallerPluginsCommand(hub.Default(), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "hub-update" {
				os.Exit(installerHubUpdate(args[2:]))
			}
			if len(args) >= 2 && args[1] == "gsr-source" {
				os.Exit(deps.GSRCommand(context.Background(), args[2:], os.Stdin, os.Stdout, os.Stderr))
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
			if len(args) >= 2 && args[1] == "snapshot-restore-verified" {
				os.Exit(installer.SnapshotRestoreVerifiedCommand(context.Background(), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "snapshot-restore" {
				os.Exit(installer.SnapshotRestoreCommand(context.Background(), args[2:], os.Stdout, os.Stderr))
			}

			if len(args) >= 2 && args[1] == "update-check" {
				os.Exit(updatecheck.Command(context.Background(), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "update-news" {
				os.Exit(updatecheck.NewsCommand(context.Background(), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "repository-update" {
				os.Exit(updatecheck.RepositoryCommand(context.Background(), args[2:], os.Stdout, os.Stderr))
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
			if len(args) == 3 && args[1] == "setup-desktop" {
				if args[2] == "--probe" {
					fmt.Println("setup-desktop-v1")
				} else if err := session.SetupDesktop(context.Background(), session.NewEnv(os.Environ()), args[2], os.Stderr); err != nil {
					fmt.Fprintln(os.Stderr, err)
					os.Exit(1)
				}
				return
			}
			if len(args) >= 2 && args[1] == "mascot-pack" {
				os.Exit(prebuilt.MascotCommand(context.Background(), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "setup-services" {
				os.Exit(deps.SetupServicesCommand(context.Background(), args[2:], os.Stdin, os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "setup-supervisor" {
				os.Exit(session.SupervisorCommand(context.Background(), session.NewEnv(os.Environ()), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "setup-super" {
				os.Exit(session.SuperCommand(context.Background(), session.NewEnv(os.Environ()), args[2:], os.Stdout, os.Stderr))
			}
			if len(args) >= 2 && args[1] == "setup-groups" {
				os.Exit(deps.SetupGroupsCommand(context.Background(), args[2:], os.Stdin, os.Stdout, os.Stderr))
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
	fmt.Fprintf(os.Stderr, "inir: cannot run '%s'\nRun 'inir help' for all commands.\n", strings.Join(args, " "))
	os.Exit(1)
}

// callIPC handles the shell's target namespace, after public commands have
// had their turn. A missing shell and an operational failure are native
// results, never reasons to execute the same request a second time in Bash.
func callIPC(args []string) (int, bool) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") || strings.HasPrefix(args[0], "__") {
		return 0, false
	}
	if command, ok := cli.LookupAny(args[0]); ok {
		if command.Target == "" {
			return 0, false
		}
	}
	return dispatchNamedIPC(args)
}

// callTarget makes `TARGET FUNCTION ARGS` an IPC call on the running shell when the shell
// declares both.
func callTarget(args []string) (int, bool) {
	return dispatchIPC("", args, false)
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

func callLiveTarget(pid int, args []string) (int, bool) {
	return callLiveTargetTo(pid, args, os.Stdout, os.Stderr)
}

func callLiveTargetTo(pid int, args []string, out, errOut io.Writer) (int, bool) {
	qs, ok := shell.Exe(fmt.Sprint(pid))
	if !ok {
		return 0, false
	}
	argv := append([]string{"ipc", "--pid", fmt.Sprint(pid), "call"}, args...)
	env := shellIPCEnv()
	code := runTargetCommand(func() *exec.Cmd {
		cmd := exec.Command(qs, argv...)
		cmd.Env = env
		return cmd
	}, os.Stdin, out, errOut, 500*time.Millisecond)
	return code, true
}

func launcherDir(config string) (string, error) {
	if dir, _, ok := windowShell(config); ok {
		return dir, nil
	}
	dir, err := sessionDir(config, os.Getenv("INIR_RUNTIME_DIR"), shell.ConfigDirs())
	if err != nil {
		return "", err
	}
	return filepath.Abs(dir)
}

func runPath(args []string) int {
	o, ok := parseLifecycle("start", args)
	if !ok {
		fmt.Fprintln(os.Stderr, "Usage: inir path [-c PATH]")
		return 1
	}
	dir, err := launcherDir(o.dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println(dir)
	return 0
}

func runOverlay(word string, args []string) int {
	o, ok := parseLifecycle("start", args)
	if !ok || (word == "colorpicker" && len(args) != 0) {
		fmt.Fprintln(os.Stderr, "Usage: inir", word)
		return 1
	}
	call := []string{"settings", "toggle"}
	switch word {
	case "open":
		call[1] = "open"
	case "colorpicker":
		call = []string{"colorPicker", "pick"}
	}
	dir, pid, running := windowShell(o.dir)
	if !running {
		var err error
		dir, err = sessionDir(o.dir, os.Getenv("INIR_RUNTIME_DIR"), shell.ConfigDirs())
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if code, _ := runLifecycle("start", []string{"-c", dir}); code != 0 {
			return code
		}
		_, pid, running = windowShell(dir)
	}
	if running {
		if code, handled := callLiveTarget(pid, call); handled {
			return code
		}
	}
	fmt.Fprintln(os.Stderr, "Could not identify the selected iNiR shell")
	return 1
}

func browserArgs(args []string) ([]string, bool, bool) {
	for len(args) > 0 {
		switch args[0] {
		case "-c", "--config":
			if len(args) < 2 {
				return nil, false, false
			}
			args = args[2:]
		case "--":
			return args[1:], false, true
		case "-h", "--help":
			return nil, true, true
		default:
			return args, false, true
		}
	}
	return args, false, true
}

func runBrowser(args []string) int {
	args, help, ok := browserArgs(args)
	if help {
		fmt.Fprintln(os.Stderr, "Usage: inir browser [-c PATH] [url]")
		return 0
	}
	if !ok {
		fmt.Fprintln(os.Stderr, "Usage: inir browser [-c PATH] [url]")
		return 1
	}
	var config struct {
		Apps struct {
			Browser string `json:"browser"`
		} `json:"apps"`
	}
	browser := "xdg-open"
	if data, err := os.ReadFile(look.ConfigPath()); err == nil && json.Unmarshal(data, &config) == nil && config.Apps.Browser != "" {
		browser = config.Apps.Browser
	}
	path, err := exec.LookPath(browser)
	if err != nil {
		browser = "xdg-open"
		path, err = exec.LookPath(browser)
		if len(args) == 0 {
			args = []string{"https://"}
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "No browser launcher found")
		return 1
	}
	if err := syscall.Exec(path, append([]string{browser}, args...), os.Environ()); err != nil {
		fmt.Fprintln(os.Stderr, "inir browser:", err)
		return 1
	}
	return 0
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

func runSetupCommand(command string, args []string) {
	config := ""
	for len(args) > 0 && (args[0] == "-c" || args[0] == "--config") {
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "Missing path after", args[0])
			os.Exit(1)
		}
		config, args = args[1], args[2:]
	}
	if command != "" {
		args = append([]string{command}, args...)
	}
	runSetup(args, config)
}

func runSetup(args []string, config string) {
	dir := ""
	if launcher, err := bashLauncher(); err == nil {
		if real, err := filepath.EvalSymlinks(launcher); err == nil {
			root := filepath.Dir(filepath.Dir(real))
			if st, err := os.Stat(filepath.Join(root, "setup")); err == nil && st.Mode().IsRegular() && st.Mode()&0111 != 0 {
				if shell, err := os.Stat(filepath.Join(root, "shell.qml")); err == nil && shell.Mode().IsRegular() {
					dir = root
				}
			}
		}
	}
	if dir == "" {
		e := doctor.NewEnv()
		dir = e.SetupDir
		if config != "" {
			dir = e.Checkout("")
			if dir == "" {
				var err error
				dir, err = launcherDir(config)
				if err != nil {
					fmt.Fprintln(os.Stderr, "inir setup:", err)
					os.Exit(1)
				}
			}
		}
	}
	from, err := os.Getwd()
	if err == nil {
		err = os.Chdir(dir)
	}
	if err == nil {
		_ = os.Setenv("INIR_INVOKED_FROM", from)
		_ = os.Setenv("PWD", dir)
		_ = os.Unsetenv("INIR_BASH_LAUNCHER")
		_ = os.Unsetenv("INIR_CLI_DELEGATED")
		if len(args) > 0 && args[0] == "install" {
			_ = os.Setenv("INIR_CLI_DELEGATED", "1")
		}
		err = syscall.Exec("./setup", append([]string{"./setup"}, args...), os.Environ())
	}
	fmt.Fprintln(os.Stderr, "inir setup:", err)
	os.Exit(1)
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
