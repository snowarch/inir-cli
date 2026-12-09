package deps

import (
	"fmt"
	"os"
	"os/exec"
	"strings"

	"context"
	"time"
)

// System runs commands for an install; tests replace it.
type System struct {
	// Query runs a read-only command and returns its stdout and exit code.
	Query func(name string, args ...string) (string, int)
	// Run runs a command that changes the system, with the terminal attached.
	Run func(name string, args ...string) error
}

// RealSystem talks to this machine.
func RealSystem() System {
	return System{
		Query: func(name string, args ...string) (string, int) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, name, args...)
			cmd.Env = append(os.Environ(), "LC_ALL=C")
			out, err := cmd.Output()
			if ctx.Err() != nil {
				return "", 124
			}
			if ee, ok := err.(*exec.ExitError); ok {
				return string(out), ee.ExitCode()
			} else if err != nil {
				return "", 127
			}
			return string(out), 0
		},
		Run: func(name string, args ...string) error {
			if name == "sudo" && len(args) > 0 && packageManager(args[0]) {
				code := RunPackageCommand(context.Background(), "auto", args, os.Stdin, os.Stdout, os.Stderr)
				if code != 0 {
					return fmt.Errorf("package transaction failed (exit %d)", code)
				}
				return nil
			}
			cmd := exec.Command(name, args...)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
			cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
			return cmd.Run()
		},
	}
}

// Manager owns one distro's queries, transactions and postconditions.
type Manager struct {
	sys     System
	distro  string
	install func(pkgs []string, yes bool) error
	refresh func(yes bool) error
}

func ManagerFor(distro string, sys System) (*Manager, error) {
	m := &Manager{sys: sys, distro: distro}
	var refresh, install []string
	flag := "-y"
	switch distro {
	case "arch":
		refresh, install, flag = []string{"pacman", "-Syu"}, []string{"pacman", "-S", "--needed"}, "--noconfirm"
	case "fedora":
		refresh, install = []string{"dnf", "makecache"}, []string{"dnf", "install"}
	case "debian", "ubuntu":
		refresh, install = []string{"apt-get", "update"}, []string{"apt-get", "install"}
	case "void":
		refresh, install = []string{"xbps-install", "-S"}, []string{"xbps-install"}
	case "aerynos":
		refresh, install = []string{"moss", "repo", "update"}, []string{"moss", "pkg", "add"}
	default:
		return nil, fmt.Errorf("no package manager for %q", distro)
	}
	m.refresh = func(yes bool) error {
		return sys.Run("sudo", yesFlag(append([]string{}, refresh...), yes && (distro == "arch" || distro == "void"), flag)...)
	}
	m.install = func(pkgs []string, yes bool) error {
		args := yesFlag(append([]string{}, install...), yes, flag)
		return sys.Run("sudo", append(args, pkgs...)...)
	}
	return m, nil
}

// Refresh updates the package index (Arch: a full upgrade).
func (m *Manager) Refresh(yes bool) error { return m.refresh(yes) }

func yesFlag(args []string, yes bool, flag string) []string {
	if yes {
		return append(args, flag)
	}
	return args
}

// HasAURHelper says whether paru or yay is there.
func (m *Manager) HasAURHelper() bool {
	for _, helper := range []string{"paru", "yay"} {
		if _, code := m.sys.Query(helper, "--version"); code == 0 {
			return true
		}
	}
	return false
}

// Steps is what an install of a plan does on this machine, worked out before anything runs.
type Steps struct {
	Err         error    // a failed query never means a dependency is satisfied
	Install     []string // repository packages still missing
	Unavailable []string // asked for, not in any configured repository
	AUR         []string // Arch: still missing, through the AUR helper
	Providers   []string // recipes to run through `setup provider`
}

// Resolve turns a plan into steps: picks the first available alternative, drops what is installed and sets
// apart what the repositories do not have. Recipes not in providers (this distro's list) are skipped.
func (m *Manager) Resolve(p *Plan, providers map[string]bool) Steps {
	var s Steps
	all := append(append([]string{}, p.Packages...), p.AUR...)
	for _, alts := range p.First {
		for _, alt := range alts {
			all = append(all, strings.Split(alt, "+")...)
		}
	}
	entries, err := ClassifyRepository(m.sys, m.distro, all)
	if err != nil {
		s.Err = err
		return s
	}
	states := map[string]string{}
	for _, entry := range entries {
		states[entry.Package] = entry.State
	}
	installed := func(pkg string) bool { return states[pkg] == "installed" }
	available := func(pkg string) bool { return states[pkg] == "available" }
	want := append([]string{}, p.Packages...)
	for _, alts := range p.First {
		picked := false
		for _, alt := range alts {
			parts := strings.Split(alt, "+")
			all := true
			for _, part := range parts {
				all = all && (installed(part) || available(part))
			}
			if all {
				want = append(want, parts...)
				picked = true
				break
			}
		}
		if !picked {
			s.Unavailable = append(s.Unavailable, strings.Join(alts, " | "))
		}
	}
	seen := map[string]bool{}
	for _, pkg := range want {
		if seen[pkg] {
			continue
		}
		seen[pkg] = true
		switch {
		case installed(pkg):
		case available(pkg):
			s.Install = append(s.Install, pkg)
		default:
			s.Unavailable = append(s.Unavailable, pkg)
		}
	}
	for _, pkg := range p.AUR {
		if !installed(pkg) {
			s.AUR = append(s.AUR, pkg)
		}
	}
	for _, recipe := range p.Builds {
		if providers[recipe] {
			s.Providers = append(s.Providers, recipe)
		}
	}
	return s
}

// InstallPackages installs the repository packages of s in one transaction.
func (m *Manager) InstallPackages(s Steps, yes bool) error {
	if s.Err != nil {
		return s.Err
	}
	if len(s.Install) == 0 {
		return nil
	}
	if err := m.install(s.Install, yes); err != nil {
		return err
	}
	return m.VerifyPackages(s.Install)
}

// InstallAUR installs Arch AUR packages with paru or yay, whichever is there.
func (m *Manager) InstallAUR(s Steps, yes bool) error {
	if s.Err != nil {
		return s.Err
	}
	if len(s.AUR) == 0 {
		return nil
	}
	for _, helper := range []string{"paru", "yay"} {
		if _, code := m.sys.Query(helper, "--version"); code == 0 {
			args := []string{"-S", "--needed"}
			if yes {
				args = append(args, "--noconfirm")
			}
			if err := m.sys.Run(helper, append(args, s.AUR...)...); err != nil {
				return err
			}
			return m.VerifyPackages(s.AUR)
		}
	}
	return fmt.Errorf("AUR packages need paru or yay: %s", strings.Join(s.AUR, " "))
}

// VerifyPackages checks the installed database after a successful transaction.
// Repository availability alone is never an installation postcondition.
func (m *Manager) VerifyPackages(pkgs []string) error {
	entries, err := ClassifyRepository(m.sys, m.distro, pkgs)
	if err != nil {
		return err
	}
	var missing []string
	for _, entry := range entries {
		if entry.State == "installed" {
			continue
		}
		if m.distro == "arch" {
			// pacman groups are expanded for installation, but -T accepts only
			// dependency names. Verify every group member in the local DB.
			members, code := m.sys.Query("pacman", "-Sgq", entry.Package)
			if code == 0 && len(strings.Fields(members)) > 0 {
				_, code = m.sys.Query("pacman", append([]string{"-T"}, strings.Fields(members)...)...)
				if code == 0 {
					continue
				}
			}
		}
		missing = append(missing, entry.Package)
	}
	if len(missing) > 0 {
		return fmt.Errorf("package transaction returned success but dependencies are still missing: %s", strings.Join(missing, " "))
	}
	return nil
}
