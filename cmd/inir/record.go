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
	region, output                 string
	sound, fullscreen, stop, probe bool
	replay, saveReplay             bool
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
		case "--replay":
			o.replay, o.fullscreen = true, true
		case "--save-replay":
			o.saveReplay = true
		case "--stop":
			o.stop = true
		case "--probe-capabilities":
			o.probe = true
		case "--region", "--output":
			if len(args) == 0 || args[0] == "" {
				return o, fmt.Errorf("missing value for %s", a)
			}
			if a == "--output" {
				o.output = args[0]
			} else {
				o.region = args[0]
			}
			args = args[1:]
		default:
			return o, fmt.Errorf("unknown recorder option %q", a)
		}
	}
	if (o.replay && (o.stop || o.probe)) || (o.saveReplay && (o.fullscreen || o.stop || o.probe || o.sound || o.output != "" || o.region != "")) {
		return o, errors.New("conflicting replay options")
	}
	if o.fullscreen && o.region != "" {
		return o, errors.New("choose fullscreen or region")
	}
	return o, nil
}

const recorderBinary = "gpu-screen-recorder"
const recorderComm = "gpu-screen-reco" // Linux comm is limited to 15 bytes.
const recorderMarker = "INIR_MANAGED_RECORDER"

type recorder struct {
	e                      session.Env
	cfg                    map[string]any
	encoders, outputs      map[string]bool
	system, mic, audioMode string
	sources                []string
	sink, source           string
	state                  string
	regionAvailable        bool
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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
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
func (r *recorder) detect() {
	r.encoders, r.outputs = map[string]bool{}, map[string]bool{}
	section := ""
	for _, line := range strings.Split(r.output(recorderBinary, "--info"), "\n") {
		line = strings.TrimSpace(line)
		if name, ok := strings.CutPrefix(line, "section="); ok {
			section = name
			continue
		}
		switch section {
		case "video_codecs":
			switch line {
			case "h264", "hevc", "av1", "h264_software":
				r.encoders[line] = true
			}
		case "capture_options":
			if name, _, ok := strings.Cut(line, "|"); ok {
				r.outputs[name] = true
			} else if line == "region" {
				r.regionAvailable = true
			}
		}
	}
	r.sink = r.output("pactl", "get-default-sink")
	r.source = r.output("pactl", "get-default-source")
	if r.sink == "null" {
		r.sink = ""
	}
	if r.source == "null" {
		r.source = ""
	}
	r.sources = []string{}
	for _, line := range strings.Split(r.output(recorderBinary, "--list-audio-devices"), "\n") {
		name, _, ok := strings.Cut(line, "|")
		if ok && name != "default_output" && name != "default_input" && name != "" {
			r.sources = append(r.sources, name)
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
	// Prefer efficient modern codecs; H.264 is the broad-compatibility choice.
	for _, c := range []string{"av1", "hevc", "h264"} {
		if r.encoders[c] {
			return c
		}
	}
	return "h264"
}
func (r *recorder) hasSource(s string) bool {
	for _, v := range r.sources {
		if v == s {
			return true
		}
	}
	return false
}
func (r *recorder) gpuAvailable() bool {
	return r.encoders["h264"] || r.encoders["hevc"] || r.encoders["av1"]
}
func (r *recorder) probe() error {
	video := []string{}
	for _, c := range []string{"h264", "hevc", "av1"} {
		if r.encoders[c] || c == "h264" && r.encoders["h264_software"] {
			video = append(video, c)
		}
	}
	audio := []string{}
	if len(r.encoders) > 0 {
		audio = []string{"aac", "opus"}
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"backend": recorderBinary, "available": len(r.encoders) > 0,
		"videoCodecs": video, "audioCodecs": audio, "audioSources": r.sources,
		"defaultSink": r.sink, "defaultSource": r.source,
		"audioMixAvailable": r.hasSource(r.system) && r.hasSource(r.mic),
		"preferredCodec":    r.preferred(), "gpuAvailable": r.gpuAvailable(),
		"softwareAvailable": r.encoders["h264_software"],
	})
}
func (r *recorder) audio(sound bool) (string, string) {
	if !sound || r.audioMode == "none" {
		return "", "none"
	}
	system, mic := r.hasSource(r.system), r.hasSource(r.mic)
	switch r.audioMode {
	case "system":
		mic = false
	case "microphone":
		system = false
	}
	device, active := "", "none"
	switch {
	case system && mic:
		device, active = "device:"+r.system+"|device:"+r.mic, "both"
	case system:
		device, active = "device:"+r.system, "system"
	case mic:
		device, active = "device:"+r.mic, "microphone"
	}
	if active != r.audioMode {
		r.notify("Recorder audio fallback", "Selected audio is unavailable. Recording mode: "+active)
	}
	return device, active
}

func recorderChoice(v, fallback string, allowed ...string) string {
	for _, a := range allowed {
		if v == a {
			return v
		}
	}
	return fallback
}
func recorderNumber(v string, fallback, min, max int) string {
	n, err := strconv.Atoi(v)
	if err != nil || n < min || n > max {
		n = fallback
	}
	return strconv.Itoa(n)
}
func (r *recorder) args(file, device string) []string {
	mode := r.v("accelerationMode", "auto")
	encoder, codec := "gpu", r.v("videoCodec", "auto")
	// Accept old on-disk config until its shell migration runs.
	switch codec {
	case "libx264":
		codec = "auto"
	case "libx265":
		codec = "hevc"
	default:
		codec = strings.TrimSuffix(strings.TrimSuffix(codec, "_vaapi"), "_nvenc")
	}
	if mode == "cpu" || mode == "software" {
		encoder, codec = "cpu", "h264"
	} else if codec == "auto" || !r.encoders[codec] {
		codec = r.preferred()
	}
	fallback := "no"
	if truth(r.v("enableFallback", "true")) {
		fallback = "yes"
	}
	if encoder == "gpu" && !r.gpuAvailable() && fallback == "yes" && r.encoders["h264_software"] {
		encoder, codec = "cpu", "h264"
	}
	quality := recorderChoice(r.v("videoQuality", "high"), "high", "medium", "high", "very_high", "ultra")
	switch r.v("qualityPreset", "balanced") {
	case "compact":
		quality = "medium"
	case "balanced":
		quality = "high"
	case "quality":
		quality = "very_high"
	case "master":
		quality = "ultra"
	}
	bitrateMode := recorderChoice(r.v("bitrateMode", "qp"), "qp", "qp", "cbr")
	if bitrateMode == "cbr" {
		quality = recorderNumber(r.v("videoBitrateKbps", "12000"), 12000, 100, 200000)
	}
	pixfmt := "yuv420"
	if r.v("pixelFormat", "yuv420p") == "yuv444p" {
		pixfmt = "yuv444"
	}
	args := []string{"-o", file, "-f", recorderNumber(r.v("fps", "60"), 60, 1, 240),
		"-k", codec, "-encoder", encoder, "-fallback-cpu-encoding", fallback,
		"-bm", bitrateMode, "-q", quality,
		"-fm", recorderChoice(r.v("frameRateMode", "vfr"), "vfr", "vfr", "cfr"), "-pixfmt", pixfmt}
	if device != "" {
		audioCodec := r.v("audioCodec", "aac")
		if audioCodec == "libopus" {
			audioCodec = "opus"
		}
		args = append(args, "-a", device, "-ac", recorderChoice(audioCodec, "aac", "aac", "opus"),
			"-ab", recorderNumber(r.v("audioBitrateKbps", "192"), 192, 32, 512))
	}
	return args
}

var regionPattern = regexp.MustCompile(`^(-?[0-9]+),(-?[0-9]+) ([1-9][0-9]*)x([1-9][0-9]*)$`)

func gsrRegion(geometry string) (string, error) {
	m := regionPattern.FindStringSubmatch(geometry)
	if m == nil {
		return "", errors.New("selection cancelled or invalid geometry")
	}
	for _, n := range m[1:] {
		if _, err := strconv.ParseInt(n, 10, 32); err != nil {
			return "", errors.New("region out of range")
		}
	}
	return m[3] + "x" + m[4] + "+" + m[1] + "+" + m[2], nil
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
	if err != nil || strings.TrimSpace(string(comm)) != recorderComm {
		return false
	}
	data, err := os.ReadFile(filepath.Join(dir, "environ"))
	if err != nil {
		return false
	}
	env := session.NewEnv(strings.Split(string(data), "\x00"))
	return env.Get(recorderMarker) == "1" && recordSocket(env) == socket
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
	if err := unix.PidfdSendSignal(fd, unix.SIGINT, nil, 0); errors.Is(err, unix.ESRCH) {
		return nil
	} else if err != nil {
		return err
	}
	for i := 0; i < 120; i++ {
		p := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, err := unix.Poll(p, 250)
		if err == nil && n > 0 {
			return nil
		}
	}

	return errors.New("recorder did not exit")
}
func (r *recorder) saveReplay(socket string) error {
	data, err := os.ReadFile(filepath.Join(r.state, "recorder-status.json"))
	var status struct {
		RecorderPid int
		Replay      bool
	}
	if err != nil || json.Unmarshal(data, &status) != nil || !status.Replay || status.RecorderPid <= 0 {
		return errors.New("no active replay buffer")
	}
	fd, err := unix.PidfdOpen(status.RecorderPid, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if !recorderOwns(status.RecorderPid, socket) {
		return errors.New("replay belongs to another session")
	}
	return unix.PidfdSendSignal(fd, unix.SIGUSR1, nil, 0)
}

func (r *recorder) writeStatus(pid int, device, active string, replay bool) error {
	b, err := json.Marshal(map[string]any{"recorderPid": pid, "replay": replay, "requestedAudioMode": r.audioMode, "activeAudioMode": active, "audioFallback": active != r.audioMode, "audioSource": device})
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
	r := newRecorder()
	o, err := parseRecord(args)
	fail := func(e error) int {
		fmt.Fprintln(os.Stderr, "inir recorder:", e)
		if !o.probe {
			r.notify("Recording failed", e.Error())
		}
		return 1
	}
	if err != nil {
		return fail(err)
	}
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
	if o.saveReplay {
		if err := r.saveReplay(socket); err != nil {
			return fail(err)
		}
		return 0
	}
	if pids := recorderPIDs(r.e); len(pids) > 0 {
		if o.replay {
			return fail(errors.New("recording already active"))
		}
		for _, pid := range pids {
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
			if comm, e := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid)); e == nil && strings.TrimSpace(string(comm)) == recorderComm {
				return fail(errors.New("another recorder owns the status file"))
			}
		}
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	r.detect()
	if len(r.encoders) == 0 {
		return fail(errors.New("GPU Screen Recorder unavailable or no supported video encoder detected"))
	}
	save := r.v("savePath", "")
	if save == "" {
		save = r.output("xdg-user-dir", "VIDEOS")
		if save == "" || save == r.e.Get("HOME") {
			save = filepath.Join(r.e.Get("HOME"), "Videos")
		}
	}
	// Typed as ~/Videos in Settings; no shell expands it here.
	if save == "~" || strings.HasPrefix(save, "~/") {
		save = filepath.Join(r.e.Get("HOME"), save[1:])
	}
	if err = os.MkdirAll(save, 0700); err != nil {
		return fail(err)
	}
	file := save
	if !o.replay {
		base := r.output("date", "+"+r.v("recordingNameFormat", "recording_%Y-%m-%d_%H.%M.%S"))
		if base == "" || base == "." || base == ".." || filepath.Base(base) != base {
			return fail(errors.New("invalid recording filename"))
		}
		file = filepath.Join(save, base+".mp4")
		for i := 1; ; i++ {
			if _, e := os.Lstat(file); os.IsNotExist(e) {
				break
			} else if e != nil {
				return fail(e)
			}
			file = filepath.Join(save, fmt.Sprintf("%s_%d.mp4", base, i))
		}
	}
	geometry := o.region
	selectArgs := []string{}
	name := o.output
	if name == "" && (o.fullscreen || o.region != "") {
		name = r.focusedOutput()
	}
	if name != "" && !r.outputs[name] {
		return fail(fmt.Errorf("GPU Screen Recorder cannot capture output %q (nested or unsupported output)", name))
	}
	if o.fullscreen {
		if name == "" {
			if len(r.outputs) != 1 {
				return fail(errors.New("cannot determine the focused monitor"))
			}
			for output := range r.outputs {
				name = output
			}
		}
		selectArgs = append(selectArgs, "-w", name)
	} else {
		if geometry != "" && name == "" {
			return fail(errors.New("cannot determine region output"))
		}
		if !r.regionAvailable {
			return fail(errors.New("GPU Screen Recorder region capture is unavailable"))
		}
		if geometry == "" {
			cmd := exec.CommandContext(ctx, "slurp", "-f", "%o|%x,%y %wx%h")
			cmd.Env = r.e.List()
			b, e := cmd.Output()
			if e != nil {
				return fail(fmt.Errorf("selection cancelled: %w", e))
			}
			selected, coordinates, ok := strings.Cut(strings.TrimSpace(string(b)), "|")
			if !ok || !r.outputs[selected] {
				return fail(errors.New("region is not on a supported physical monitor"))
			}
			geometry = coordinates
		}
		region, e := gsrRegion(geometry)
		if e != nil {
			return fail(e)
		}
		selectArgs = append(selectArgs, "-w", region)
	}
	if o.replay {
		selectArgs = append(selectArgs, "-r", "30", "-c", "mp4", "-replay-storage", "ram")
	}
	device, active := r.audio(o.sound)
	if !o.sound {
		r.audioMode = "none"
	}
	if ctx.Err() != nil {
		return fail(ctx.Err())
	}
	// A stop signal on the child is not an encoder failure and must never restart it.
	run := func() error {
		cmd := exec.Command(recorderBinary, append(append([]string{}, selectArgs...), r.args(file, device)...)...)
		cmd.Env = append(r.e.List(), recorderMarker+"=1")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			return err
		}
		pid := cmd.Process.Pid
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		// Only this owner may force its own child to exit. Normal stops give
		// GSR time to finalize the MP4; cancellation must not hang forever.
		stopChild := func() error {
			if err := stopRecorder(pid, socket); err != nil {
				select {
				case exitErr := <-done:
					return exitErr
				default:
				}
				_ = cmd.Process.Kill()
				<-done
				return err
			}
			return <-done
		}
		if e := os.WriteFile(filepath.Join(r.state, "recorder.pid"), []byte(strconv.Itoa(pid)+"\n"), 0600); e != nil {
			_ = stopChild()
			return e
		}
		if e := r.writeStatus(pid, device, active, o.replay); e != nil {
			_ = stopChild()
			return e
		}
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			return stopChild()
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
	err = run()
	if err != nil {
		return fail(err)
	}
	cleanupStatus()
	_ = unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	if o.replay {
		return 0
	}
	if st, e := os.Stat(file); e != nil || st.Size() == 0 {
		return fail(errors.New("GPU Screen Recorder did not produce a video"))
	}
	r.notify("Recording saved", file)
	r.compress(file)
	return 0
}
