package session

import (
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var environmentName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func environmentDelta(before, after Env) (string, error) {
	var records []string
	for k := range before {
		if !after.Has(k) {
			if !environmentName.MatchString(k) {
				return "", fmt.Errorf("invalid environment name %q", k)
			}
			records = append(records, k)
		}
	}
	for k, v := range after {
		if old, ok := before[k]; ok && old == v {
			continue
		}
		if !environmentName.MatchString(k) || strings.ContainsRune(v, 0) {
			return "", fmt.Errorf("invalid environment value for %s", k)
		}
		records = append(records, k+"="+v)
	}
	sort.Strings(records)
	return strings.Join(append(records, ""), "\x00") + "\x00", nil
}

func LaunchEnvironmentCommand(e Env, args []string, out, errOut io.Writer) int {
	if len(args) == 1 && args[0] == "--probe" {
		fmt.Fprintln(out, "launch-environment-v1")
		return 0
	}
	if len(args) != 3 {
		fmt.Fprintln(errOut, "launch-environment: expected QS PAYLOAD LAUNCHER")
		return 2
	}
	qs, err := filepath.Abs(args[0])
	dir, launcher := args[1], args[2]
	if err != nil || !executable(qs) || !filepath.IsAbs(dir) || !isFile(filepath.Join(dir, "shell.qml")) || !filepath.IsAbs(launcher) || !executable(launcher) {
		fmt.Fprintln(errOut, "launch-environment: invalid runtime, payload or launcher")
		return 1
	}
	cli, err := os.Executable()
	if err != nil {
		fmt.Fprintln(errOut, "launch-environment:", err)
		return 1
	}
	before := maps.Clone(e)
	Prepare(e, qs, dir, cli, launcher, NewSystemd(runtimeDirOf(e)))
	delta, err := environmentDelta(before, e)
	if err == nil {
		_, err = io.WriteString(out, delta)
	}
	if err != nil {
		fmt.Fprintln(errOut, "launch-environment:", err)
		return 1
	}
	return 0
}
