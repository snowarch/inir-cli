package installer

import (
	"errors"
	"os/exec"
	"os/user"
	"strings"
	"time"

	"charm.land/huh/v2"

	"github.com/snowarch/inir-cli/internal/ui"
)

// Authenticate gets sudo's ticket before the install starts, one line at a
// time, so setup's own sudo calls never stop to ask halfway. The password goes to `sudo -S` on a pipe, never in argv, and is not kept.
func Authenticate(t ui.Theme) error {
	if exec.Command("sudo", "-n", "true").Run() == nil {
		return nil
	}
	var pw string
	err := huh.NewForm(huh.NewGroup(
		huh.NewInput().
			Title("Password for " + userName()).
			Description("For the package manager and system services. Asked once, for the whole install.").
			EchoMode(huh.EchoModePassword).
			Value(&pw).
			Validate(func(s string) error {
				if s == "" {
					return errors.New("type your password")
				}
				if err := sudoValidate(s); err != nil {
					return err
				}
				return nil
			}),
	)).WithTheme(ui.FormTheme(t)).WithAccessible(true).Run()
	pw = ""
	if errors.Is(err, huh.ErrUserAborted) {
		return ErrCancelled
	}
	return err
}

func userName() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return "your user"
}

func sudoValidate(pw string) error {
	cmd := exec.Command("sudo", "-S", "-p", "", "-v")
	cmd.Stdin = strings.NewReader(pw + "\n")
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	if strings.Contains(string(out), "not in the sudoers") || strings.Contains(string(out), "not allowed") {
		return errors.New("this user cannot use sudo")
	}
	return errors.New("that password did not work")
}

// KeepSudo refreshes the ticket until stop closes, so a long build does not
// outlive it.
func KeepSudo(stop <-chan struct{}) {
	tick := time.NewTicker(45 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
			exec.Command("sudo", "-n", "-v").Run()
		}
	}
}
