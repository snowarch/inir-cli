package session

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Runit controls the installed per-user service on the Turnstile/runsvdir tiers.
// Setup remains responsible for choosing the supervisor and generating its run file.
type Runit struct {
	Dir, Launcher string
}

func (r Runit) Installed() error {
	if !filepath.IsAbs(r.Dir) {
		return fmt.Errorf("runit service path must be absolute")
	}
	st, err := os.Stat(filepath.Join(r.Dir, "run"))
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 {
		return fmt.Errorf("runit service not installed at %s; run setup install", r.Dir)
	}
	return nil
}

func (r Runit) command(action string) (string, error) {
	timeout := 35 * time.Second
	if action == "status" {
		timeout = 3 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "sv", "-w", "30", action, r.Dir).CombinedOutput()
	status := strings.TrimSpace(string(out))
	if err != nil {
		return status, fmt.Errorf("sv %s: %w: %s", action, err, status)
	}
	return status, nil
}

func (r Runit) Status() (string, error) {
	if err := r.Installed(); err != nil {
		return "", err
	}
	return r.command("status")
}

// MainPID distinguishes the shell from an appendant logger's PID.
func (r Runit) MainPID() (int, error) {
	status, err := r.Status()
	if err != nil {
		return 0, err
	}
	return runitStatusPID(status)
}

func runitStatusPID(status string) (int, error) {
	if strings.HasPrefix(status, "down:") {
		return 0, nil
	}
	if strings.HasPrefix(status, "run:") {
		main, _, _ := strings.Cut(status, ";")
		if match := runitPID.FindStringSubmatch(main); len(match) == 2 {
			if pid, err := strconv.Atoi(match[1]); err == nil && pid > 0 {
				return pid, nil
			}
		}
	}
	return 0, fmt.Errorf("cannot establish runit service state: %s", status)
}

func (r Runit) Control(action string) (string, error) {
	if err := r.Installed(); err != nil {
		return "", err
	}
	if action != "start" && action != "stop" && action != "restart" {
		return "", fmt.Errorf("unsupported runit action %q", action)
	}
	var before int
	var err error
	if action == "restart" {
		status, statusErr := r.Status()
		if statusErr != nil {
			return "", statusErr
		}
		if !strings.HasPrefix(status, "finish:") {
			before, err = runitStatusPID(status)
			if err != nil {
				return "", err
			}
		}
	}
	if status, err := r.command(action); err != nil {
		return status, err
	}
	// sv can acknowledge a restart while the old child is still exiting.
	// Check the actual supervised state, including a new PID for restart.
	var status string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		status, err = r.Status()
		if err == nil {
			pid, stateErr := runitStatusPID(status)
			if stateErr == nil && ((action == "stop" && pid == 0) || (action != "stop" && pid > 0 && (action != "restart" || pid != before))) {
				return status, nil
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return status, fmt.Errorf("runit %s did not reach the requested state: %s", action, status)
}

// The down marker distinguishes disabling at login from stopping this session.
func (r Runit) SetEnabled(enabled bool) error {
	if _, err := r.Status(); err != nil {
		return err
	}
	marker := filepath.Join(r.Dir, "down")
	st, err := os.Lstat(marker)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil && (!st.Mode().IsRegular() || st.Size() != 0) {
		return fmt.Errorf("refusing to replace personal down marker: %s", marker)
	}
	wasDown := err == nil
	setDown := func(down bool) error {
		if down {
			f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				return err
			}
			info, infoErr := f.Stat()
			closeErr := f.Close()
			if infoErr != nil {
				return infoErr
			}
			if closeErr != nil {
				return closeErr
			}
			st = info
			return nil
		}
		current, err := os.Lstat(marker)
		if err != nil {
			return err
		}
		if st == nil || !os.SameFile(st, current) || !current.Mode().IsRegular() || current.Size() != 0 {
			return fmt.Errorf("down marker changed: %s", marker)
		}
		return os.Remove(marker)
	}
	if wasDown == enabled {
		if err := setDown(!enabled); err != nil {
			return err
		}
	}
	action := "stop"
	if enabled {
		action = "start"
	}
	if _, err := r.Control(action); err != nil {
		if wasDown == enabled {
			if rollback := setDown(wasDown); rollback != nil {
				return fmt.Errorf("%w; restoring down marker: %v", err, rollback)
			}
		}
		return err
	}
	return nil
}

func (r Runit) ownedRun() error {
	st, err := os.Lstat(filepath.Join(r.Dir, "run"))
	if err != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("refusing to remove unrecognized runit service: %s", r.Dir)
	}
	data, err := os.ReadFile(filepath.Join(r.Dir, "run"))
	if err != nil {
		return err
	}
	launcher := "'" + strings.ReplaceAll(r.Launcher, "'", "'\\''") + "'"
	plain := "#!/bin/sh\nexec " + launcher + " run --session\n"
	turnstile := "#!/bin/sh\nexec chpst -e \"$TURNSTILE_ENV_DIR\" /usr/bin/env QS_DISABLE_POLKIT=1 " + launcher + " run --session\n"
	if string(data) != plain && string(data) != turnstile {
		return fmt.Errorf("refusing to remove modified run file: %s/run", r.Dir)
	}
	return nil
}

// Remove archives the owned service outside runsvdir's visible entries. A
// hidden directory is ignored by runsvdir, so it cannot restart the service
// while shutdown is being acknowledged. Personal files remain intact.
func (r Runit) Remove() (string, error) {
	st, err := os.Lstat(r.Dir)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("refusing to remove non-directory service: %s", r.Dir)
	}
	if err := r.ownedRun(); err != nil {
		return "", err
	}
	if err := r.SetEnabled(false); err != nil {
		return "", err
	}
	current, err := os.Lstat(r.Dir)
	if err != nil || !os.SameFile(st, current) {
		return "", fmt.Errorf("service directory changed during stop")
	}
	if err := r.ownedRun(); err != nil {
		return "", err
	}
	archive, err := os.MkdirTemp(filepath.Dir(r.Dir), ".inir-removed-")
	if err != nil {
		return "", err
	}
	if err := os.Rename(r.Dir, filepath.Join(archive, "inir")); err != nil {
		_ = os.Remove(archive)
		return "", err
	}
	r.Dir = filepath.Join(archive, "inir")
	if _, err := r.command("shutdown"); err != nil {
		return r.Dir, fmt.Errorf("service stopped and archived at %s; supervisor shutdown not confirmed: %w", r.Dir, err)
	}
	return r.Dir, nil
}

// Environment finds the runsv that owns this exact service directory. For a
// stopped shell there is no child environment to inspect; Turnstile supplies
// its current login environment through chpst's envdir contract.
func (r Runit) Environment() (Env, error) {
	if err := r.ownedRun(); err != nil {
		return nil, err
	}
	dir, err := os.Stat(r.Dir)
	if err != nil {
		return nil, err
	}
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var owner Env
	for _, p := range procs {
		if _, err := strconv.Atoi(p.Name()); err != nil {
			continue
		}
		proc := filepath.Join("/proc", p.Name())
		comm, err := os.ReadFile(filepath.Join(proc, "comm"))
		if err != nil || strings.TrimSpace(string(comm)) != "runsv" {
			continue
		}
		cwd, err := os.Stat(filepath.Join(proc, "cwd"))
		if err != nil || !os.SameFile(dir, cwd) {
			continue
		}
		info, err := os.Stat(proc)
		if err != nil {
			continue
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != uint32(os.Getuid()) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(proc, "environ"))
		if err != nil {
			return nil, fmt.Errorf("cannot read service supervisor environment: %w", err)
		}
		if owner != nil {
			return nil, fmt.Errorf("multiple supervisors own %s", r.Dir)
		}
		owner = NewEnv(strings.Split(string(data), "\x00"))
	}
	if owner == nil {
		return nil, fmt.Errorf("no runsv owns %s", r.Dir)
	}
	data, err := os.ReadFile(filepath.Join(r.Dir, "run"))
	if err != nil {
		return nil, err
	}
	if strings.Contains(string(data), `exec chpst -e "$TURNSTILE_ENV_DIR"`) {
		envdir := owner.Get("TURNSTILE_ENV_DIR")
		if !filepath.IsAbs(envdir) {
			return nil, fmt.Errorf("Turnstile environment directory is unavailable")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "chpst", "-e", envdir, "/usr/bin/env", "-0")
		cmd.Env = owner.List()
		data, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("cannot read Turnstile session environment: %w", err)
		}
		owner = NewEnv(strings.Split(string(data), "\x00"))
	}
	return owner, nil
}
