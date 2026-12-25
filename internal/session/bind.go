package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/snowarch/inir-cli/internal/ipc"
)

const bindBegin = "// >>> inir bind: added with `inir bind --add`, removed with `inir bind --remove <keys>` >>>"
const bindEnd = "// <<< inir bind <<<"

var bindKeys = regexp.MustCompile(`^[A-Za-z0-9_+-]+$`)
var bindInclude = regexp.MustCompile(`(?m)^\s*include\s+"config\.d/90-user-extra\.kdl"`)
var bindHead = regexp.MustCompile(`^\s*([A-Za-z0-9_+-]+)\s*(?:[a-z-]+=[^{]*)?\{`)
var bindSpecial = regexp.MustCompile(`^(XF86|F[0-9]|Print|Escape)`)

func bindFile(dir string) string {
	main := filepath.Join(dir, "config.kdl")
	if data, err := os.ReadFile(main); err == nil && bindInclude.Match(data) {
		return filepath.Join(dir, "config.d", "90-user-extra.kdl")
	}
	return main
}

func bindNorm(key string) string {
	parts := strings.Split(strings.ToLower(key), "+")
	for i := range parts[:len(parts)-1] {
		if parts[i] == "control" {
			parts[i] = "ctrl"
		}
	}
	slices.Sort(parts[:len(parts)-1])
	return strings.Join(parts, "+")
}

func bindLine(keys string, args []string) (string, error) {
	repeat := " repeat=false"
	if len(args) > 1 && slices.Contains([]string{"volumeUp", "volumeDown", "increment", "decrement", "next", "previous", "prev", "zoomIn", "zoomOut", "up", "down"}, args[1]) {
		repeat = ""
	}
	var words []string
	for _, arg := range args {
		if strings.ContainsAny(arg, "\x00\r\n") {
			return "", errors.New("bind arguments must not contain NUL or newlines")
		}
		words = append(words, `"`+strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(arg)+`"`)
	}
	return fmt.Sprintf("%s%s { spawn \"inir\" %s; }", keys, repeat, strings.Join(words, " ")), nil
}

func checkBindCall(reg *ipc.Registry, args []string, stderr io.Writer) error {
	if slices.Contains([]string{"close-window", "terminal", "browser", "settings", "settings-window", "colorpicker", "restart"}, args[0]) {
		return nil
	}
	if reg == nil {
		fmt.Fprintln(stderr, "note: the IPC registry was not found, so the call is not checked.")
		return nil
	}
	target, ok := reg.Target(args[0])
	if !ok {
		return fmt.Errorf("%q is not something inir knows. 'inir help' lists them", args[0])
	}
	fn := ""
	if len(args) > 1 {
		fn = args[1]
	}
	f, ok := target.Function(fn)
	if !ok {
		names := make([]string, 0, len(target.Functions))
		for _, f := range target.Functions {
			names = append(names, f.Name)
		}
		return fmt.Errorf("%s has no %q. It takes: %s", target.Name, fn, strings.Join(names, " "))
	}
	if len(args)-2 != len(f.Args) {
		return fmt.Errorf("%s %s takes %d value(s): %s", target.Name, fn, len(f.Args), strings.Join(f.Args, " "))
	}
	for _, arg := range args[2:] {
		if len(f.Values) != 0 && !slices.ContainsFunc(f.Values, func(v string) bool {
			return arg == v || (strings.HasSuffix(v, ":") && strings.HasPrefix(arg, v))
		}) {
			fmt.Fprintf(stderr, "note: %q is not one of the values %s %s names (%s); it is kept as typed.\n", arg, target.Name, fn, strings.Join(f.Values, " "))
		}
	}
	return nil
}

func bindBlock(data string) (string, []string, error) {
	// Preserve all bytes outside our marked block. Refuse malformed markers
	// rather than deleting anything beyond the intended section.
	start, end := -1, -1
	var lines []string
	pos := 0
	for _, raw := range strings.SplitAfter(data, "\n") {
		line := strings.TrimSuffix(strings.TrimSuffix(raw, "\n"), "\r")
		switch line {
		case bindBegin:
			if start != -1 {
				return "", nil, errors.New("duplicate inir bind block")
			}
			start = pos
		case bindEnd:
			if start == -1 || end != -1 {
				return "", nil, errors.New("unmatched inir bind marker")
			}
			end = pos + len(raw)
		default:
			if start != -1 && end == -1 {
				line = strings.TrimSpace(line)
				if line != "" && line != "binds {" && line != "}" {
					lines = append(lines, line)
				}
			}
		}
		pos += len(raw)
	}
	if start == -1 {
		return data, nil, nil
	}
	if end == -1 {
		return "", nil, errors.New("unterminated inir bind block")
	}
	return data[:start] + data[end:], lines, nil
}

func bindLineKey(line string) string {
	if m := bindHead.FindStringSubmatch(line); len(m) > 0 {
		return m[1]
	}
	return ""
}

type existingBind struct {
	key, text, file string
	line            int
}

func readBinds(dir string) []existingBind {
	files, _ := filepath.Glob(filepath.Join(dir, "config.d", "*.kdl"))
	files = append([]string{filepath.Join(dir, "config.kdl")}, files...)
	var result []existingBind
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		for i, raw := range strings.Split(string(data), "\n") {
			text := strings.TrimSpace(raw)
			key := bindLineKey(text)
			if strings.Contains(key, "+") || bindSpecial.MatchString(key) {
				result = append(result, existingBind{key, text, file, i + 1})
			}
		}
	}
	return result
}

func bindWrite(e Env, entry integrationEntry, rest string, lines []string) error {
	next := rest
	if len(lines) != 0 {
		if strings.TrimSpace(next) != "" {
			next = strings.TrimRight(next, "\n") + "\n\n"
		}
		next += bindBegin + "\nbinds {\n    " + strings.Join(lines, "\n    ") + "\n}\n" + bindEnd + "\n"
	}
	mode := os.FileMode(0644)
	if entry.info != nil {
		mode = entry.info.Mode().Perm()
	}
	changed, err := entry.publish([]byte(next), "", mode)
	if err != nil || !changed {
		return err
	}
	if niri, err := exec.LookPath("niri"); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, niri, "validate")
		cmd.Env = e.List()
		if output, err := cmd.CombinedOutput(); err != nil {
			current, readErr := integrationSnapshot(entry.path)
			if readErr != nil || !bytes.Equal(current.data, []byte(next)) {
				return fmt.Errorf("Niri rejected the change; file changed meanwhile, not overwriting it: %s", output)
			}
			var restoreErr error
			if entry.info == nil {
				if restoreErr = current.unchanged(); restoreErr == nil {
					restoreErr = os.Remove(current.path)
				}
			} else {
				_, restoreErr = current.publish(entry.data, "", mode)
			}
			if restoreErr != nil {
				return fmt.Errorf("Niri rejected the change; could not restore %s: %w", entry.path, restoreErr)
			}
			return fmt.Errorf("Niri rejected the change, so the file is as it was:\n%s", strings.TrimSpace(string(output)))
		}
	}
	return nil
}

func BindCommand(e Env, reg *ipc.Registry, family string, args []string, out, stderr io.Writer) int {
	err := bindCommand(e, reg, family, args, out, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "inir bind:", err)
		return 1
	}
	return 0
}

func bindCommand(e Env, reg *ipc.Registry, family string, args []string, out, stderr io.Writer) error {
	dir := filepath.Join(e.home("XDG_CONFIG_HOME", ".config"), "niri")
	mode := "preview"
	if len(args) == 0 {
		fmt.Fprintln(out, "Usage: inir bind [--add] <keys> <call…>\n       inir bind --remove <keys> | --list | --examples [iris|ii|waffle|all]")
		return nil
	}
	switch args[0] {
	case "--examples":
		if len(args) > 2 {
			return errors.New("usage: inir bind --examples [family]")
		}
		if len(args) == 2 {
			family = args[1]
		}
		printBindExamples(out, family, readBinds(dir))
		return nil
	case "--add", "--remove", "--list":
		mode = strings.TrimPrefix(args[0], "--")
		args = args[1:]
	}
	comp := Compositor(e)
	if comp != "" && comp != "niri" {
		return fmt.Errorf("currently edits Niri KDL only. Use %s native shortcuts or compositor Settings", comp)
	}
	file := bindFile(dir)
	actual := file
	if _, err := os.Lstat(file); err == nil {
		var resolveErr error
		actual, resolveErr = filepath.EvalSymlinks(file)
		if resolveErr != nil {
			return resolveErr
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	entry, err := integrationSnapshot(actual)
	if err != nil {
		return err
	}
	rest, lines, err := bindBlock(string(entry.data))
	if err != nil {
		return err
	}
	if mode == "list" {
		if len(args) != 0 {
			return errors.New("usage: inir bind --list")
		}
		if len(lines) == 0 {
			fmt.Fprintf(out, "No binds added with inir bind yet (%s).\n", file)
		} else {
			fmt.Fprintln(out, strings.Join(lines, "\n"))
		}
		return nil
	}
	if len(args) == 0 || !bindKeys.MatchString(args[0]) {
		return errors.New("expected Niri keys (e.g. Mod+O, Mod+Shift+S, XF86AudioMute)")
	}
	keys := args[0]
	want := bindNorm(keys)
	kept := make([]string, 0, len(lines)+1)
	for _, line := range lines {
		if bindNorm(bindLineKey(line)) != want {
			kept = append(kept, line)
		}
	}
	if mode == "remove" {
		if len(args) != 1 || len(kept) == len(lines) {
			return fmt.Errorf("no bind for %s in your block", keys)
		}
		if err := bindWrite(e, entry, rest, kept); err != nil {
			return err
		}
		fmt.Fprintf(out, "Removed %s. Whatever iNiR binds there by default is back.\n", keys)
		return nil
	}
	if len(args) < 2 {
		return errors.New("usage: inir bind [--add] <keys> <call…>")
	}
	if err := checkBindCall(reg, args[1:], stderr); err != nil {
		return err
	}
	line, err := bindLine(keys, args[1:])
	if err != nil {
		return err
	}
	var existing []existingBind
	for _, b := range readBinds(dir) {
		if bindNorm(b.key) == want && b.text != line {
			existing = append(existing, b)
		}
	}
	if mode == "preview" {
		fmt.Fprintln(out, line)
		if len(existing) != 0 {
			fmt.Fprintf(out, "\n%s already does something:\n", keys)
			for _, b := range existing {
				fmt.Fprintf(out, "  %s:%d: %s\n", b.file, b.line, b.text)
			}
			fmt.Fprintln(out, "Adding it replaces that (a bind in your block wins).")
		}
		fmt.Fprintf(out, "\nSave it with: inir bind --add %s %s\n", keys, strings.Join(args[1:], " "))
		return nil
	}
	if err := bindWrite(e, entry, rest, append(kept, line)); err != nil {
		return err
	}
	fmt.Fprintln(out, "Added:", line)
	if len(existing) != 0 {
		fmt.Fprintln(out, "It replaces:", existing[0].text)
	}
	fmt.Fprintf(out, "Saved in %s. Niri picks it up now.\n", file)
	return nil
}

func printBindExamples(out io.Writer, family string, existing []existingBind) {
	if family == "" {
		family = "ii"
	}
	var free, have []string
	for _, row := range strings.Split(bindExamples, "\n") {
		p := strings.Split(row, "|")
		if family != "all" && p[3] != "all" && !slices.Contains(strings.Fields(p[3]), family) {
			continue
		}
		line, _ := bindLine(p[0], strings.Fields(p[1]))
		spawn := line[strings.Index(line, "spawn "):strings.LastIndex(line, " }")]
		bound := ""
		taken := false
		for _, b := range existing {
			if strings.Contains(b.text, spawn) {
				bound = b.key
				break
			}
			taken = taken || bindNorm(b.key) == bindNorm(p[0])
		}
		if bound != "" {
			have = append(have, fmt.Sprintf("  %-22s %-30s %s", bound, p[1], p[2]))
		} else if taken {
			free = append(free, fmt.Sprintf("  %-50s %s (%s is taken)", "inir bind --add <keys> "+p[1], p[2], p[0]))
		} else {
			free = append(free, fmt.Sprintf("  %-50s %s", "inir bind --add "+p[0]+" "+p[1], p[2]))
		}
	}
	fmt.Fprintf(out, "Binds for %s.\n", family)
	if len(free) != 0 {
		fmt.Fprintln(out, "\nNot on a key yet:\n"+strings.Join(free, "\n"))
	}
	if len(have) != 0 {
		fmt.Fprintln(out, "\nAlready on a key:\n"+strings.Join(have, "\n"))
	}
	fmt.Fprintln(out, "\nAny other call works the same way; tab completion lists them all.")
}

const bindExamples = `Mod+O|orbit toggle|Orbit: every workspace and window, and a search|iris ii
Mod+Space|iris spotlight|Spotlight: apps, files, actions and settings|iris
Mod+A|iris focus toggle|The Focus panel on the left|iris
Mod+N|iris today toggle|The Today panel on the right|iris
Mod+S|iris controlCenter toggle|The Control Center|iris
Mod+M|iris page media|The Island on the player|iris
Mod+D|iris dock toggle|Show or hide the Dock|iris
Mod+Comma|iris settings general|iRiS Settings|iris
Mod+E|iris edit toggle|Customize iRiS where it is|iris
Mod+Tab|overview toggle|The overview|ii
Mod+A|sidebarLeft toggle|Left sidebar: AI chat and apps|ii
Mod+N|sidebarRight toggle|Right sidebar: toggles, notes and settings|ii
Mod+Slash|cheatsheet toggle|Keyboard shortcuts|ii
Mod+Space|search toggle|Start menu and search|waffle
Mod+A|wactionCenter toggle|Action center|waffle
Mod+N|wnotificationCenter toggle|Notification center|waffle
Mod+W|wwidgets toggle|Widgets|waffle
Mod+V|clipboard toggle|Clipboard history|all
Mod+Shift+S|region screenshot|Screenshot a region|all
Mod+Shift+T|region ocr|Copy the text in a region|all
Mod+Shift+R|region record|Record a region|all
Mod+Alt+L|colorMode set toggle|Light or dark|all
Mod+F12|gamemode toggle|Game mode|all
Mod+Shift+Escape|session toggle|Power menu|all
Mod+Alt+Space|mpris playPause|Play or pause|all
XF86AudioRaiseVolume|audio volumeUp|Louder|all
XF86AudioLowerVolume|audio volumeDown|Quieter|all`
