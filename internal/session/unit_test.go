package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func unitWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}
func unitRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
func unitFixture(t *testing.T) ServiceUnit {
	t.Helper()
	d := t.TempDir()
	u := ServiceUnit{Asset: filepath.Join(d, "repo/assets/inir.service"), UserDir: filepath.Join(d, "config/systemd/user"), Launcher: filepath.Join(d, "bin/inir"), Mode: "repo-copy"}
	unitWrite(t, u.Asset, "[Service]\nExecStart=/usr/bin/inir run --session\nExecStopPost=-/usr/bin/inir cleanup-orphans\nKillMode=process\n")
	return u
}
func TestServiceUnitTransitions(t *testing.T) {
	u := unitFixture(t)
	original := unitRead(t, u.Asset)
	check := func(want bool) {
		t.Helper()
		if got, err := u.NeedsSync(); err != nil || got != want {
			t.Fatalf("NeedsSync=%v, %v; want %v", got, err, want)
		}
		if got, err := u.Sync(); err != nil || got != want {
			t.Fatalf("Sync=%v, %v; want %v", got, err, want)
		}
	}
	check(true)
	check(false)
	if got := unitRead(t, u.Path()); !strings.Contains(got, "ExecStart="+u.Launcher+" run --session") {
		t.Fatal(got)
	}
	info, _ := os.Stat(u.Path())
	check(false)
	after, _ := os.Stat(u.Path())
	if !os.SameFile(info, after) {
		t.Fatal("rewrote identical unit")
	}
	u.Mode = "repo-link"
	check(true)
	check(false)
	if target, err := os.Readlink(u.Path()); err != nil || target != u.Asset {
		t.Fatalf("unit link: %s %v", target, err)
	}
	if !strings.Contains(unitRead(t, u.override()), "ExecStart="+u.Launcher+" run --session") {
		t.Fatal("override missing launcher")
	}
	u.Mode = "repo-copy"
	check(true)
	check(false)
	if _, err := os.Readlink(u.Path()); err == nil {
		t.Fatal("repo-copy remained a link")
	}
	if _, err := os.Stat(u.override()); !os.IsNotExist(err) {
		t.Fatal("managed override remained")
	}
	if unitRead(t, u.Asset) != original {
		t.Fatal("modified repository asset")
	}
	u.Mode = "package-managed"
	check(false)
}
func TestServiceUnitProtectedFiles(t *testing.T) {
	for _, mode := range []string{"mask", "personal-override", "external-link", "package"} {
		t.Run(mode, func(t *testing.T) {
			u := unitFixture(t)
			if err := os.MkdirAll(u.UserDir, 0755); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "mask":
				if err := os.Symlink("/dev/null", u.Path()); err != nil {
					t.Fatal(err)
				}
			case "personal-override":
				u.Mode = "repo-link"
				unitWrite(t, u.override(), "[Service]\nEnvironment=MY_VALUE=1\n")
			case "external-link":
				target := filepath.Join(t.TempDir(), "outside")
				unitWrite(t, target, "external file")
				if err := os.Symlink(target, u.Path()); err != nil {
					t.Fatal(err)
				}
				if changed, err := u.Sync(); err != nil || !changed {
					t.Fatalf("%v %v", changed, err)
				}
				if unitRead(t, target) != "external file" {
					t.Fatal("followed old unit link")
				}
				return
			case "package":
				u.Mode = "package-managed"
				if changed, err := u.Sync(); err != nil || changed {
					t.Fatalf("%v %v", changed, err)
				}
				if _, err := os.Stat(u.Path()); !os.IsNotExist(err) {
					t.Fatal("created shadow unit")
				}
				return
			}
			if _, err := u.Sync(); err == nil {
				t.Fatal("overwrote protected file")
			}
			if mode == "mask" {
				if target, _ := os.Readlink(u.Path()); target != "/dev/null" {
					t.Fatal("unmasked")
				}
			}
			if mode == "personal-override" {
				if !strings.Contains(unitRead(t, u.override()), "MY_VALUE=1") {
					t.Fatal("lost personal override")
				}
				if _, err := os.Stat(u.Path()); !os.IsNotExist(err) {
					t.Fatal("partially installed linked unit")
				}
			}
		})
	}
}
func TestServiceWants(t *testing.T) {
	u := unitFixture(t)
	if _, err := u.Sync(); err != nil {
		t.Fatal(err)
	}
	d := filepath.Join(u.UserDir, "graphical-session.target.wants")
	if err := os.MkdirAll(d, 0755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(d, "inir.service")
	if err := os.Symlink(u.Path(), stale); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "bin")
	unitWrite(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\n[ \"$*\" = '--user daemon-reload' ]\n")
	if err := os.Chmod(filepath.Join(bin, "systemctl"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	sd := &Systemd{probed: true, usable: true}
	units := []string{"niri.service", "hyprland-session.target"}
	if changed, err := sd.WantsChanges(u.UserDir, u.Path(), units, false); err != nil || !changed {
		t.Fatalf("%v %v", changed, err)
	}
	if _, err := os.Lstat(stale); err != nil {
		t.Fatal("diagnostic mutated wiring")
	}
	if err := sd.SyncWants(u.UserDir, u.Path(), units, false); err != nil {
		t.Fatal(err)
	}
	if changed, err := sd.WantsChanges(u.UserDir, u.Path(), units, false); err != nil || changed {
		t.Fatalf("%v %v", changed, err)
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatal("stale link remains")
	}
	for _, unit := range units {
		if p, err := os.Readlink(filepath.Join(u.UserDir, unit+".wants", "inir.service")); err != nil || p != u.Path() {
			t.Fatalf("%s %v", p, err)
		}
	}
	unitWrite(t, stale, "personal content")
	if err := sd.SyncWants(u.UserDir, u.Path(), units, false); err == nil {
		t.Fatal("accepted non-link")
	}
	if unitRead(t, stale) != "personal content" {
		t.Fatal("lost user file")
	}
}
func TestStartServicePostconditions(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		ok      bool
		invoked bool
	}{
		{"active", true, true}, {"skipped", false, true}, {"wrong-kill-mode", false, false}, {"error", false, true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			d := t.TempDir()
			bin := filepath.Join(d, "bin")
			script := `#!/bin/sh
set -eu
case "$2" in
show)
 case "$*" in
 *KillMode*) [ "$MODE" != wrong-kill-mode ] && printf 'LoadState=loaded\nKillMode=process\n' || printf 'LoadState=loaded\nKillMode=control-group\n';;
 *) [ "$MODE" = active ] && printf 'ActiveState=active\nMainPID=123\nResult=success\n' || printf 'ActiveState=inactive\nMainPID=0\nResult=exec-condition\n';;
 esac;;
restart) touch "$MARKER"; [ "$MODE" != error ];;
*) exit 1;;
esac
`
			p := filepath.Join(bin, "systemctl")
			unitWrite(t, p, script)
			if err := os.Chmod(p, 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			t.Setenv("MODE", tc.mode)
			marker := filepath.Join(d, "invoked")
			t.Setenv("MARKER", marker)
			sd := &Systemd{probed: true, usable: true}
			if err := sd.StartService("restart"); (err == nil) != tc.ok {
				t.Fatalf("%v", err)
			}
			_, err := os.Stat(marker)
			if (err == nil) != tc.invoked {
				t.Fatal("unexpected restart invocation")
			}
		})
	}
}

func TestDisableService(t *testing.T) {
	for _, mode := range []string{"success", "stop-failed", "still-running", "personal-file", "external-dir", "missing-unit", "reload-failed"} {
		t.Run(mode, func(t *testing.T) {
			u := unitFixture(t)
			if _, err := u.Sync(); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(u.UserDir, "niri.service.wants")
			if mode == "external-dir" {
				external := t.TempDir()
				if err := os.Symlink(external, dir); err != nil {
					t.Fatal(err)
				}
			} else if err := os.MkdirAll(dir, 0755); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(dir, "inir.service")
			if mode == "personal-file" {
				unitWrite(t, link, "personal")
			} else if err := os.Symlink(u.Path(), link); err != nil {
				t.Fatal(err)
			}
			personal := filepath.Join(u.UserDir, "inir.service.d", "personal.conf")
			unitWrite(t, personal, "[Service]\nNice=5\n")
			bin := filepath.Join(t.TempDir(), "bin", "systemctl")
			unitWrite(t, bin, `#!/bin/sh
set -eu
case "$2" in
show)
 if [ "$MODE" = missing-unit ]; then printf 'LoadState=not-found\nActiveState=inactive\nMainPID=0\n';
 elif [ -f "$MARKER" ] && [ "$MODE" != still-running ]; then printf 'LoadState=loaded\nActiveState=inactive\nMainPID=0\n';
 else printf 'LoadState=loaded\nActiveState=active\nMainPID=123\n'; fi;;
stop) touch "$MARKER"; [ "$MODE" != stop-failed ];;
daemon-reload) [ "$MODE" != reload-failed ];;
*) exit 1;;
esac
`)
			if err := os.Chmod(bin, 0755); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(t.TempDir(), "stop")
			t.Setenv("MARKER", marker)
			t.Setenv("MODE", mode)
			t.Setenv("PATH", filepath.Dir(bin)+":"+os.Getenv("PATH"))
			sd := &Systemd{probed: true, usable: true}
			changed, err := sd.DisableService(u.UserDir)
			ok := mode == "success" || mode == "missing-unit"
			if (err == nil) != ok || changed != ok {
				t.Fatalf("changed=%v err=%v", changed, err)
			}
			_, linkErr := os.Lstat(link)
			if os.IsNotExist(linkErr) != (ok || mode == "reload-failed") {
				t.Fatalf("link: %v", linkErr)
			}
			_, stopErr := os.Stat(marker)
			if (stopErr == nil) != (mode != "missing-unit" && mode != "personal-file" && mode != "external-dir") {
				t.Fatalf("stop: %v", stopErr)
			}
			if unitRead(t, personal) != "[Service]\nNice=5\n" || !isFile(u.Path()) {
				t.Fatal("unit or personal drop-in changed")
			}
			if ok {
				if changed, err := sd.DisableService(u.UserDir); changed || err != nil {
					t.Fatalf("repeat: %v %v", changed, err)
				}
			}
		})
	}
}

func TestLegacyPinMigration(t *testing.T) {
	u := unitFixture(t)
	if _, err := u.Sync(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(u.UserDir, "inir.service.d", "compositor.conf")
	unitWrite(t, path, "[Unit]\nRequisite=niri.service\nAfter=personal.service\n")
	if changed, err := u.NeedsSync(); err != nil || !changed {
		t.Fatalf("%v %v", changed, err)
	}
	if changed, err := u.Sync(); err != nil || !changed {
		t.Fatalf("%v %v", changed, err)
	}
	if got := unitRead(t, path); got != "[Unit]\nAfter=personal.service\n" {
		t.Fatal(got)
	}
	if changed, err := u.NeedsSync(); err != nil || changed {
		t.Fatalf("%v %v", changed, err)
	}
}

func TestPruneDoesNotEnable(t *testing.T) {
	u := unitFixture(t)
	if _, err := u.Sync(); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(u.UserDir, "graphical-session.target.wants", "inir.service")
	if err := os.MkdirAll(filepath.Dir(stale), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(u.Path(), stale); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := filepath.Join(bin, "systemctl")
	unitWrite(t, script, "#!/bin/sh\n[ \"$*\" = '--user daemon-reload' ]\n")
	if err := os.Chmod(script, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	sd := &Systemd{probed: true, usable: true}
	if err := sd.PruneWants(u.UserDir, u.Path(), []string{"niri.service"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatal("obsolete link remained")
	}
	if _, err := os.Lstat(filepath.Join(u.UserDir, "niri.service.wants", "inir.service")); !os.IsNotExist(err) {
		t.Fatal("service was enabled by pruning")
	}
}

func TestManagerSessionRejectsForeignInstance(t *testing.T) {
	sd := &Systemd{probed: true, usable: true, env: map[string]string{"XDG_CURRENT_DESKTOP": "niri", "WAYLAND_DISPLAY": "wayland-0", "NIRI_SOCKET": "/tmp/main"}}
	for _, e := range []Env{{"XDG_CURRENT_DESKTOP": "niri", "WAYLAND_DISPLAY": "wayland-1", "NIRI_SOCKET": "/tmp/nested"}, {"XDG_CURRENT_DESKTOP": "niri", "WAYLAND_DISPLAY": "wayland-0", "NIRI_SOCKET": "/tmp/nested"}, {"XDG_CURRENT_DESKTOP": "hyprland", "WAYLAND_DISPLAY": "wayland-0"}} {
		if err := MatchManagerSession(e, sd); err == nil {
			t.Fatal("accepted foreign compositor", e)
		}
	}
}

func TestRemoveService(t *testing.T) {
	for _, mode := range []string{"copy", "link", "already-missing", "personal-override", "modified-unit", "modified-managed-override", "external-unit", "external-dropin", "masked", "package", "foreign-provider", "stop-failed", "changed-after-stop", "reload-failed"} {
		t.Run(mode, func(t *testing.T) {
			u := unitFixture(t)
			if mode == "link" || mode == "modified-managed-override" {
				u.Mode = "repo-link"
			}
			if mode != "already-missing" {
				if _, err := u.Sync(); err != nil {
					t.Fatal(err)
				}
			}
			personal := filepath.Join(u.UserDir, "inir.service.d", "personal.conf")
			unitWrite(t, personal, "[Service]\nNice=5\n")
			switch mode {
			case "personal-override":
				unitWrite(t, u.override(), "[Service]\nNice=3\n")
			case "modified-unit":
				unitWrite(t, u.Path(), unitRead(t, u.Path())+"\n[Service]\nNice=2\n")
			case "modified-managed-override":
				unitWrite(t, u.override(), unitRead(t, u.override())+"\nNice=2\n")
			case "external-unit", "masked":
				outside := filepath.Join(t.TempDir(), "service")
				unitWrite(t, outside, "personal service")
				if mode == "masked" {
					outside = "/dev/null"
				}
				if err := os.Remove(u.Path()); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, u.Path()); err != nil {
					t.Fatal(err)
				}
			case "external-dropin":
				outside := t.TempDir()
				if err := os.Rename(filepath.Dir(personal), filepath.Join(outside, "dropins")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(outside, "dropins"), filepath.Dir(personal)); err != nil {
					t.Fatal(err)
				}
				unitWrite(t, u.override(), "[Service]\nNice=3\n")
			case "package":
				u.Mode = "package-managed"
			}
			wantLink := mode != "already-missing"
			link := filepath.Join(u.UserDir, "niri.service.wants", "inir.service")
			if wantLink {
				if err := os.MkdirAll(filepath.Dir(link), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(u.Path(), link); err != nil {
					t.Fatal(err)
				}
			}
			bin := filepath.Join(t.TempDir(), "bin", "systemctl")
			unitWrite(t, bin, `#!/bin/sh
set -eu
case "$2" in
show)
 if [ "$MODE" = foreign-provider ]; then printf 'LoadState=loaded\nFragmentPath=/usr/lib/systemd/user/inir.service\nActiveState=active\nMainPID=123\n';
 elif [ ! -e "$UNIT" ] && [ ! -L "$UNIT" ]; then printf 'LoadState=not-found\nFragmentPath=\nActiveState=inactive\nMainPID=0\n';
 elif [ -f "$MARKER" ]; then printf 'LoadState=loaded\nFragmentPath=%s\nActiveState=inactive\nMainPID=0\n' "$UNIT";
 else printf 'LoadState=loaded\nFragmentPath=%s\nActiveState=active\nMainPID=123\n' "$UNIT"; fi;;
stop)
 touch "$MARKER"
 if [ "$MODE" = changed-after-stop ]; then printf '\nNice=7\n' >> "$UNIT"; fi
 [ "$MODE" != stop-failed ];;
daemon-reload) [ "$MODE" != reload-failed ];;
*) exit 1;;
esac
`)
			if err := os.Chmod(bin, 0755); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(t.TempDir(), "stop")
			t.Setenv("MODE", mode)
			t.Setenv("UNIT", u.Path())
			t.Setenv("MARKER", marker)
			t.Setenv("PATH", filepath.Dir(bin)+":"+os.Getenv("PATH"))
			sd := &Systemd{probed: true, usable: true}
			changed, err := sd.RemoveService(u)
			ok := mode == "copy" || mode == "link" || mode == "already-missing" || mode == "personal-override"
			if (err == nil) != ok || changed != (ok && wantLink) {
				t.Fatalf("changed=%v err=%v", changed, err)
			}
			_, unitErr := os.Lstat(u.Path())
			if os.IsNotExist(unitErr) != ok {
				t.Fatalf("unit: %v", unitErr)
			}
			if unitRead(t, personal) != "[Service]\nNice=5\n" {
				t.Fatal("personal drop-in changed")
			}
			if mode == "personal-override" && unitRead(t, u.override()) != "[Service]\nNice=3\n" {
				t.Fatal("personal override changed")
			}
			if mode == "link" {
				if _, err := os.Lstat(u.override()); !os.IsNotExist(err) {
					t.Fatalf("managed override remains: %v", err)
				}
				if !isFile(u.Asset) {
					t.Fatal("asset removed")
				}
			}
			if ok {
				if changed, err := sd.RemoveService(u); err != nil || changed {
					t.Fatalf("repeat: %v %v", changed, err)
				}
			} else if mode != "stop-failed" && mode != "changed-after-stop" && mode != "reload-failed" {
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatal("unowned service stopped")
				}
				if _, err := os.Lstat(link); err != nil {
					t.Fatal("unowned wiring removed")
				}
			}
		})
	}
}
