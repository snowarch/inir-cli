package session

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestCksumMatchesPOSIX(t *testing.T) {
	// cksum(1): "" -> 4294967295, "123456789" -> 930766865
	if Cksum(nil) != 4294967295 || Cksum([]byte("123456789")) != 930766865 {
		t.Fatalf("cksum %d %d", Cksum(nil), Cksum([]byte("123456789")))
	}
}

func TestPrepareDefaultsAndOverrides(t *testing.T) {
	home := t.TempDir()
	root = t.TempDir()
	defer func() { root = "" }()
	os.MkdirAll(filepath.Join(root, "usr/share/drirc.d"), 0o755)
	os.WriteFile(filepath.Join(root, "usr/share/drirc.d/00-mesa.conf"), nil, 0o644)
	niri := filepath.Join(home, ".config/niri")
	os.MkdirAll(niri, 0o755)
	os.WriteFile(filepath.Join(niri, "config.kdl"), []byte("environment {\n  QT_QPA_PLATFORM \"wayland\"\n  QT_QPA_PLATFORM \"wayland;xcb\"\n}\n"), 0o644)
	cfgDir := filepath.Join(home, "shell")
	os.MkdirAll(filepath.Join(cfgDir, "scripts"), 0o755)
	os.WriteFile(filepath.Join(cfgDir, "scripts/inir"), nil, 0o755)
	e := Env{"HOME": home, "XDG_RUNTIME_DIR": home, "PATH": "/x", "MALLOC_CONF": "mine", "INIR_CLI_DELEGATED": "1"}
	Prepare(e, "/nonexistent/qs", cfgDir, "/bin/inir", "/l/inir", NewSystemd(home))
	want := map[string]string{
		"QSG_ATLAS_WIDTH": "1024", "MALLOC_CONF": "mine", "QT_QPA_PLATFORM": "wayland;xcb",
		"INIR_CLI": "/bin/inir", "INIR_BASH_LAUNCHER": filepath.Join(cfgDir, "scripts/inir"),
		"DRIRC_CONFIGDIR": filepath.Join(home, "inir/drirc.d"), "ELECTRON_OZONE_PLATFORM_HINT": "auto",
		"XDG_DATA_DIRS": "/usr/local/share:/usr/share",
	}
	for k, v := range want {
		if e[k] != v {
			t.Errorf("%s = %q, want %q", k, e[k], v)
		}
	}
	if e.Has("INIR_CLI_DELEGATED") {
		t.Error("the hand-over marker reached the shell")
	}
	conf, _ := os.ReadFile(filepath.Join(home, "inir/drirc.d/99-inir.conf"))
	if !strings.Contains(string(conf), `executable="inir-shell"`) {
		t.Error("drirc profile misses inir-shell")
	}
}

func TestPrepareJayKeepsItsPrivilegedDisplay(t *testing.T) {
	home := t.TempDir()
	root = t.TempDir()
	defer func() { root = "" }()
	niri := filepath.Join(home, ".config/niri")
	if err := os.MkdirAll(niri, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(niri, "config.kdl"), []byte("environment {\n  QT_QPA_PLATFORM \"wrong\"\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e := Env{"HOME": home, "XDG_RUNTIME_DIR": home, "XDG_CURRENT_DESKTOP": "Jay", "WAYLAND_DISPLAY": "wayland-1.jay", "HYPRLAND_INSTANCE_SIGNATURE": "stale"}
	sd := &Systemd{probed: true, env: map[string]string{"WAYLAND_DISPLAY": "wayland-2", "NIRI_SOCKET": "/stale/niri.sock", "UMBRIEL_SOCKET": "/stale/umbriel.sock"}}
	Prepare(e, "/nonexistent/qs", home, "/bin/inir", "/l/inir", sd)
	if e.Get("WAYLAND_DISPLAY") != "wayland-1.jay" {
		t.Fatalf("Jay display was replaced: %q", e.Get("WAYLAND_DISPLAY"))
	}
	for _, key := range []string{"NIRI_SOCKET", "UMBRIEL_SOCKET", "HYPRLAND_INSTANCE_SIGNATURE"} {
		if e.Has(key) {
			t.Errorf("stale %s reached Jay", key)
		}
	}
	if e.Get("QT_QPA_PLATFORM") == "wrong" {
		t.Error("Niri configuration leaked into Jay")
	}
}

func TestPrepareUsesSelectedCompositor(t *testing.T) {
	for _, tc := range []struct{ desktop, key, value string }{
		{"Hyprland", "HYPRLAND_INSTANCE_SIGNATURE", "hypr-instance"},
		{"umbriel", "UMBRIEL_SOCKET", "/umbriel.sock"},
	} {
		t.Run(tc.desktop, func(t *testing.T) {
			home := t.TempDir()
			root = t.TempDir()
			defer func() { root = "" }()
			niri := filepath.Join(home, ".config/niri")
			if err := os.MkdirAll(niri, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(niri, "config.kdl"), []byte("environment {\n QT_QPA_PLATFORM \"wrong\"\n}\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			e := Env{"HOME": home, "XDG_RUNTIME_DIR": home, "XDG_CURRENT_DESKTOP": tc.desktop, "WAYLAND_DISPLAY": "wayland-2"}
			sys := map[string]string{"WAYLAND_DISPLAY": "wayland-2", "NIRI_SOCKET": "/stale/niri.sock", "UMBRIEL_SOCKET": "/stale/umbriel.sock", "HYPRLAND_INSTANCE_SIGNATURE": "stale-hypr"}
			sys[tc.key] = tc.value
			Prepare(e, "/nonexistent/qs", home, "/bin/inir", "/l/inir", &Systemd{probed: true, env: sys})
			if e.Get("WAYLAND_DISPLAY") != "wayland-2" || e.Get(tc.key) != tc.value {
				t.Fatalf("wrong session: %v", e)
			}
			for _, key := range []string{"NIRI_SOCKET", "UMBRIEL_SOCKET", "HYPRLAND_INSTANCE_SIGNATURE"} {
				if key != tc.key && e.Has(key) {
					t.Errorf("stale %s reached %s", key, tc.desktop)
				}
			}
			if e.Get("QT_QPA_PLATFORM") == "wrong" {
				t.Error("Niri app configuration leaked")
			}
		})
	}
}

func TestJayDisplayUsesOnlyItsOwnSocket(t *testing.T) {
	dir := t.TempDir()
	priv, err := net.Listen("unix", filepath.Join(dir, "wayland-1.jay"))
	if err != nil {
		t.Fatal(err)
	}
	defer priv.Close()
	e := Env{"XDG_RUNTIME_DIR": dir, "XDG_CURRENT_DESKTOP": "Jay", "WAYLAND_DISPLAY": "wayland-1"}
	if JayDisplay(e) != "wayland-1.jay" {
		t.Fatal("missing privileged display")
	}
	e["WAYLAND_DISPLAY"] = "wayland-1.jay"
	if JayDisplay(e) != "wayland-1.jay" {
		t.Fatal("double suffix")
	}
	e["WAYLAND_DISPLAY"] = "wayland-2"
	if JayDisplay(e) != "" {
		t.Fatal("selected another session's display")
	}
	e["WAYLAND_DISPLAY"] = "wayland-1"
	e["XDG_CURRENT_DESKTOP"] = "Hyprland"
	if JayDisplay(e) != "" {
		t.Fatal("Jay display selected outside Jay")
	}
}

func TestGPUPolicyPinsTheIGPU(t *testing.T) {
	home := t.TempDir()
	root = t.TempDir()
	defer func() { root = "" }()
	os.MkdirAll(filepath.Join(home, ".config/inir"), 0o755)
	os.WriteFile(filepath.Join(home, ".config/inir/config.json"), []byte(`{"resources":{"monitorGpu":false}}`), 0o644)
	for card, vga := range map[string]string{"card0": "1", "card1": "0"} {
		dev := filepath.Join(root, "sys/devices/pci0000:00/0000:00:08.1/0000:0"+vga+":00.0")
		os.MkdirAll(dev, 0o755)
		os.WriteFile(filepath.Join(dev, "boot_vga"), []byte(vga+"\n"), 0o644)
		os.MkdirAll(filepath.Join(root, "sys/class/drm", card), 0o755)
		os.Symlink(dev, filepath.Join(root, "sys/class/drm", card, "device"))
	}
	e := Env{"HOME": home, "VDPAU_DRIVER": "va_gl"}
	gpuPolicy(e)
	if e["MESA_VK_DEVICE_SELECT"] != "pci-0000:01:00.0" || e["VDPAU_DRIVER"] != "va_gl" ||
		strings.Contains(e["INIR_SHELL_GPU_POLICY_VARS"], "VDPAU") || !strings.Contains(e["INIR_SHELL_GPU_POLICY_VARS"], "VK_LOADER_DRIVERS_DISABLE") {
		t.Fatalf("%v", e)
	}
}

func TestVideoDecodersAreNamed(t *testing.T) {
	root = t.TempDir()
	defer func() { root = "" }()
	const decoding, encoding = "QT_FFMPEG_DECODING_HW_DEVICE_TYPES", "QT_FFMPEG_ENCODING_HW_DEVICE_TYPES"
	e := Env{decoding: "vaapi", "INIR_SHELL_GPU_POLICY_VARS": "VDPAU_DRIVER"}
	videoDecoders(e)
	if e[decoding] != "vaapi" || e[encoding] != "vaapi,vdpau,vulkan" || e["INIR_SHELL_GPU_POLICY_VARS"] != "VDPAU_DRIVER "+encoding {
		t.Fatalf("%v", e)
	}
	for _, file := range []string{"proc/driver/nvidia/version", "usr/lib/libnvcuvid.so"} {
		os.MkdirAll(filepath.Dir(filepath.Join(root, file)), 0o755)
		e = Env{}
		videoDecoders(e)
		if strings.Contains(e[decoding], "cuda") {
			t.Fatal("CUDA offered without the driver and its decoder library")
		}
		os.WriteFile(filepath.Join(root, file), nil, 0o644)
	}
	e = Env{}
	videoDecoders(e)
	if e[decoding] != "cuda,vaapi,vdpau,vulkan" {
		t.Fatalf("%v", e)
	}
}

func TestCleanupKillsOnlyTheServicesOwn(t *testing.T) {
	proc := t.TempDir()
	add := func(pid int, comm, cmd, cgroup string, ppid int) {
		d := filepath.Join(proc, strconv.Itoa(pid))
		os.MkdirAll(d, 0o755)
		os.WriteFile(filepath.Join(d, "comm"), []byte(comm+"\n"), 0o644)
		os.WriteFile(filepath.Join(d, "cmdline"), []byte(strings.ReplaceAll(cmd, " ", "\x00")), 0o644)
		os.WriteFile(filepath.Join(d, "cgroup"), []byte("0::/user.slice/"+cgroup+"\n"), 0o644)
		os.WriteFile(filepath.Join(d, "stat"), []byte(strconv.Itoa(pid)+" ("+comm+") S "+strconv.Itoa(ppid)+" 0"), 0o644)
	}
	add(9001, "qs", "qs -p /shell", "app.slice/inir.service", 1)               // orphaned shell: killed
	add(9002, "qs", "qs -p /other", "app.slice/foot.scope", 1)                 // another Quickshell: kept
	add(9003, "swayidle", "swayidle -w timeout", "app.slice/inir.service", 1)  // orphaned helper: killed
	add(9004, "swayidle", "swayidle -w timeout", "app.slice/session.scope", 1) // the person's: kept
	add(9005, "awww-daemon", "awww-daemon", "app.slice/inir.service", 1)
	add(9006, "tail", "tail -s 2 --pid=9005 -f /dev/null", "app.slice/inir.service", 1) // watcher of a dead shell: killed
	add(9007, "foot", "foot", "app.slice/foot.scope", 1)
	add(9008, "tail", "tail -s 2 --pid=9007 -f /dev/null", "app.slice/foot.scope", 1) // the person's: kept
	run := t.TempDir()
	os.MkdirAll(filepath.Join(run, "quickshell/by-id/dead"), 0o755)
	os.MkdirAll(filepath.Join(run, "quickshell/by-pid"), 0o755)
	os.Symlink(filepath.Join(run, "quickshell/by-id/dead"), filepath.Join(run, "quickshell/by-pid/999999"))
	var killed []int
	o := Orphans{RuntimeDir: run, ProcRoot: proc, Systemd: NewSystemd(run), Kill: func(pid int, sig syscall.Signal) error {
		if sig == 0 {
			if pid == 999999 {
				return syscall.ESRCH
			}
			return nil
		}
		killed = append(killed, pid)
		return nil
	}}
	// no user manager here: the runit rules, where a helper is the shell's only by its path
	o.Roots = []string{"/shell"}
	o.Cleanup()
	if len(killed) != 2 || killed[0] != 9001 || killed[1] != 9006 {
		t.Fatalf("killed %v, want the orphaned shell and the awww watcher (runit: swayidle names no shell path)", killed)
	}
	if _, err := os.Lstat(filepath.Join(run, "quickshell/by-id/dead")); err == nil {
		t.Error("orphaned instance kept")
	}
}

func TestHelperPatternKnowsTheShellsWatchers(t *testing.T) {
	for cmd, want := range map[string]bool{
		"tail -s 2 --pid=2489 -f /dev/null":         true,
		"nmcli monitor":                             true,
		"tail -f /var/log/pacman.log":               false,
		"tail -s 2 --pid=2489 -f /dev/null --retry": false,
	} {
		if helperPattern.MatchString(cmd) != want {
			t.Errorf("%q matched %v, want %v", cmd, !want, want)
		}
	}
}

func TestResolveCompositorIsolation(t *testing.T) {
	sd := &Systemd{probed: true, env: map[string]string{"XDG_CURRENT_DESKTOP": "jay", "WAYLAND_DISPLAY": "wayland-1"}}
	for _, tc := range []struct {
		env  Env
		want string
	}{
		{Env{}, "jay"},
		{Env{"XDG_CURRENT_DESKTOP": "Hyprland", "WAYLAND_DISPLAY": "wayland-2", "NIRI_SOCKET": "stale"}, "hyprland"},
		{Env{"XDG_CURRENT_DESKTOP": "Umbriel", "NIRI_SOCKET": "stale"}, "umbriel"},
		{Env{"XDG_CURRENT_DESKTOP": "niri", "UMBRIEL_SOCKET": "stale"}, "niri"},
		{Env{"XDG_CURRENT_DESKTOP": "KDE", "NIRI_SOCKET": "stale"}, ""},
		{Env{"WAYLAND_DISPLAY": "wayland-2"}, ""},
	} {
		if got := Compositor(Resolve(tc.env, sd)); got != tc.want {
			t.Errorf("%v: got %q want %q", tc.env, got, tc.want)
		}
	}
}

func TestPrepareDoesNotImportForeignSession(t *testing.T) {
	home := t.TempDir()
	e := Env{"HOME": home, "XDG_RUNTIME_DIR": home, "WAYLAND_DISPLAY": "wayland-9", "XDG_CURRENT_DESKTOP": "niri", "NIRI_SOCKET": "/nested", "QT_SCALE_FACTOR": "2", "QT_FONT_DPI": "192", "GDK_SCALE": "2", "QT_LOGGING_RULES": "mine=true"}
	sd := &Systemd{probed: true, env: map[string]string{"WAYLAND_DISPLAY": "wayland-1", "XDG_CURRENT_DESKTOP": "jay", "NIRI_SOCKET": "/host", "PATH": "/host/bin", "DISPLAY": ":0"}}
	Prepare(e, "/nonexistent/qs", home, "/bin/inir", "", sd)
	if e.Get("NIRI_SOCKET") != "/nested" || e.Get("WAYLAND_DISPLAY") != "wayland-9" || e.Has("DISPLAY") || strings.Contains(e.Get("PATH"), "/host/bin") {
		t.Fatalf("foreign session reached nest: %v", e)
	}
	if e.Get("QT_SCALE_FACTOR") != "1" || e.Get("QT_SCALE_FACTOR_ROUNDING_POLICY") != "RoundPreferFloor" || e.Has("QT_FONT_DPI") || e.Has("GDK_SCALE") {
		t.Fatalf("incorrect scaling: %v", e)
	}
	rules := e.Get("QT_LOGGING_RULES")
	if !strings.HasPrefix(rules, "mine=true;") {
		t.Fatal(rules)
	}
	Prepare(e, "/nonexistent/qs", home, "/bin/inir", "", sd)
	if e.Get("QT_LOGGING_RULES") != rules {
		t.Fatal("duplicated log rules")
	}
}
