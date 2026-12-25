package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"charm.land/huh/v2"
	"github.com/charmbracelet/x/term"
	"github.com/snowarch/inir-cli/internal/look"
	"github.com/snowarch/inir-cli/internal/ui"
)

func configValue(cfg, defaults *look.Object, path ...string) any {
	if value, ok := cfg.At(path...); ok && value != nil {
		return value
	}
	if value, ok := defaults.At(path...); ok && value != nil {
		return value
	}
	return "?"
}

func configSummary(cfg, defaults *look.Object) string {
	get := func(path ...string) any { return configValue(cfg, defaults, path...) }
	bar := "top"
	if get("material", "bar", "vertical") == true {
		bar = "vertical"
	} else if get("material", "bar", "bottom") == true {
		bar = "bottom"
	}
	search, _, _ := strings.Cut(fmt.Sprint(get("search", "engineBaseUrl")), "?")
	return fmt.Sprintf("Panel Family: %v\nGlobal Style (ii): %v\nBar (ii): %s\nClock Format: %v\nSearch: %s",
		get("panelFamily"), get("material", "style", "globalStyle"), bar, get("time", "format"), search)
}

func configForm(field huh.Field) error {
	return huh.NewForm(huh.NewGroup(field)).
		WithTheme(ui.FormTheme(ui.Current())).WithKeyMap(ui.FormKeys()).
		WithWidth(min(ui.Width()-4, 88)).WithAccessible(os.Getenv("ACCESSIBLE") != "").Run()
}

func configAction() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	defaults := shellDefaults()
	path := look.ConfigPath()
	fmt.Println(configSummary(cfg, defaults))
	if !term.IsTerminal(os.Stdin.Fd()) || !term.IsTerminal(os.Stdout.Fd()) {
		return nil
	}
	action := ""
	if err := configForm(huh.NewSelect[string]().Title("Configuration").
		Options(huh.NewOption("Edit in Editor", "edit"), huh.NewOption("Panel Family", "family"),
			huh.NewOption("Open Config Dir", "open"), huh.NewOption("Reset to Defaults", "reset"),
			huh.NewOption("Back", "")).Value(&action)); err != nil {
		return err
	}
	switch action {
	case "edit":
		editor := os.Getenv("EDITOR")
		if editor == "" {
			editor = os.Getenv("VISUAL")
		}
		if editor == "" {
			editor = "nano"
		}
		cmd := exec.Command(editor, path)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		return cmd.Run()
	case "family":
		family, _ := configValue(cfg, defaults, "panelFamily").(string)
		before := family
		if err := configForm(huh.NewSelect[string]().Title("Select panel family").
			Options(huh.NewOptions("ii", "waffle", "iris", "nihil", "ansi")...).Value(&family)); err != nil {
			return err
		}
		if family == "" || family == before {
			return nil
		}
		if _, running := runningShell(); running {
			if !shellCall("panelFamily", "set", family) {
				return errors.New("could not change the running shell's panel family")
			}
		} else if err := look.Edit(path, func(cfg *look.Object) (bool, error) {
			cfg.Set("panelFamily", family)
			return true, nil
		}); err != nil {
			return err
		}
		fmt.Println("Panel family set to:", family)
	case "open":
		if _, err := exec.LookPath("xdg-open"); err != nil {
			fmt.Println("Path:", filepath.Dir(path))
			return nil
		}
		cmd := exec.Command("xdg-open", filepath.Dir(path))
		if err := cmd.Start(); err != nil {
			return err
		}
		return cmd.Process.Release()
	case "reset":
		if defaults == nil {
			return errors.New("default config not found")
		}
		confirmed := false
		if err := configForm(huh.NewConfirm().Title("Reset to defaults?").
			Description("Your current configuration is backed up first.").Value(&confirmed)); err != nil || !confirmed {
			return err
		}
		if err := resetConfig(path, defaults); err != nil {
			return err
		}
		fmt.Println("Config reset to defaults; backup created.")
	}
	return nil
}

func resetConfig(path string, defaults *look.Object) error {
	return look.Edit(path, func(cfg *look.Object) (bool, error) {
		data, err := os.ReadFile(path)
		if err != nil {
			return false, err
		}
		st, err := os.Stat(path)
		if err != nil {
			return false, err
		}
		backup := path + ".backup." + time.Now().Format("20060102150405")
		f, err := os.OpenFile(backup, os.O_WRONLY|os.O_CREATE|os.O_EXCL, st.Mode().Perm())
		if err != nil {
			return false, err
		}
		_, err = f.Write(data)
		err = errors.Join(err, f.Close())
		if err != nil {
			return false, err
		}
		*cfg = *defaults
		return true, nil
	})
}

func runConfig(args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "Usage: inir config")
		return 2
	}
	if err := configAction(); err != nil && !errors.Is(err, huh.ErrUserAborted) {
		fmt.Fprintln(os.Stderr, "inir config:", err)
		return 1
	}
	return 0
}
