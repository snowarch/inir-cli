package doctor

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Only older installed bases need the full Bash step. The current base
// exposes the same setup helpers directly, with Go owning diagnosis and
// postconditions. Do not retry a failed provider as a whole Bash doctor.
func (c *checker) hasRepairProviders() bool {
	if c.repairProviders == nil {
		path := filepath.Join(c.e.SetupDir, "setup")
		data, err := os.ReadFile(path)
		ok := err == nil && isExec(path) && strings.Contains(string(data), "\n    repair-provider)")
		c.repairProviders = &ok
	}
	return *c.repairProviders
}

func (c *checker) providerMend(s *step, problem, fix, action string, args ...string) {
	// A legacy whole-step repair reads the checkout, even when the installed
	// runtime was rolled back. Do not silently replace its assets or pins.
	if c.e.splitPayload() && payloadProvider(action) {
		s.mend(problem, fix, func() error { return c.runRepairProvider(action, args...) })
		return
	}
	if !c.hasRepairProviders() {
		s.fixable(problem, fix)
		return
	}
	s.mend(problem, fix, func() error {
		return c.runRepairProvider(action, args...)
	})
}

func payloadProvider(action string) bool {
	switch action {
	case "launcher", "desktop-integration", "cli-binary", "runtime-addons", "service-sync":
		return true
	}
	return false
}

func (c *checker) runRepairProvider(action string, args ...string) error {
	out := c.out
	if out == nil {
		out = io.Discard
	}
	argv := []string{"repair-provider", action}
	if !c.asks {
		argv = append([]string{"-y"}, argv...)
	}
	root := c.e.SetupDir
	if c.e.splitPayload() && payloadProvider(action) {
		if c.e.payloadRoot() == "" {
			return fmt.Errorf("installed payload unavailable for %s", action)
		}
		// The checkout's provider explicitly resolves the installed payload.
		// Older providers cannot make this promise; never fall back to them.
		root = c.e.RepoRoot
		path := filepath.Join(root, "setup")
		data, err := os.ReadFile(path)
		if err != nil || !isExec(path) || !strings.Contains(string(data), "REPO_ROOT=\"$(doctor_payload_root)\"") {
			return fmt.Errorf("this setup cannot repair assets of a different installed generation; run inir update or restore its matching checkout")
		}
	}
	cmd := c.setupCommandAt(root, Options{Out: out}, append(argv, args...)...)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("repair provider %s: %w", action, err)
	}
	return nil
}

// Never remove a broken runtime's current link unless a different, usable
// fallback exists. Preserve the installed runtime directory for rollback.
func (c *checker) retireFailedRuntime(path, expected string) error {
	if target, err := os.Readlink(path); err != nil || target != expected {
		return fmt.Errorf("runtime link changed meanwhile")
	}
	bad := readlinkF(filepath.Join(path, "bin", "qs"))
	for _, name := range []string{"qs", "quickshell"} {
		fallback := lookPath(name)
		if fallback == "" || readlinkF(fallback) == bad {
			continue
		}
		if _, code := runEnv(20*time.Second, []string{"QT_QPA_PLATFORM=offscreen"}, fallback, "--version"); code != 0 {
			continue
		}
		if target, err := os.Readlink(path); err != nil || target != expected {
			return fmt.Errorf("runtime link changed meanwhile")
		}
		if _, code := runEnv(20*time.Second, []string{"QT_QPA_PLATFORM=offscreen"}, filepath.Join(path, "bin", "qs"), "--version"); code == 0 {
			return nil
		}
		if target, err := os.Readlink(path); err != nil || target != expected {
			return fmt.Errorf("runtime link changed meanwhile")
		}
		return os.Remove(path)
	}
	return fmt.Errorf("no usable fallback Quickshell; keeping the runtime for recovery")
}
