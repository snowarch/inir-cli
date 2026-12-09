package deps

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRepositoryClassification(t *testing.T) {
	for _, distro := range []string{"arch", "fedora", "debian", "ubuntu", "void", "aerynos"} {
		t.Run(distro, func(t *testing.T) {
			sys := System{Query: func(name string, args ...string) (string, int) {
				joined := strings.Join(args, " ")
				switch name {
				case "pacman":
					switch args[0] {
					case "-T":
						return "new\nabsent\n", 127
					case "-Sl":
						return "extra new 1.0\n", 0
					case "-Sg":
						return "", 0
					}
				case "dnf":
					if strings.Contains(joined, "--installed") {
						return "present\n", 0
					}
					return "new\n", 0
				case "dpkg-query":
					return "present\tii \n", 1
				case "apt-cache":
					return "present:\n  Candidate: (none)\nnew:\n  Candidate: 1.0\nabsent:\n  Candidate: (none)\n", 0
				case "xbps-query":
					pkg := args[len(args)-1]
					if args[0] == "-p" && pkg == "present" {
						return "installed\n", 0
					}
					if args[0] == "-R" && pkg == "new" {
						return pkg + "-1.0_1", 0
					}
					return "", 2
				case "moss":
					if args[2] == "--installed" {
						return "\x1b[1mpresent\x1b[0m 1.0 - installed\n", 0
					}
					return "new 1.0 - candidate\n", 0
				}
				t.Fatalf("unexpected query %s %s", name, joined)
				return "", 1
			}}
			got, err := ClassifyRepository(sys, distro, []string{"present", "new", "absent", "new"})
			want := []RepositoryEntry{{"installed", "present"}, {"available", "new"}, {"missing", "absent"}, {"available", "new"}}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("%v, %v", got, err)
			}
		})
	}
}

func TestRepositoryErrorsAreNotAvailability(t *testing.T) {
	for _, distro := range Distros {
		codes := []int{2, 124, 127}
		if distro == "void" {
			codes = []int{1, 5, 13, 124, 127}
		}
		for _, code := range codes {
			if _, err := ClassifyRepository(System{Query: func(string, ...string) (string, int) { return "", code }}, distro, []string{"jq"}); err == nil {
				t.Fatalf("%s exit %d accepted", distro, code)
			}
		}
	}
	for _, distro := range []string{"aerynos", "arch"} {
		sys := System{Query: func(string, ...string) (string, int) {
			if distro == "arch" {
				return "unexpected", 127
			}
			return "", 0
		}}
		if _, err := ClassifyRepository(sys, distro, []string{"jq"}); err == nil {
			t.Fatalf("%s invalid index accepted", distro)
		}
	}
	for _, pkg := range []string{"--root=/tmp", "pkg;touch", "x\ny", ""} {
		if _, err := ClassifyRepository(System{}, "arch", []string{pkg}); err == nil {
			t.Fatalf("accepted %q", pkg)
		}
	}
}

func TestVoidRequiresConfiguredPackage(t *testing.T) {
	for _, state := range []string{"unpacked", "half-removed"} {
		sys := System{Query: func(name string, args ...string) (string, int) {
			if name != "xbps-query" {
				t.Fatalf("unexpected command %s", name)
			}
			if args[0] == "-R" {
				return "jq-1.8_1\n", 0
			}
			if args[1] != "state" {
				t.Fatalf("installation query must check state: %v", args)
			}
			return state + "\n", 0
		}}
		got, err := ClassifyRepository(sys, "void", []string{"jq"})
		if err != nil || !reflect.DeepEqual(got, []RepositoryEntry{{"available", "jq"}}) {
			t.Fatalf("%s: %v, %v", state, got, err)
		}
	}
}

func TestPackageExitAndSkip(t *testing.T) {
	bin := t.TempDir()
	var output bytes.Buffer
	for _, name := range []string{"sudo", "apt-get"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 53\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	t.Setenv("USE_ELEVATE", "false")
	t.Setenv("SKIP_ALLDEPS", "false")
	if code := RunPackageCommand(context.Background(), "auto", []string{"apt-get", "install", "pkg"}, nil, &output, &output); code != 53 {
		t.Fatalf("native exit = %d: %s", code, output.String())
	}
	t.Setenv("SKIP_ALLDEPS", "true")
	for _, args := range [][]string{{"apt-get", "-y", "install", "pkg"}, {"pacman", "-U", "/tmp/a.pkg"}, {"dpkg", "--install", "/tmp/a.deb"}, {"moss", "pkg", "add", "pkg"}} {
		if code := RunPackageCommand(context.Background(), "auto", args, nil, &output, &output); code != 1 {
			t.Fatalf("skip %v = %d", args, code)
		}
	}
	if code := RunPackageCommand(context.Background(), "auto", []string{"sh", "-c", "true"}, nil, &output, &output); code != 2 {
		t.Fatal(code)
	}
	if shellArg("a'b;$HOME") != "'a'\\''b;$HOME'" {
		t.Fatal("unsafe su quoting")
	}
}

func TestTransactionRequiresInstalledPostcondition(t *testing.T) {
	var ran []string
	sys := fake(map[string]bool{}, map[string]bool{"fish": true}, &ran)
	sys.Run = func(string, ...string) error { return nil }
	m, _ := ManagerFor("debian", sys)
	if err := m.InstallPackages(Steps{Install: []string{"fish"}}, true); err == nil {
		t.Fatal("false successful install accepted")
	}
}
