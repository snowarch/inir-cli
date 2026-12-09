package deps

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
)

// RepositoryEntry is the setup-facing, ordered classification of a distro's
// explicit package list. Setup still owns groups, version gates and recipes.
type RepositoryEntry struct{ State, Package string }

var packageName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.+@:=<>()/-]*$`)

func ClassifyRepository(sys System, distro string, pkgs []string) ([]RepositoryEntry, error) {
	for _, pkg := range pkgs {
		if !packageName.MatchString(pkg) {
			return nil, fmt.Errorf("invalid package name %q", pkg)
		}
	}
	if len(pkgs) == 0 {
		return nil, nil
	}
	installed, available := map[string]bool{}, map[string]bool{}
	query := func(name string, args ...string) (string, error) {
		out, code := sys.Query(name, args...)
		if code != 0 {
			return "", fmt.Errorf("%s %s failed (exit %d)", name, strings.Join(args, " "), code)
		}
		return out, nil
	}
	switch distro {
	case "arch":
		missing, code := sys.Query("pacman", append([]string{"-T"}, pkgs...)...)
		if code != 0 && (code != 127 || strings.TrimSpace(missing) == "") {
			return nil, fmt.Errorf("pacman dependency query failed (exit %d)", code)
		}
		wanted, absent := map[string]bool{}, map[string]bool{}
		for _, pkg := range pkgs {
			wanted[pkg], installed[pkg] = true, true
		}
		for _, pkg := range strings.Fields(missing) {
			if !wanted[pkg] {
				return nil, fmt.Errorf("unexpected pacman dependency result %q", pkg)
			}
			absent[pkg], installed[pkg] = true, false
		}
		if len(absent) > 0 {
			out, err := query("pacman", "-Sl")
			if err != nil {
				return nil, err
			}
			for _, line := range strings.Split(out, "\n") {
				if f := strings.Fields(line); len(f) >= 2 {
					available[f[1]] = true
				}
			}
			groups, err := query("pacman", "-Sg")
			if err != nil {
				return nil, err
			}
			for _, line := range strings.Split(groups, "\n") {
				if f := strings.Fields(line); len(f) >= 2 {
					available[f[0]] = true
				}
			}
		}
	case "fedora":
		for _, flag := range []string{"--available", "--installed"} {
			out, err := query("dnf", append([]string{"-q", "repoquery", "--qf", "%{name}\\n", flag}, pkgs...)...)
			if err != nil {
				return nil, err
			}
			set := available
			if flag == "--installed" {
				set = installed
			}
			for _, name := range strings.Fields(out) {
				set[name] = true
			}
		}
	case "debian", "ubuntu":
		out, code := sys.Query("dpkg-query", append([]string{"-W", "-f=${binary:Package}\t${db:Status-Abbrev}\n"}, pkgs...)...)
		if code != 0 && code != 1 {
			return nil, fmt.Errorf("dpkg-query failed (exit %d)", code)
		}
		for _, line := range strings.Split(out, "\n") {
			if name, status, ok := strings.Cut(line, "\t"); ok && strings.HasPrefix(status, "ii") {
				installed[name] = true
				base, _, _ := strings.Cut(name, ":")
				installed[base] = true
			}
		}
		out, err := query("apt-cache", append([]string{"policy"}, pkgs...)...)
		if err != nil {
			return nil, err
		}
		name := ""
		for _, line := range strings.Split(out, "\n") {
			if line != "" && line[0] != ' ' && line[0] != '\t' && strings.HasSuffix(line, ":") {
				name = strings.TrimSuffix(line, ":")
			} else if f := strings.Fields(line); name != "" && len(f) == 2 && f[0] == "Candidate:" && f[1] != "(none)" {
				available[name] = true
				base, _, _ := strings.Cut(name, ":")
				available[base] = true
			}
		}
	case "void":
		for _, pkg := range pkgs {
			// XBPS returns ENOENT for an absent package, not a generic exit 1.
			// A pkgver also exists for unpacked or half-removed packages, so
			// only the installed state satisfies an install postcondition.
			state, code := sys.Query("xbps-query", "-p", "state", pkg)
			if code == 0 && strings.TrimSpace(state) == "installed" {
				installed[pkg] = true
				continue
			}
			if code != 0 && code != int(syscall.ENOENT) {
				return nil, fmt.Errorf("xbps installed query failed for %s (exit %d)", pkg, code)
			}
			_, code = sys.Query("xbps-query", "-R", "-p", "pkgver", pkg)
			if code == 0 {
				available[pkg] = true
			} else if code != int(syscall.ENOENT) {
				return nil, fmt.Errorf("xbps repository query failed for %s (exit %d)", pkg, code)
			}
		}
	case "aerynos", "aerynos-repair":
		for _, flag := range []string{"--installed", "--available"} {
			out, err := query("moss", "pkg", "list", flag)
			if err != nil {
				return nil, err
			}
			set := available
			if flag == "--installed" {
				set = installed
			}
			for _, line := range strings.Split(ansi.Strip(out), "\n") {
				if f := strings.Fields(line); len(f) >= 2 {
					set[f[0]] = true
				}
			}
		}
		if len(available) == 0 {
			for _, pkg := range pkgs {
				if !installed[pkg] {
					return nil, fmt.Errorf("moss returned an empty package index; check configured repositories")
				}
			}
		}
	default:
		return nil, fmt.Errorf("unsupported package manager %q", distro)
	}
	entries := make([]RepositoryEntry, 0, len(pkgs))
	for _, pkg := range pkgs {
		state := "missing"
		if installed[pkg] {
			state = "installed"
		} else if available[pkg] {
			state = "available"
		}
		entries = append(entries, RepositoryEntry{state, pkg})
	}
	return entries, nil
}

// These are package-manager executables, never an arbitrary privileged shell
// command. Keep exact argv and the calling setup's consent/interactive flags.
func packageManager(name string) bool {
	switch name {
	case "pacman", "xbps-install", "apt", "apt-get", "dnf", "moss", "zypper", "rpm", "dpkg":
		return true
	}
	return false
}

// packageInstalls mirrors setup's --skip-deps guard and includes local package
// installs (the user owns dependencies in that mode, including downloaded ones).
func packageInstalls(args []string) bool {
	if len(args) < 2 {
		return false
	}
	name, op := args[0], args[1]
	switch name {
	case "pacman":
		for _, arg := range args[1:] {
			if arg == "--sync" || arg == "--upgrade" || (strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.ContainsAny(arg, "SU")) {
				return true
			}
		}
	case "xbps-install":
		return true
	case "moss":
		return op == "pkg" || op == "package" || op == "pad" || op == "sync"
	case "apt", "apt-get", "dnf", "zypper":
		for _, a := range args[1:] {
			if a == "install" || a == "in" {
				return true
			}
		}
	case "rpm", "dpkg":
		return strings.HasPrefix(op, "-i") || strings.HasPrefix(op, "-U") || op == "--install" || op == "--upgrade"
	}
	return false
}

// shellArg is needed only for su's login-shell command string. Never join
// unquoted paths, package names or arguments into a privileged shell command.
func shellArg(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

func RunPackageCommand(ctx context.Context, mode string, args []string, in *os.File, out, errOut io.Writer) int {
	if len(args) < 2 || !packageManager(args[0]) || (mode != "auto" && mode != "sudo") {
		fmt.Fprintln(errOut, "dependency provider: expected a supported package-manager command")
		return 2
	}
	if os.Getenv("SKIP_ALLDEPS") == "true" && packageInstalls(args) {
		fmt.Fprintln(errOut, "Skipped with --skip-deps:", strings.Join(args, " "))
		return 1
	}
	has := func(name string) bool { _, err := exec.LookPath(name); return err == nil }
	quiet := func(name string, argv ...string) bool { return exec.CommandContext(ctx, name, argv...).Run() == nil }
	graphical := os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "" || os.Getenv("XDG_SESSION_TYPE") == "wayland" || os.Getenv("XDG_SESSION_TYPE") == "x11"
	bus := os.Getenv("DBUS_SESSION_BUS_ADDRESS") != ""
	var cmd *exec.Cmd
	if os.Geteuid() == 0 {
		cmd = exec.CommandContext(ctx, args[0], args[1:]...)
	} else if mode == "sudo" {
		cmd = exec.CommandContext(ctx, "sudo", args...)
	} else if os.Getenv("USE_ELEVATE") == "true" {
		terminal := false
		if f, ok := out.(*os.File); ok && in != nil {
			terminal = term.IsTerminal(in.Fd()) && term.IsTerminal(f.Fd())
		}
		if terminal || quiet("sudo", "-n", "true") || !has("pkexec") {
			cmd = exec.CommandContext(ctx, "sudo", args...)
		} else {
			cmd = exec.CommandContext(ctx, "pkexec", args...)
		}
	} else if has("sudo") {
		argv := args
		if os.Getenv("INIR_EVENTS_FD") != "" && args[0] == "pacman" {
			argv = append([]string{"-n"}, args...)
		}
		cmd = exec.CommandContext(ctx, "sudo", argv...)
	} else if has("pkexec") && (bus || graphical) && quiet("pkexec", "--version") {
		cmd = exec.CommandContext(ctx, "pkexec", args...)
	} else if has("su") && !graphical && !bus {
		quoted := make([]string, len(args))
		for i, arg := range args {
			quoted[i] = shellArg(arg)
		}
		cmd = exec.CommandContext(ctx, "su", "-", "-c", strings.Join(quoted, " "))
	} else if has("pkexec") {
		cmd = exec.CommandContext(ctx, "pkexec", args...)
	} else {
		fmt.Fprintln(errOut, "No package-manager privilege escalation available; configure sudo or polkit and retry setup")
		return 1
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, errOut
	cmd.Env = os.Environ()
	if (args[0] == "apt" || args[0] == "apt-get") && os.Getenv("DEBIAN_FRONTEND") == "" {
		cmd.Env = append(cmd.Env, "DEBIAN_FRONTEND=noninteractive")
	}
	if err := cmd.Run(); err != nil {
		if e, ok := err.(*exec.ExitError); ok {
			if s, ok := e.Sys().(syscall.WaitStatus); ok && s.Signaled() {
				return 128 + int(s.Signal())
			}
			return e.ExitCode()
		}
		fmt.Fprintln(errOut, "dependency provider:", err)
		return 127
	}
	return 0
}
