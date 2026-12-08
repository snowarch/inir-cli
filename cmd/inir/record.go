package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/snowarch/inir-cli/internal/session"
	"golang.org/x/sys/unix"
)

type recordOptions struct {
	region                         string
	sound, fullscreen, stop, probe bool
}

func parseRecord(args []string) (recordOptions, error) {
	var o recordOptions
	for len(args) > 0 {
		a := args[0]
		args = args[1:]
		switch a {
		case "--sound":
			o.sound = true
		case "--fullscreen":
			o.fullscreen = true
		case "--stop":
			o.stop = true
		case "--probe-capabilities":
			o.probe = true
		case "--region":
			if len(args) == 0 || args[0] == "" {
				return o, errors.New("missing region")
			}
			o.region = args[0]
			args = args[1:]
		default:
			return o, fmt.Errorf("unknown recorder option %q", a)
		}
	}
	if o.fullscreen && o.region != "" {
		return o, errors.New("choose fullscreen or region")
	}
	return o, nil
}

type recorder struct {
	e                                session.Env
	cfg                              map[string]any
	encoders                         map[string]bool
	hardware, system, mic, audioMode string
	sources                          []string
	sink, source                     string
	nvidia                           bool
	modules                          []string
	state                            string
}

func recordHome(e session.Env, key, fallback string) string {
	if v := e.Get(key); v != "" {
		return v
	}
	return filepath.Join(e.Get("HOME"), fallback)
}
func newRecorder() *recorder {
	e := session.NewEnv(os.Environ())
	r := &recorder{e: e, cfg: map[string]any{}, state: filepath.Join(recordHome(e, "XDG_STATE_HOME", ".local/state"), "inir")}
	var c struct{ ScreenRecord map[string]any }
	if b, err := os.ReadFile(session.ConfigFile(e)); err == nil && json.Unmarshal(b, &c) == nil && c.ScreenRecord != nil {
		r.cfg = c.ScreenRecord
	}
	return r
}
func value(m map[string]any, k, def string) string {
	if v := m[k]; v != nil {
		return fmt.Sprint(v)
	}
	return def
}
func (r *recorder) v(k, def string) string { return value(r.cfg, k, def) }
func truth(v string) bool {
	switch strings.ToLower(v) {
	case "true", "1", "yes", "on":
		return true
	}
	return false
}
func (r *recorder) output(name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = r.e.List()
	b, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
func (r *recorder) notify(title, body string) {
	if truth(r.v("showNotifications", "true")) {
		_ = r.output("notify-send", title, body, "-a", "Recorder")
	}
}
func charDevice(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}
func (r *recorder) devices() []string {
	out := []string{}
	paths, _ := filepath.Glob("/dev/dri/renderD*")
	for _, p := range paths {
		if charDevice(p) {
			out = append(out, p)
		}
	}
	return out
}
func (r *recorder) detect() {
	r.hardware = r.v("hardwareDevice", "/dev/dri/renderD128")
	if !charDevice(r.hardware) {
		r.hardware = ""
		if d := r.devices(); len(d) > 0 {
			r.hardware = d[0]
		}
	}
	r.encoders = map[string]bool{}
	// One enumeration, rather than starting FFmpeg once for every candidate encoder.
	for _, line := range strings.Split(r.output("ffmpeg", "-hide_banner", "-encoders"), "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && len(f[0]) == 6 {
			r.encoders[f[1]] = true
		}
	}
	r.nvidia = r.output("nvidia-smi") != ""
	r.sink = r.output("pactl", "get-default-sink")
	if r.sink == "" || r.sink == "null" {
		r.sink = ""
		for _, line := range strings.Split(r.output("pactl", "info"), "\n") {
			if v, ok := strings.CutPrefix(line, "Default Sink: "); ok {
				r.sink = strings.TrimSpace(v)
				break
			}
		}
	}
	r.source = r.output("pactl", "get-default-source")
	if r.source == "null" {
		r.source = ""
	}
	r.sources = []string{}
	for _, line := range strings.Split(r.output("pactl", "list", "sources", "short"), "\n") {
		f := strings.Fields(line)
		if len(f) > 1 {
			r.sources = append(r.sources, f[1])
		}
	}
	old := r.v("audioSource", "")
	r.audioMode = r.v("audioMode", "system")
	if _, ok := r.cfg["audioMode"]; !ok && old != "" && !strings.HasSuffix(old, ".monitor") {
		r.audioMode = "microphone"
	}
	switch r.audioMode {
	case "none", "off", "silent":
		r.audioMode = "none"
	case "microphone", "mic", "input":
		r.audioMode = "microphone"
	case "both", "mix", "mixed":
		r.audioMode = "both"
	default:
		r.audioMode = "system"
	}
	r.system = r.v("systemAudioSource", "")
	r.mic = r.v("microphoneSource", "")
	if _, ok := r.cfg["systemAudioSource"]; !ok && strings.HasSuffix(old, ".monitor") {
		r.system = old
	}
	if _, ok := r.cfg["microphoneSource"]; !ok && old != "" && !strings.HasSuffix(old, ".monitor") {
		r.mic = old
	}
	if r.system == "" {
		if r.sink != "" {
			r.system = r.sink + ".monitor"
		} else {
			for _, s := range r.sources {
				if strings.HasSuffix(s, ".monitor") {
					r.system = s
					break
				}
			}
		}
	}
	if r.mic == "" {
		if r.source != "" && !strings.HasSuffix(r.source, ".monitor") {
			r.mic = r.source
		} else {
			for _, s := range r.sources {
				if !strings.HasSuffix(s, ".monitor") {
					r.mic = s
					break
				}
			}
		}
	}
}
func (r *recorder) preferred() string {
	choices := []string{}
	if r.nvidia {
		choices = append(choices, "h264_nvenc", "hevc_nvenc")
	}
	if r.hardware != "" {
		choices = append(choices, "h264_vaapi", "hevc_vaapi")
	}
	choices = append(choices, "h264_nvenc", "libx264")
	for _, c := range choices {
		if r.encoders[c] {
			return c
		}
	}
	return "libx264"
}
func (r *recorder) hasSource(s string) bool {
	for _, v := range r.sources {
		if v == s {
			return true
		}
	}
	return false
}
func (r *recorder) probe() error {
	video, audio := []string{}, []string{}
	va, nv := false, false
	for _, c := range []string{"h264_vaapi", "hevc_vaapi", "vp9_vaapi", "av1_vaapi", "h264_nvenc", "hevc_nvenc", "av1_nvenc", "libx264", "libx265"} {
		if !r.encoders[c] || strings.HasSuffix(c, "_vaapi") && r.hardware == "" {
			continue
		}
		video = append(video, c)
		va = va || strings.HasSuffix(c, "_vaapi")
		nv = nv || strings.HasSuffix(c, "_nvenc")
	}
	for _, c := range []string{"aac", "libopus", "opus"} {
		if r.encoders[c] {
			audio = append(audio, c)
		}
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"videoCodecs": video, "audioCodecs": audio, "audioSources": r.sources, "hardwareDevices": r.devices(), "defaultSink": r.sink, "defaultSource": r.source, "audioMixAvailable": r.hasSource(r.system) && r.hasSource(r.mic), "preferredCodec": r.preferred(), "nvidia": r.nvidia, "vaapiAvailable": va, "nvencAvailable": nv})
}
func (r *recorder) cleanupMix() {
	for i := len(r.modules) - 1; i >= 0; i-- {
		r.output("pactl", "unload-module", r.modules[i])
	}
	r.modules = nil
}
func (r *recorder) mix() string {
	if !r.hasSource(r.system) || !r.hasSource(r.mic) {
		return ""
	}
	name := fmt.Sprintf("inir_recorder_mix_%d_%d", os.Getuid(), os.Getpid())
	load := func(args ...string) bool {
		id := r.output("pactl", append([]string{"load-module"}, args...)...)
		if _, err := strconv.ParseUint(id, 10, 32); err != nil {
			return false
		}
		r.modules = append(r.modules, id)
		return true
	}
	if load("module-null-sink", "sink_name="+name, "rate="+r.v("audioSampleRate", "48000"), "channels=2", "channel_map=front-left,front-right", "sink_properties=device.description=iNiR_Recorder_Mix") &&
		load("module-loopback", "source="+r.system, "sink="+name, "latency_msec=20", "remix=yes") &&
		load("module-loopback", "source="+r.mic, "sink="+name, "latency_msec=20", "remix=yes") {
		for i := 0; i < 20; i++ {
			for _, line := range strings.Split(r.output("pactl", "list", "sources", "short"), "\n") {
				f := strings.Fields(line)
				if len(f) > 1 && f[1] == name+".monitor" {
					return f[1]
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	r.cleanupMix()
	return ""
}
func (r *recorder) audio(sound bool) (string, string) {
	if !sound || r.audioMode == "none" {
		return "", "none"
	}
	s := ""
	switch r.audioMode {
	case "system":
		s = r.system
	case "microphone":
		s = r.mic
	case "both":
		if mix := r.mix(); mix != "" {
			return mix, "both"
		}
		if r.hasSource(r.system) {
			r.notify("Recorder audio fallback", "Could not mix audio. Recording desktop audio only.")
			return r.system, "system"
		}
		s = r.mic
		if r.hasSource(s) {
			r.notify("Recorder audio fallback", "Could not mix audio. Recording microphone only.")
		}
	}
	if !r.hasSource(s) {
		r.notify("Recorder audio fallback", "The selected audio source is unavailable. Recording video without audio.")
		return "", "none"
	}
	if strings.HasSuffix(s, ".monitor") {
		return s, "system"
	}
	return s, "microphone"
}
func (r *recorder) args(file, device string, safe bool) []string {
	codec := r.v("videoCodec", "libx264")
	mode := r.v("accelerationMode", "auto")
	if mode == "cpu" || mode == "software" {
		if codec == "" || strings.HasSuffix(codec, "_vaapi") || strings.HasSuffix(codec, "_nvenc") {
			codec = "libx264"
		}
	} else if codec == "" || codec == "libx264" {
		codec = r.preferred()
	}
	fps := r.v("fps", "60")
	bitrate := r.v("videoBitrateKbps", "12000")
	args := []string{"-f", file, "-r", fps}
	if safe {
		args = append(args, "--pixel-format", "yuv420p")
		if r.encoders["libx264"] {
			args = append(args, "-c", "libx264", "-p", "preset=veryfast", "-p", "crf=23")
		}
	} else {
		hw := strings.HasSuffix(codec, "_vaapi") || strings.HasSuffix(codec, "_nvenc")
		if !hw {
			args = append(args, "--pixel-format", r.v("pixelFormat", "yuv420p"))
		}
		args = append(args, "-c", codec)
		if strings.HasSuffix(codec, "_vaapi") {
			if r.hardware != "" {
				args = append(args, "-d", r.hardware)
			}
			if f := r.v("vaapiFilter", "scale_vaapi=format=nv12:out_range=full"); f != "" {
				args = append(args, "-F", f)
			}
		}
		if hw && (bitrate == "" || bitrate == "12000") {
			bitrate = "18000"
		}
		if bitrate != "" {
			args = append(args, "-p", "b="+bitrate+"k")
		}
		if strings.HasPrefix(codec, "libx264") || strings.HasPrefix(codec, "libx265") {
			for _, p := range []struct{ k, d string }{{"preset", "veryfast"}, {"crf", "21"}} {
				if v := r.v(p.k, p.d); v != "" {
					args = append(args, "-p", p.k+"="+v)
				}
			}
		}
	}
	if device != "" {
		args = append(args, "--audio="+device)
		if b := r.v("audioBackend", ""); b != "" {
			args = append(args, "--audio-backend="+b)
		}
		if c := r.v("audioCodec", "aac"); c != "" {
			args = append(args, "-C", c)
		}
		if b := r.v("audioBitrateKbps", "192"); b != "" {
			args = append(args, "-P", "b="+b+"k")
		}
		args = append(args, "-R", r.v("audioSampleRate", "48000"))
	}
	return args
}
func (r *recorder) focusedOutput() string {
	var b string
	switch session.Compositor(r.e) {
	case "niri":
		b = r.output("niri", "msg", "-j", "focused-output")
		var v struct{ Name string }
		_ = json.Unmarshal([]byte(b), &v)
		return v.Name
	case "umbriel":
		b = r.output("umbriel", "outputs", "--json")
	case "hyprland":
		b = r.output("hyprctl", "monitors", "-j")
	case "jay":
		b = r.output("jay", "--json", "randr", "show")
		var v struct {
			Devices []struct {
				Connectors []struct {
					Name   string
					Output json.RawMessage
				}
			} `json:"drm_devices"`
		}
		if json.Unmarshal([]byte(b), &v) != nil {
			return ""
		}
		names := []string{}
		for _, d := range v.Devices {
			for _, c := range d.Connectors {
				if len(c.Output) > 0 && string(c.Output) != "null" {
					names = append(names, c.Name)
				}
			}
		}
		if len(names) == 1 {
			return names[0]
		}
		return ""
	default:
		return ""
	}
	var v []struct {
		Name    string
		Focused bool
	}
	_ = json.Unmarshal([]byte(b), &v)
	for _, o := range v {
		if o.Focused {
			return o.Name
		}
	}
	return ""
}

func recordSocket(e session.Env) string {
	display := e.Get("WAYLAND_DISPLAY")
	if display == "" {
		return ""
	}
	if filepath.IsAbs(display) {
		return filepath.Clean(display)
	}
	run := e.Get("XDG_RUNTIME_DIR")
	if run == "" {
		run = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	return filepath.Join(run, display)
}
func recorderOwns(pid int, socket string) bool {
	if socket == "" || pid <= 0 {
		return false
	}
	dir := fmt.Sprintf("/proc/%d", pid)
	st, err := os.Stat(dir)
	if err != nil {
		return false
	}
	owner, ok := st.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != uint32(os.Getuid()) {
		return false
	}
	comm, err := os.ReadFile(filepath.Join(dir, "comm"))
	if err != nil || strings.TrimSpace(string(comm)) != "wf-recorder" {
		return false
	}
	data, err := os.ReadFile(filepath.Join(dir, "environ"))
	return err == nil && recordSocket(session.NewEnv(strings.Split(string(data), "\x00"))) == socket
}
func recorderPIDs(e session.Env) []int {
	pids := []int{}
	socket := recordSocket(e)
	dirs, _ := os.ReadDir("/proc")
	for _, d := range dirs {
		pid, err := strconv.Atoi(d.Name())
		if err == nil && recorderOwns(pid, socket) {
			pids = append(pids, pid)
		}
	}
	return pids
}
func stopRecorder(pid int, socket string) error {
	fd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if !recorderOwns(pid, socket) {
		return errors.New("recorder belongs to another session")
	}
	for _, sig := range []unix.Signal{unix.SIGINT, unix.SIGTERM, unix.SIGKILL} {
		if err := unix.PidfdSendSignal(fd, sig, nil, 0); errors.Is(err, unix.ESRCH) {
			return nil
		} else if err != nil {
			return err
		}
		for i := 0; i < 20; i++ {
			p := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
			n, err := unix.Poll(p, 250)
			if err == nil && n > 0 {
				return nil
			}
		}
	}
	return errors.New("recorder did not exit")
}
func (r *recorder) writeStatus(pid int, device, active string) error {
	b, err := json.Marshal(map[string]any{"recorderPid": pid, "requestedAudioMode": r.audioMode, "activeAudioMode": active, "audioFallback": active != r.audioMode, "audioSource": device})
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(r.state, ".recorder-status.")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(append(b, '\n'))
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), filepath.Join(r.state, "recorder-status.json"))
}
func (r *recorder) compress(file string) {
	cfg, _ := r.cfg["discordCompress"].(map[string]any)
	if !truth(value(cfg, "enabled", "false")) {
		return
	}
	accel := r.e.Get("INIR_ACCEL")
	if accel == "" {
		accel = filepath.Join(recordHome(r.e, "XDG_DATA_HOME", ".local/share"), "inir", "accel", "current", "inir-accel")
	}
	output := strings.TrimSuffix(file, filepath.Ext(file)) + ".discord.mp4"
	args := []string{"compress-discord", "--input", file, "--output", output, "--target-mb", value(cfg, "targetSizeMb", "10"), "--safety-margin-mb", value(cfg, "safetyMarginMb", "0.5"), "--audio-kbps", value(cfg, "audioBitrateKbps", "96"), "--preset", value(cfg, "preset", "slow"), "--max-dimension", value(cfg, "maxDimension", "1280"), "--quiet", "--json"}
	if !truth(value(cfg, "onlyIfNeeded", "true")) {
		args = append(args, "--force")
	}
	cache := filepath.Join(recordHome(r.e, "XDG_CACHE_HOME", ".cache"), "inir")
	if os.MkdirAll(cache, 0700) != nil {
		return
	}
	lock, err := os.OpenFile(filepath.Join(cache, "discord-compress.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return
	}
	defer lock.Close()
	if unix.Flock(int(lock.Fd()), unix.LOCK_EX) != nil {
		return
	}
	r.notify("Compressing recording", "Creating Discord-ready copy")
	cmd := exec.Command(accel, args...)
	cmd.Env = r.e.List()
	b, err := cmd.Output()
	if err != nil {
		r.notify("Discord compression failed", "Original recording was kept.")
		return
	}
	var result struct{ Status, Output string }
	_ = json.Unmarshal(b, &result)
	if result.Status == "skipped" {
		r.notify("Recording already Discord-ready", filepath.Base(file))
	} else {
		r.notify("Discord-ready recording", filepath.Base(output))
	}
}

func runRecord(args []string) int {
	fail := func(e error) int { fmt.Fprintln(os.Stderr, "inir recorder:", e); return 1 }
	o, err := parseRecord(args)
	if err != nil {
		return fail(err)
	}
	r := newRecorder()
	if o.probe {
		r.detect()
		if err = r.probe(); err != nil {
			return fail(err)
		}
		return 0
	}
	socket := recordSocket(r.e)
	if st, e := os.Stat(socket); e != nil || st.Mode()&os.ModeSocket == 0 {
		return fail(errors.New("Wayland socket unavailable"))
	}
	if pids := recorderPIDs(r.e); len(pids) > 0 {
		for _, pid := range pids {
			// Mark the exact managed recording before signaling it. The owner
			// must not treat a nonzero exit after stop as an encoder failure.
			pidFile := filepath.Join(r.state, "recorder.pid")
			if data, e := os.ReadFile(pidFile); e == nil && strings.TrimSpace(string(data)) == strconv.Itoa(pid) {
				_ = os.WriteFile(filepath.Join(r.state, "recorder.stop"), []byte(strconv.Itoa(pid)), 0600)
			}
			if err = stopRecorder(pid, socket); err != nil {
				return fail(err)
			}
		}
		return 0
	}
	if o.stop {
		return 0
	}
	if err = os.MkdirAll(r.state, 0700); err != nil {
		return fail(err)
	}
	// The status protocol is shared with the older shell. Serialize managed recordings
	// while it is a single file; never overwrite another session's status.
	lock, err := os.OpenFile(filepath.Join(r.state, "recorder.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fail(err)
	}
	defer lock.Close()
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fail(errors.New("another managed recording is starting or active"))
	}
	if len(recorderPIDs(r.e)) > 0 {
		return fail(errors.New("recording already active"))
	}
	// A pre-native recorder does not take the lock. Preserve its status if
	// another session owns the legacy PID file.
	if b, e := os.ReadFile(filepath.Join(r.state, "recorder.pid")); e == nil {
		if pid, e := strconv.Atoi(strings.TrimSpace(string(b))); e == nil {
			if comm, e := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid)); e == nil && strings.TrimSpace(string(comm)) == "wf-recorder" {
				return fail(errors.New("another recorder owns the status file"))
			}
		}
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	r.detect()
	save := r.v("savePath", "")
	if save == "" {
		save = r.output("xdg-user-dir", "VIDEOS")
		if save == "" || save == r.e.Get("HOME") {
			save = filepath.Join(r.e.Get("HOME"), "Videos")
		}
	}
	if err = os.MkdirAll(save, 0700); err != nil {
		return fail(err)
	}
	base := r.output("date", "+"+r.v("recordingNameFormat", "recording_%Y-%m-%d_%H.%M.%S"))
	if base == "" || base == "." || base == ".." || filepath.Base(base) != base {
		return fail(errors.New("invalid recording filename"))
	}
	file := filepath.Join(save, base+".mp4")
	for i := 1; ; i++ {
		if _, e := os.Lstat(file); os.IsNotExist(e) {
			break
		} else if e != nil {
			return fail(e)
		}
		file = filepath.Join(save, fmt.Sprintf("%s_%d.mp4", base, i))
	}
	geometry := o.region
	selectArgs := []string{}
	if o.fullscreen {
		if name := r.focusedOutput(); name != "" {
			selectArgs = append(selectArgs, "-o", name)
		}
	} else {
		if geometry == "" {
			cmd := exec.CommandContext(ctx, "slurp")
			cmd.Env = r.e.List()
			b, e := cmd.Output()
			if e != nil {
				return fail(fmt.Errorf("selection cancelled: %w", e))
			}
			geometry = strings.TrimSpace(string(b))
		}
		if !regexp.MustCompile(`^-?[0-9]+,-?[0-9]+ [1-9][0-9]*x[1-9][0-9]*$`).MatchString(geometry) {
			return fail(errors.New("selection cancelled or invalid geometry"))
		}
		selectArgs = append(selectArgs, "--geometry", geometry)
	}
	device, active := r.audio(o.sound)
	defer r.cleanupMix()
	if ctx.Err() != nil {
		return fail(ctx.Err())
	}
	// A stop signal on the child is not an encoder failure and must never restart it.
	run := func(safe bool) (error, bool) {
		_ = os.Remove(filepath.Join(r.state, "recorder.stop"))
		cmd := exec.Command("wf-recorder", append(append([]string{}, selectArgs...), r.args(file, device, safe)...)...)
		cmd.Env = r.e.List()
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			return err, false
		}
		pid := cmd.Process.Pid
		if e := os.WriteFile(filepath.Join(r.state, "recorder.pid"), []byte(strconv.Itoa(pid)+"\n"), 0600); e != nil {
			_ = cmd.Process.Signal(os.Interrupt)
			_ = cmd.Wait()
			return e, true
		}
		if e := r.writeStatus(pid, device, active); e != nil {
			_ = cmd.Process.Signal(os.Interrupt)
			_ = cmd.Wait()
			return e, true
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if b, e := os.ReadFile(filepath.Join(r.state, "recorder.stop")); e == nil && (strings.TrimSpace(string(b)) == strconv.Itoa(pid) || len(b) == 0) {
				return nil, true
			}
			if ee, ok := err.(*exec.ExitError); ok {
				if s, ok := ee.Sys().(syscall.WaitStatus); ok && (s.Signaled() && (s.Signal() == syscall.SIGINT || s.Signal() == syscall.SIGTERM || s.Signal() == syscall.SIGKILL) || ee.ExitCode() == 130 || ee.ExitCode() == 143) {
					return nil, true
				}
			}
			return err, false
		case <-ctx.Done():
			_ = stopRecorder(pid, socket)
			return <-done, true
		}
	}
	ownsStatus := true
	cleanupStatus := func() {
		if !ownsStatus {
			return
		}
		for _, name := range []string{"recorder.pid", "recorder-status.json", "recorder.stop"} {
			_ = os.Remove(filepath.Join(r.state, name))
		}
		ownsStatus = false
	}
	defer cleanupStatus()
	r.notify("Starting recording", filepath.Base(file))
	err, stopped := run(false)
	if err != nil && !stopped && ctx.Err() == nil && truth(r.v("enableFallback", "true")) {
		// Keep the failed attempt if it contains data, rather than truncating it.
		if st, e := os.Stat(file); e == nil && st.Size() > 0 {
			file = strings.TrimSuffix(file, ".mp4") + ".fallback.mp4"
			if _, e = os.Lstat(file); !os.IsNotExist(e) {
				return fail(errors.New("fallback output exists"))
			}
		}
		r.notify("Recording fallback", "Preferred encoder failed, retrying with safe mode")
		err, stopped = run(true)
	}
	if err != nil {
		return fail(err)
	}
	r.cleanupMix()
	cleanupStatus()
	_ = unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	if st, e := os.Stat(file); e == nil && st.Size() > 0 {
		r.notify("Recording saved", file)
		r.compress(file)
	}
	return 0
}
