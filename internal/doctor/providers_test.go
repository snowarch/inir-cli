package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepairProviderRouting(t *testing.T) {
	for _, mode := range []string{"success", "no-change", "failure", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			e, c := fixture(t)
			e.SetupDir = filepath.Join(e.Home, "setup-root")
			marker := filepath.Join(e.SetupDir, "fixed")
			write(t, filepath.Join(e.SetupDir, "sdata/lib/doctor.sh"), "_doctor_wants() { :; }\n", 0600)
			body := `#!/bin/sh
set -eu
[ "$1" != -y ] || shift
case "$1" in
    doctor)
      printf legacy > legacy-called
      touch fixed
      printf '6 fixed\n' > "${3#--report=}"
      ;;
esac
`
			if mode != "legacy" {
				action := "touch fixed"
				if mode == "no-change" {
					action = ":"
				}
				if mode == "failure" {
					action = "exit 9"
				}
				body += `case "$1" in
    repair-provider)
      [ "$#" = 3 ] && [ "$2" = fonts ] && [ "$3" = 'Roboto Flex' ]
      printf '%s\n' "$@" > called
      ` + action + `
      ;;
esac
`
			}
			write(t, filepath.Join(e.SetupDir, "setup"), body, 0700)
			st := Step{N: 6, ID: "test", Fixer: true, check: func(c *checker, s *step) {
				if exists(marker) {
					s.pass("fixed")
					return
				}
				c.providerMend(s, "missing", "installed", "fonts", "Roboto Flex")
			}}
			before := c.look(st)
			if exists(filepath.Join(e.SetupDir, "called")) {
				t.Fatal("check wrote")
			}
			got := c.repair(st, before, Options{})
			if mode == "success" || mode == "legacy" {
				if got.Status != StatusFixed {
					t.Fatalf("%+v", got)
				}
				if c.look(st).Status != StatusPass {
					t.Fatal("not idempotent")
				}
			} else if got.Status != StatusFail {
				t.Fatalf("false success: %+v", got)
			}
			if mode == "legacy" {
				if !exists(filepath.Join(e.SetupDir, "legacy-called")) {
					t.Fatal("old base fallback missing")
				}
			} else {
				if exists(filepath.Join(e.SetupDir, "legacy-called")) {
					t.Fatal("unexpected whole Bash step")
				}
				data, _ := os.ReadFile(filepath.Join(e.SetupDir, "called"))
				if strings.TrimSpace(string(data)) != "repair-provider\nfonts\nRoboto Flex" {
					t.Fatalf("arguments: %q", data)
				}
			}
		})
	}
}

func TestRetireFailedRuntimeRequiresWorkingFallback(t *testing.T) {
	e, c := fixture(t)
	root := filepath.Join(e.DataHome, "inir/runtime")
	write(t, filepath.Join(root, "bad/bin/qs"), "#!/bin/sh\nexit 1\n", 0700)
	current := filepath.Join(root, "current")
	if err := os.Symlink("bad", current); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(e.Home, "bin")
	write(t, filepath.Join(bin, "qs"), "#!/bin/sh\nexit 1\n", 0700)
	t.Setenv("PATH", bin)
	if err := c.retireFailedRuntime(current, "bad"); err == nil || !isSymlink(current) {
		t.Fatal("removed without fallback")
	}
	write(t, filepath.Join(bin, "qs"), "#!/bin/sh\nexit 0\n", 0700)
	if err := c.retireFailedRuntime(current, "changed"); err == nil || !isSymlink(current) {
		t.Fatal("removed changed link")
	}
	if err := c.retireFailedRuntime(current, "bad"); err != nil {
		t.Fatal(err)
	}
	if exists(current) || !isFile(filepath.Join(root, "bad/bin/qs")) {
		t.Fatal("runtime not preserved")
	}
}
