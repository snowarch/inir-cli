package deps

import (
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

// CatalogManager reports the manager used by the desktop software catalogue.
func CatalogManager(has func(string) bool) string {
	switch {
	case has("pacman"):
		return "pacman"
	case has("xbps-query") && has("xbps-install") && has("xbps-remove"):
		return "xbps"
	case has("apt"):
		return "apt"
	case has("dnf"):
		return "dnf"
	case has("moss"):
		return "moss"
	default:
		return "unknown"
	}
}
func CatalogAUR(has func(string) bool) string {
	for _, helper := range []string{"yay", "paru"} {
		if has(helper) {
			return helper
		}
	}
	return "noaur"
}

// XBPS package versions are name-version_revision; the final separator
// precedes the version, including names that contain hyphens.
func splitXBPSVersion(pkgver string) (string, string, bool) {
	i := strings.LastIndexByte(pkgver, '-')
	if i <= 0 || i == len(pkgver)-1 {
		return "", "", false
	}
	return pkgver[:i], pkgver[i+1:], true
}

func CatalogInstalled(sys System, manager string, flatpak bool, out io.Writer) error {
	var command []string
	switch manager {
	case "pacman":
		command = []string{"pacman", "-Qq"}
	case "xbps":
		command = []string{"xbps-query", "-l"}
	case "apt":
		command = []string{"dpkg", "--get-selections"}
	case "dnf":
		command = []string{"rpm", "-qa", "--qf", "%{NAME}\\n"}
	case "moss":
		command = []string{"moss", "pkg", "list", "--installed"}
	default:
		return fmt.Errorf("unknown package manager")
	}
	text, code := sys.Query(command[0], command[1:]...)
	if code != 0 {
		return fmt.Errorf("%s installed query failed (exit %d)", manager, code)
	}
	for _, line := range strings.Split(ansi.Strip(text), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch manager {
		case "xbps":
			if len(fields) < 2 || fields[0] != "ii" {
				continue
			}
			if name, _, ok := splitXBPSVersion(fields[1]); ok {
				fmt.Fprintln(out, name)
			}
		case "apt":
			if len(fields) >= 2 && fields[1] != "deinstall" {
				fmt.Fprintln(out, fields[0])
			}
		default:
			fmt.Fprintln(out, fields[0])
		}
	}
	if flatpak {
		fmt.Fprintln(out, "---FLATPAK---")
		if text, code := sys.Query("flatpak", "list", "--app", "--columns=application"); code == 0 {
			fmt.Fprint(out, text)
		}
	}
	return nil
}

// nearestFirst orders what pacman or its helper found by how well the name answers the query, the repositories before the
// AUR, once per name, so that a limit never drops the package that was asked for.
func nearestFirst(text, query string, limit int) []string {
	type found struct {
		name  string
		lines []string
		rank  int
	}
	want := strings.ToLower(strings.TrimSpace(query))
	var all []found
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			if len(all) > 0 {
				all[len(all)-1].lines = append(all[len(all)-1].lines, line)
			}
			continue
		}
		repo, rest, _ := strings.Cut(line, "/")
		name, _, _ := strings.Cut(rest, " ")
		rank := 6
		switch lower := strings.ToLower(name); {
		case lower == want:
			rank = 0
		case strings.HasPrefix(lower, want):
			rank = 2
		case strings.Contains(lower, want):
			rank = 4
		}
		if repo == "aur" {
			rank++
		}
		all = append(all, found{name, []string{line}, rank})
	}
	sort.SliceStable(all, func(a, b int) bool { return all[a].rank < all[b].rank })
	// Repositories that carry the same package are listed in the order pacman takes them.
	seen := map[string]bool{}
	lines := []string{}
	for _, item := range all {
		if seen[item.name] {
			continue
		}
		seen[item.name] = true
		if len(lines)+len(item.lines) > limit {
			break
		}
		lines = append(lines, item.lines...)
	}
	return lines
}

var xbpsSearchLine = regexp.MustCompile(`^\[([^]]+)\]\s+(\S+)\s*(.*)$`)

// CatalogSearch keeps the shell's existing search protocol, including
// installed status, result limits and the AUR metadata lines.
func CatalogSearch(sys System, has func(string) bool, installed bool, query string, out io.Writer) error {
	if strings.TrimSpace(query) == "" {
		return nil
	}
	limit := 200
	if installed {
		limit = 100
	}
	switch {
	case has("pacman"):
		cmd, flag := "pacman", "-Ss"
		if installed {
			flag = "-Qs"
		} else if helper := CatalogAUR(has); helper != "noaur" {
			cmd = helper
		}
		text, code := sys.Query(cmd, flag, "--", query)
		if code != 0 && strings.TrimSpace(text) == "" {
			return fmt.Errorf("%s search exit %d", cmd, code)
		}
		fmt.Fprintln(out, strings.Join(nearestFirst(text, query, limit), "\n"))
	case has("xbps-query"):
		flag := "-Rs"
		if installed {
			flag = "-s"
		}
		text, code := sys.Query("xbps-query", flag, "--", query)
		if code != 0 && strings.TrimSpace(text) == "" {
			return fmt.Errorf("xbps search exit %d", code)
		}
		count := 0
		for _, line := range strings.Split(text, "\n") {
			m := xbpsSearchLine.FindStringSubmatch(line)
			if len(m) != 4 {
				continue
			}
			name, version, ok := splitXBPSVersion(m[2])
			if !ok {
				continue
			}
			status := m[1]
			if len(status) > 1 {
				status = status[:1]
			}
			fmt.Fprintf(out, "__ROW__\txbps\t%s\t%s\t%s\t%s\n", status, name, version, m[3])
			count++
			if count >= limit {
				break
			}
		}
	case has("moss"):
		installedText, code := sys.Query("moss", "pkg", "list", "--installed")
		if code != 0 {
			return fmt.Errorf("moss installed query exit %d", code)
		}
		list := map[string]bool{}
		for _, line := range strings.Split(ansi.Strip(installedText), "\n") {
			if f := strings.Fields(line); len(f) > 0 {
				list[f[0]] = true
			}
		}
		text := installedText
		if !installed {
			text, code = sys.Query("moss", "pkg", "list", "--available")
			if code != 0 {
				return fmt.Errorf("moss available query exit %d", code)
			}
		}
		count := 0
		for _, line := range strings.Split(ansi.Strip(text), "\n") {
			if !strings.Contains(strings.ToLower(line), strings.ToLower(query)) {
				continue
			}
			f := strings.Fields(line)
			if len(f) < 2 {
				continue
			}
			status := " "
			if list[f[0]] {
				status = "*"
			}
			desc := strings.TrimSpace(strings.TrimPrefix(strings.Join(f[2:], " "), "-"))
			fmt.Fprintf(out, "__ROW__\tmoss\t%s\t%s\t%s\t%s\n", status, f[0], f[1], desc)
			count++
			if count >= limit {
				break
			}
		}
	default:
		return fmt.Errorf("no supported package manager found")
	}
	return nil
}
