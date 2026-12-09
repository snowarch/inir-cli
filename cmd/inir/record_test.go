package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/snowarch/inir-cli/internal/session"
)

func TestRecorderArgs(t *testing.T) {
	for _, args := range [][]string{{"--region"}, {"--fullscreen", "--region", "0,0 8x8"}, {"--unknown"}} {
		if _, err := parseRecord(args); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	o, err := parseRecord([]string{"--region", "-100,0 128x96", "--sound"})
	if err != nil || !o.sound || o.region != "-100,0 128x96" {
		t.Fatalf("%+v %v", o, err)
	}
	r := &recorder{cfg: map[string]any{"accelerationMode": "software", "videoCodec": "hevc", "qualityPreset": "custom", "bitrateMode": "cbr", "videoBitrateKbps": 8000}, encoders: map[string]bool{"h264_software": true, "hevc": true}}
	args := r.args("/tmp/video.mp4", "device:fixture.monitor")
	for flag, want := range map[string]string{"-o": "/tmp/video.mp4", "-f": "60", "-k": "h264", "-encoder": "cpu", "-bm": "cbr", "-q": "8000", "-a": "device:fixture.monitor", "-ac": "aac", "-ab": "192", "-fm": "vfr"} {
		i := slices.Index(args, flag)
		if i < 0 || i+1 >= len(args) || args[i+1] != want {
			t.Fatalf("%s: want %s, got %v", flag, want, args)
		}
	}
	r.cfg = map[string]any{"videoCodec": "auto", "qualityPreset": "balanced"}
	r.encoders["av1"] = true
	args = r.args("video.mp4", "")
	for flag, want := range map[string]string{"-k": "av1", "-encoder": "gpu", "-bm": "qp", "-q": "high", "-fallback-cpu-encoding": "yes"} {
		i := slices.Index(args, flag)
		if i < 0 || args[i+1] != want {
			t.Fatalf("%s: want %s, got %v", flag, want, args)
		}
	}
	if slices.Contains(args, "-a") {
		t.Fatal("silent recording got audio")
	}
	r.encoders = map[string]bool{"h264_software": true}
	args = r.args("video.mp4", "")
	if args[slices.Index(args, "-encoder")+1] != "cpu" || args[slices.Index(args, "-k")+1] != "h264" {
		t.Fatalf("fallback: %v", args)
	}
	r.cfg["enableFallback"] = false
	args = r.args("video.mp4", "")
	if args[slices.Index(args, "-encoder")+1] != "gpu" {
		t.Fatalf("unexpected CPU fallback: %v", args)
	}
}

func TestRecorderRegion(t *testing.T) {
	for input, want := range map[string]string{"100,200 400x300": "400x300+100+200", "-100,-200 128x96": "128x96+-100+-200"} {
		if got, err := gsrRegion(input); err != nil || got != want {
			t.Fatalf("%q: %q %v", input, got, err)
		}
	}
	for _, input := range []string{"", "0,0 0x50", "0,0 2147483648x50", "0,0 100x100;foo"} {
		if _, err := gsrRegion(input); err == nil {
			t.Fatalf("accepted %q", input)
		}
	}
}

func TestRecorderAudio(t *testing.T) {
	r := &recorder{cfg: map[string]any{"showNotifications": false}, sources: []string{"sink.monitor", "mic"}, system: "sink.monitor", mic: "mic", audioMode: "both"}
	if device, mode := r.audio(true); device != "device:sink.monitor|device:mic" || mode != "both" {
		t.Fatalf("mix: %s %s", device, mode)
	}
	if device, mode := r.audio(false); device != "" || mode != "none" {
		t.Fatalf("silent: %s %s", device, mode)
	}
	r.sources = []string{"mic"}
	if device, mode := r.audio(true); device != "device:mic" || mode != "microphone" {
		t.Fatalf("missing source: %s %s", device, mode)
	}
}

func TestRecorderSessionOwnership(t *testing.T) {
	d := t.TempDir()
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(d, recorderBinary)
	// Linux comm is the invoked executable's basename. Use a copied executable,
	// not a fake procfs or a process on the user's desktop.
	data, err := os.ReadFile(sleep)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, data, 0700); err != nil {
		t.Fatal(err)
	}
	e := session.NewEnv(os.Environ())
	e["XDG_RUNTIME_DIR"] = d
	e["WAYLAND_DISPLAY"] = "probe-a"
	e[recorderMarker] = "1"
	cmd := exec.Command(bin, "30")
	cmd.Env = e.List()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	pid := cmd.Process.Pid
	for i := 0; i < 20 && !recorderOwns(pid, recordSocket(e)); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !slices.Contains(recorderPIDs(e), pid) {
		t.Fatal("owned PID not found")
	}
	// An independently launched GSR, even on the same compositor, is not ours.
	externalEnv := session.NewEnv(e.List())
	delete(externalEnv, recorderMarker)
	external := exec.Command(bin, "30")
	external.Env = externalEnv.List()
	if err := external.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = external.Process.Kill(); _ = external.Wait() }()
	if recorderOwns(external.Process.Pid, recordSocket(e)) || slices.Contains(recorderPIDs(e), external.Process.Pid) {
		t.Fatal("external GSR belongs to iNiR unexpectedly")
	}
	if err := stopRecorder(external.Process.Pid, recordSocket(e)); err == nil {
		t.Fatal("external GSR stopped")
	}
	foreign := session.NewEnv(e.List())
	foreign["WAYLAND_DISPLAY"] = "probe-b"
	if slices.Contains(recorderPIDs(foreign), pid) {
		t.Fatal("foreign PID visible")
	}
	if err := stopRecorder(pid, recordSocket(foreign)); err == nil || !strings.Contains(err.Error(), "another session") {
		t.Fatalf("foreign stop: %v", err)
	}
	if !recorderOwns(pid, recordSocket(e)) {
		t.Fatal("foreign stop killed recorder")
	}
	if err := stopRecorder(pid, recordSocket(e)); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if recorderOwns(pid, recordSocket(e)) {
		t.Fatal("recorder still active")
	}
}
