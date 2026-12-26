package deps

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func TestCatalogManagers(t *testing.T) {
	has := func(name string) bool {
		return name == "xbps-query" || name == "xbps-install" || name == "xbps-remove" || name == "apt" || name == "yay"
	}
	if CatalogManager(has) != "xbps" || CatalogAUR(has) != "yay" {
		t.Fatal("manager ordering")
	}
	if CatalogManager(func(string) bool { return false }) != "unknown" {
		t.Fatal("missing manager")
	}
}
func TestCatalogInstalledAndSearch(t *testing.T) {
	var got []string
	sys := System{Query: func(name string, args ...string) (string, int) {
		got = append([]string{name}, args...)
		switch name {
		case "xbps-query":
			if args[0] == "-l" {
				return "ii my-app-1.2_3 description\nuu absent-1_1 ignored\n", 0
			}
			return "[*] my-app-1.2_3 Description here\n[-] other-name-2.0_1 Other\n", 0
		case "flatpak":
			return "org.example.App\n", 0
		case "moss":
			if args[len(args)-1] == "--installed" {
				return "\x1b[32mfoo\x1b[0m 1-2 - installed\n", 0
			}
			return "foo 1-2 - installed\nfoobar 2-1 - new\nother 1-1 - Other\n", 0
		case "dpkg":
			return "foo install\nbar deinstall\n", 0
		case "pacman":
			return "extra/foo 1 [installed]\n    desc\n", 0
		}
		return "", 1
	}}
	var out bytes.Buffer
	if err := CatalogInstalled(sys, "xbps", true, &out); err != nil || out.String() != "my-app\n---FLATPAK---\norg.example.App\n" {
		t.Fatalf("%q %v", out.String(), err)
	}
	out.Reset()
	if err := CatalogInstalled(sys, "apt", false, &out); err != nil || out.String() != "foo\n" {
		t.Fatalf("%q %v", out.String(), err)
	}
	out.Reset()
	if err := CatalogSearch(sys, func(s string) bool { return s == "xbps-query" }, false, "my-app", &out); err != nil || !strings.Contains(out.String(), "__ROW__\txbps\t*\tmy-app\t1.2_3\tDescription here\n") {
		t.Fatalf("%q %v", out.String(), err)
	}
	if !reflect.DeepEqual(got, []string{"xbps-query", "-Rs", "--", "my-app"}) {
		t.Fatal(got)
	}
	out.Reset()
	if err := CatalogSearch(sys, func(s string) bool { return s == "moss" }, false, "foo", &out); err != nil || out.String() != "__ROW__\tmoss\t*\tfoo\t1-2\tinstalled\n__ROW__\tmoss\t \tfoobar\t2-1\tnew\n" {
		t.Fatalf("%q %v", out.String(), err)
	}
	out.Reset()
	if err := CatalogSearch(sys, func(s string) bool { return s == "pacman" }, true, "-bad", &out); err != nil || !reflect.DeepEqual(got, []string{"pacman", "-Qs", "--", "-bad"}) {
		t.Fatalf("literal query: %v %v", got, err)
	}
}

func TestCatalogSearchPutsTheNameFirst(t *testing.T) {
	lines := nearestFirst("aur/dot-git 1 (+5 0.00)\n    Based on foo\naur/foo 9 (+1 0.00)\n    Another\ncore/foo-tools 2\n    Tools\nfast/foo 1 [installed]\n    It\nextra/foo 1\n    It\n", "Foo", 4)
	want := []string{"fast/foo 1 [installed]", "    It", "core/foo-tools 2", "    Tools"}
	if !reflect.DeepEqual(lines, want) {
		t.Fatalf("%q", lines)
	}
}
