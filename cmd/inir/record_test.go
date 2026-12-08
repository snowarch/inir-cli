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
	r := &recorder{cfg: map[string]any{"accelerationMode": "software", "videoCodec": "h264_vaapi"}, encoders: map[string]bool{"libx264": true}}
	args := r.args("/tmp/video.mp4", "fixture.monitor", false)
	for _, wanted := range []string{"libx264", "--audio=fixture.monitor", "b=12000k", "crf=21", "48000"} {
		if !slices.Contains(args, wanted) {
			t.Fatalf("missing %s: %v", wanted, args)
		}
	}
	if slices.Contains(args, "-t") || slices.Contains(args, "h264_vaapi") {
		t.Fatalf("unsupported args: %v", args)
	}
	r.cfg["accelerationMode"] = "gpu"
	r.hardware = "/dev/dri/renderD128"
	r.encoders["h264_vaapi"] = true
	r.cfg["videoCodec"] = "libx264"
	args = r.args("video.mp4", "", false)
	for _, wanted := range []string{"h264_vaapi", "-d", "/dev/dri/renderD128", "b=18000k"} {
		if !slices.Contains(args, wanted) {
			t.Fatalf("missing %s: %v", wanted, args)
		}
	}
	if slices.Contains(args, "--pixel-format") {
		t.Fatal("VAAPI got software pixel format")
	}
	if safe := r.args("video.mp4", "", true); !slices.Contains(safe, "crf=23") || !slices.Contains(safe, "libx264") {
		t.Fatalf("fallback: %v", safe)
	}
}
func TestRecorderSessionOwnership(t *testing.T) {
	d := t.TempDir()
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(d, "wf-recorder")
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
