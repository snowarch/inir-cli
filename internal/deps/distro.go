package deps

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Distribution is shared by setup, dependency planning and Doctor. Identifying
// an OS never executes os-release or guesses from a foreign package manager.
type Distribution struct {
	Group, ID, Version, Name, Manager string
	Immutable                         bool
}

func DetectDistribution(root string) (Distribution, error) {
	d := Distribution{Group: "unknown", ID: "unknown", Manager: "unknown"}
	data, err := os.ReadFile(filepath.Join(root, "etc/os-release"))
	if os.IsNotExist(err) || (err == nil && len(data) == 0) {
		data, err = os.ReadFile(filepath.Join(root, "usr/lib/os-release"))
	}
	if err != nil && !os.IsNotExist(err) {
		return d, err
	}
	values := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) > 0 && (value[0] == '\'' || value[0] == '"') {
			quote := value[0]
			if len(value) < 2 || value[len(value)-1] != quote {
				return d, fmt.Errorf("invalid os-release value for %s", key)
			}
			value = value[1 : len(value)-1]
			if quote == '"' {
				var b strings.Builder
				for i := 0; i < len(value); i++ {
					if value[i] == '\\' && i+1 < len(value) && strings.ContainsRune("\\\"$`", rune(value[i+1])) {
						i++
					}
					b.WriteByte(value[i])
				}
				value = b.String()
			}
		}
		if strings.ContainsAny(value, "\x00\r\n\t") {
			return d, fmt.Errorf("invalid os-release value for %s", key)
		}
		values[key] = value
	}
	if values["ID"] != "" {
		d.ID = strings.ToLower(values["ID"])
	}
	d.Version, d.Name = values["VERSION_ID"], values["PRETTY_NAME"]
	// ID is authoritative, then its ancestry in declared order. Descriptive
	// text mentioning a different distro cannot change package ownership.
	ids := append([]string{d.ID}, strings.Fields(strings.ToLower(values["ID_LIKE"]))...)
	for _, id := range ids {
		switch id {
		case "aerynos", "serpentos":
			d.Group = "aerynos"
		case "arch", "archlinux", "cachyos", "endeavouros", "manjaro", "garuda", "artix":
			d.Group = "arch"
		case "fedora", "nobara", "ultramarine":
			d.Group = "fedora"
		case "ubuntu", "pop", "linuxmint", "elementary", "zorin", "kubuntu":
			d.Group = "ubuntu"
		case "debian", "devuan", "kali", "mx":
			d.Group = "debian"
		case "opensuse", "opensuse-tumbleweed", "opensuse-leap", "opensuse-microos", "suse":
			d.Group = "opensuse"
		case "void", "gentoo", "nixos", "alpine":
			d.Group = id
		}
		if d.Group != "unknown" {
			break
		}
	}
	if d.Group == "unknown" {
		for _, marker := range []struct{ path, group string }{
			{"etc/arch-release", "arch"}, {"etc/fedora-release", "fedora"}, {"etc/debian_version", "debian"},
			{"etc/SuSE-release", "opensuse"}, {"etc/void-release", "void"}, {"etc/gentoo-release", "gentoo"},
			{"etc/NIXOS", "nixos"}, {"etc/alpine-release", "alpine"}, {".moss", "aerynos"},
		} {
			if _, err := os.Stat(filepath.Join(root, marker.path)); err == nil {
				d.Group = marker.group
				break
			}
		}
	}
	d.Immutable = values["VARIANT_ID"] == "silverblue" || values["VARIANT_ID"] == "kinoite" || strings.Contains(d.ID, "microos")
	if d.Immutable && d.Group == "fedora" {
		d.ID = values["VARIANT_ID"]
	}
	d.Manager = map[string]string{"arch": "pacman", "fedora": "dnf", "debian": "apt", "ubuntu": "apt", "opensuse": "zypper", "void": "xbps", "aerynos": "moss", "gentoo": "emerge", "nixos": "nix", "alpine": "apk"}[d.Group]
	if d.Manager == "" {
		d.Manager = "unknown"
	}
	if d.Immutable && d.Group == "fedora" {
		d.Manager = "rpm-ostree"
	}
	if d.Name == "" {
		d.Name = d.ID
	}
	return d, nil
}
