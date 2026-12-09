package session

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var invocationID = regexp.MustCompile(`^[0-9a-f]{32}$`)
var restartANSI = regexp.MustCompile("\\x1b\\[[0-9;]*m")
var familyLoading = regexp.MustCompile(`\[Plugins\] family .+ loading(?:\s|$)`)
var familyLoaded = regexp.MustCompile(`\[Plugins\] family .+ loaded(?:\s|$)`)
var familyFailed = regexp.MustCompile(`\[Plugins\] family .+ failed to load(?:\s|$)`)

const (
	restartLoaded = iota
	restartFailed
	restartUnconfirmed
)

type restartState struct {
	invocation string
	loadedAt   time.Time
}

func currentInvocation(props map[string]string) string {
	id := props["InvocationID"]
	if invocationID.MatchString(id) && id != strings.Repeat("0", 32) {
		return id
	}
	return ""
}

func activeInvocation(props map[string]string, id string) bool {
	pid, err := strconv.Atoi(props["MainPID"])
	return id != "" && currentInvocation(props) == id && props["ActiveState"] == "active" && err == nil && pid > 0
}

func (s *restartState) observe(now time.Time, id, journal string) (int, string) {
	if id != s.invocation {
		s.invocation, s.loadedAt = id, time.Time{}
	}
	lines := strings.Split(restartANSI.ReplaceAllString(journal, ""), "\n")
	configuration, loading, loaded := false, false, false
	for i, line := range lines {
		if strings.Contains(line, "Failed to load configuration") {
			return restartFailed, strings.TrimSpace(strings.Join(lines[i:min(i+6, len(lines))], "\n"))
		}
		if familyFailed.MatchString(line) {
			return restartFailed, strings.TrimSpace(strings.Join(lines[max(0, i-3):i+1], "\n"))
		}
		if strings.Contains(line, "Configuration Loaded") {
			configuration = true
			loading, loaded = false, false
		}
		if familyLoading.MatchString(line) {
			loading, loaded = true, false
		}
		if familyLoaded.MatchString(line) {
			loaded, loading = true, false
		}
	}
	if loaded {
		return restartLoaded, ""
	}
	if loading || !configuration {
		s.loadedAt = time.Time{}
		return restartUnconfirmed, ""
	}
	if s.loadedAt.IsZero() {
		s.loadedAt = now
	}
	if now.Sub(s.loadedAt) >= 15*time.Second {
		return restartLoaded, ""
	}
	return restartUnconfirmed, ""
}

func restartProperties(ctx context.Context) (map[string]string, error) {
	wait, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(wait, "systemctl", "--user", "show", "inir.service",
		"-p", "LoadState", "-p", "ActiveState", "-p", "MainPID", "-p", "InvocationID", "-p", "Result", "-p", "KillMode").Output()
	if err != nil {
		return nil, err
	}
	props := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			props[k] = v
		}
	}
	return props, nil
}

func invocationJournal(ctx context.Context, id string) (string, error) {
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(wait, "journalctl", "--user", "-u", "inir.service", "--no-pager",
		"-o", "cat", "_SYSTEMD_INVOCATION_ID="+id).Output()
	return string(out), err
}

// RestartAndVerify is the setup readiness contract: loaded, failed, or
// unconfirmed. Only messages belonging to a new systemd invocation can prove
// readiness. An unavailable journal or an unsupported supervisor is not a
// failed configuration and must not trigger a destructive rollback.
func (s *Systemd) RestartAndVerify(ctx context.Context, timeout time.Duration, output, stderr io.Writer) int {
	if !s.Usable() {
		return restartUnconfirmed
	}
	if _, err := exec.LookPath("journalctl"); err != nil {
		return restartUnconfirmed
	}
	before, err := restartProperties(ctx)
	if err != nil || before["LoadState"] != "loaded" || before["KillMode"] != "process" ||
		(before["ActiveState"] == "active" && currentInvocation(before) == "") {
		return restartUnconfirmed
	}
	old := currentInvocation(before)
	_ = s.Control(3*time.Second, "reset-failed", "inir.service")
	if err := s.Control(5*time.Second, "restart", "--no-block", "inir.service"); err != nil {
		fmt.Fprintln(stderr, "restart-verify:", err)
		return restartUnconfirmed
	}
	wait, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	state := restartState{}
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		props, err := restartProperties(wait)
		if err == nil {
			id := currentInvocation(props)
			if id != "" && id != old {
				if journal, err := invocationJournal(wait, id); err == nil {
					code, detail := state.observe(time.Now(), id, journal)
					if code == restartFailed {
						fmt.Fprintln(output, detail)
						return restartFailed
					}
					if code == restartLoaded && activeInvocation(props, id) {
						current, err := restartProperties(wait)
						if err == nil && activeInvocation(current, id) {
							return restartLoaded
						}
					}
				}
			}
			if props["ActiveState"] == "failed" && (id != old || before["ActiveState"] != "failed") {
				fmt.Fprintf(output, "inir.service failed to start (result: %s)\n", props["Result"])
				return restartFailed
			}
		}
		select {
		case <-wait.Done():
			return restartUnconfirmed
		case <-ticker.C:
		}
	}
}

func RestartVerifyCommand(ctx context.Context, e Env, args []string, output, stderr io.Writer) int {
	if len(args) == 1 && args[0] == "--probe" {
		fmt.Fprintln(output, "restart-verify-v1")
		return 0
	}
	if len(args) != 1 {
		fmt.Fprintln(stderr, "restart-verify: expected timeout in seconds")
		return restartUnconfirmed
	}
	seconds, err := strconv.Atoi(args[0])
	if err != nil || seconds < 1 || seconds > 300 {
		fmt.Fprintln(stderr, "restart-verify: invalid timeout")
		return restartUnconfirmed
	}
	return NewSystemd(runtimeDirOf(e)).RestartAndVerify(ctx, time.Duration(seconds)*time.Second, output, stderr)
}
