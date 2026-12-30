package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var previewForeignID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func previewOutput(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).Output()
}

func previewSleep(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func previewHash(path string) ([32]byte, error) {
	var sum [32]byte
	f, err := os.Open(path)
	if err != nil {
		return sum, err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return sum, err
	}
	copy(sum[:], hash.Sum(nil))
	return sum, nil
}

func previewPNG(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	_, err = png.DecodeConfig(f)
	if err != nil {
		return false
	}
	// The header can be visible while the compositor is still writing IDAT.
	if _, err := f.Seek(-12, io.SeekEnd); err != nil {
		return false
	}
	var tail [12]byte
	_, err = io.ReadFull(f, tail[:])
	return err == nil && bytes.Equal(tail[:], []byte("\x00\x00\x00\x00IEND\xaeB\x60\x82"))
}

func previewMime(ctx context.Context) string {
	data, _ := previewOutput(ctx, "wl-paste", "-l")
	mimes := strings.Split(strings.TrimSpace(string(data)), "\n")
	for _, wanted := range []string{"text/plain;charset=utf-8", "text/plain", "UTF8_STRING", "image/png"} {
		for _, mime := range mimes {
			if mime == wanted {
				return mime
			}
		}
	}
	return mimes[0]
}

func previewSaveClipboard(ctx context.Context, path, mime string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if mime == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "wl-paste", "--no-newline", "--type", mime)
	cmd.Stdout = f
	return cmd.Run()
}

func previewClipboardMatches(ctx context.Context, hashes map[[32]byte]bool) bool {
	if len(hashes) == 0 {
		return false
	}
	data, err := previewOutput(ctx, "wl-paste", "-l")
	if err != nil {
		return false
	}
	available := false
	for _, mime := range strings.Split(string(data), "\n") {
		available = available || mime == "image/png"
	}
	if !available {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	hash := sha256.New()
	cmd := exec.CommandContext(ctx, "wl-paste", "--no-newline", "--type", "image/png")
	cmd.Stdout = hash
	if cmd.Run() != nil {
		return false
	}
	var sum [32]byte
	copy(sum[:], hash.Sum(nil))
	return hashes[sum]
}

func previewRestoreClipboard(ctx context.Context, mime, path string) error {
	if mime == "" {
		_, err := previewOutput(ctx, "wl-copy", "--clear")
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if runClipboardInput([]string{"--type", mime}, f) != 0 {
		return fmt.Errorf("could not restore clipboard")
	}
	return nil
}

func previewHistoryID(entry string) uint64 {
	id, _, _ := strings.Cut(entry, "\t")
	value, _ := strconv.ParseUint(id, 10, 64)
	return value
}

func previewHistoryCleanup(ctx context.Context, before uint64, hashes map[[32]byte]bool) {
	if len(hashes) == 0 {
		return
	}
	data, err := previewOutput(ctx, "cliphist", "list")
	if err != nil {
		return
	}
	scan := bufio.NewScanner(strings.NewReader(string(data)))
	scan.Buffer(make([]byte, 4096), 1024*1024)
	for count := 0; count < 100 && scan.Scan(); {
		entry := scan.Text()
		id := previewHistoryID(entry)
		if id == 0 {
			continue
		}
		if id <= before {
			break
		}
		count++
		hash := sha256.New()
		child, cancel := context.WithTimeout(ctx, 5*time.Second)
		cmd := exec.CommandContext(child, "cliphist", "decode")
		cmd.Stdin = strings.NewReader(entry + "\n")
		cmd.Stdout = hash
		err := cmd.Run()
		cancel()
		var sum [32]byte
		copy(sum[:], hash.Sum(nil))
		if err == nil && hashes[sum] {
			child, cancel := context.WithTimeout(ctx, 5*time.Second)
			cmd := exec.CommandContext(child, "cliphist", "delete")
			cmd.Stdin = strings.NewReader(entry + "\n")
			_ = cmd.Run()
			cancel()
		}
	}
}

func previewTemp(dir, id string) (string, error) {
	f, err := os.CreateTemp(dir, ".window-"+id+"-*.part.png")
	if err != nil {
		return "", err
	}
	name := f.Name()
	f.Close()
	_ = os.Remove(name)
	return name, nil
}

func previewWindowIDs(all []uint64, args []string) []uint64 {
	available := make(map[uint64]bool, len(all))
	for _, id := range all {
		available[id] = true
	}
	if len(args) == 0 {
		return all
	}
	var selected []uint64
	for _, arg := range args {
		if arg == "--all" {
			return all
		}
		id, err := strconv.ParseUint(arg, 10, 64)
		if err == nil && available[id] {
			selected = append(selected, id)
			delete(available, id)
		}
	}
	return selected
}

// captureNiriPreviews asks for the windows' own pictures first: since 26.12 niri hands them out by window id, on any
// workspace. An older niri only has its screenshot action, which goes through the clipboard: what is there is kept and
// put back.
func captureNiriPreviews(ctx context.Context, dir string, args []string) (int, error) {
	data, err := previewOutput(ctx, "niri", "msg", "-j", "windows")
	if err != nil {
		return 1, err
	}
	var windows []struct {
		ID uint64 `json:"id"`
	}
	if err := json.Unmarshal(data, &windows); err != nil {
		return 1, err
	}
	all := make([]uint64, 0, len(windows))
	for _, window := range windows {
		all = append(all, window.ID)
	}
	ids := previewWindowIDs(all, args)
	if len(ids) > 0 {
		ids = captureToplevels(ctx, dir, ids)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	for _, binary := range []string{"cliphist", "wl-paste", "wl-copy"} {
		if _, err := exec.LookPath(binary); err != nil {
			return 127, err
		}
	}
	runtime := os.Getenv("XDG_RUNTIME_DIR")
	if runtime == "" {
		runtime = "/tmp"
	}
	marker := filepath.Join(runtime, fmt.Sprintf("inir-window-preview-capture-%d", os.Getuid()))
	lock, err := os.OpenFile(marker+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return 1, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return 1, fmt.Errorf("window preview capture already active")
	}
	state, err := os.MkdirTemp("", "inir-window-previews-")
	if err != nil {
		return 1, err
	}
	defer os.RemoveAll(state)
	saved := filepath.Join(state, "clipboard.bin")
	mime := previewMime(ctx)
	if err := previewSaveClipboard(ctx, saved, mime); err != nil {
		// Never replace a selection whose bytes we could not preserve.
		return 1, fmt.Errorf("save clipboard: %w", err)
	}
	history, _ := previewOutput(ctx, "cliphist", "list")
	first, _, _ := strings.Cut(string(history), "\n")
	before := previewHistoryID(first)
	markerFile, err := os.CreateTemp(runtime, ".inir-preview-")
	if err != nil {
		return 1, err
	}
	defer os.Remove(markerFile.Name())
	_, err = fmt.Fprintf(markerFile, "%d\n", os.Getpid())
	closeErr := markerFile.Close()
	if err != nil || closeErr != nil {
		return 1, fmt.Errorf("write window preview marker")
	}
	if err := os.Rename(markerFile.Name(), marker); err != nil {
		return 1, err
	}
	defer os.Remove(marker)
	hashes := map[[32]byte]bool{}
	var captured []string
	restore := func() {
		// A newer user copy must win even between the IPC reply and restoration.
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if previewClipboardMatches(cleanup, hashes) {
			if err := previewRestoreClipboard(cleanup, mime, saved); err != nil {
				fmt.Fprintln(os.Stderr, "inir window previews:", err)
			}
		}
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		name := strconv.FormatUint(id, 10)
		tmp, err := previewTemp(dir, name)
		if err != nil {
			continue
		}
		_, err = previewOutput(ctx, "niri", "msg", "action", "screenshot-window", "--id", name, "--path", tmp)
		if err == nil {
			for tries := 0; tries < 40 && !previewPNG(tmp); tries++ {
				if !previewSleep(ctx, 50*time.Millisecond) {
					break
				}
			}
		}
		if previewPNG(tmp) {
			if sum, hashErr := previewHash(tmp); hashErr == nil {
				hashes[sum] = true
				restore()
				if err == nil && os.Rename(tmp, filepath.Join(dir, "window-"+name+".png")) == nil {
					captured = append(captured, name)
				}
			}
		}
		_ = os.Remove(tmp)
	}
	// A cancelled batch must still restore its selection and release the marker.
	cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	previewSleep(cleanup, 500*time.Millisecond)
	previewHistoryCleanup(cleanup, before, hashes)
	previewSleep(cleanup, 300*time.Millisecond)
	previewHistoryCleanup(cleanup, before, hashes)
	restore()
	for _, id := range captured {
		fmt.Println("captured", id)
	}
	if len(captured) == 0 {
		return 1, fmt.Errorf("no window preview captured")
	}
	return 0, nil
}

func captureForeignPreviews(ctx context.Context, dir string, args []string) (int, error) {
	if _, err := exec.LookPath("grim"); err != nil {
		return 127, err
	}
	var workers sync.WaitGroup
	limit := make(chan struct{}, 4)
	for _, pair := range args {
		num, id, ok := strings.Cut(pair, "=")
		if _, err := strconv.ParseUint(num, 10, 64); !ok || err != nil || !previewForeignID.MatchString(id) {
			continue
		}
		limit <- struct{}{}
		workers.Add(1)
		go func() {
			defer workers.Done()
			defer func() { <-limit }()
			captureToplevel(ctx, dir, num, id)
		}()
	}
	workers.Wait()
	return 0, nil
}

func captureToplevel(ctx context.Context, dir, num, id string) bool {
	tmp, err := previewTemp(dir, num)
	if err != nil {
		return false
	}
	defer os.Remove(tmp)
	if _, err := previewOutput(ctx, "grim", "-l", "1", "-T", id, tmp); err != nil || !previewPNG(tmp) ||
		os.Rename(tmp, filepath.Join(dir, "window-"+num+".png")) != nil {
		return false
	}
	fmt.Println("captured", num)
	return true
}

// captureToplevels gives back the windows it could not take. The first one says whether this niri and this grim can.
func captureToplevels(ctx context.Context, dir string, ids []uint64) []uint64 {
	var left []uint64
	for i, id := range ids {
		num := strconv.FormatUint(id, 10)
		if captureToplevel(ctx, dir, num, num) {
			continue
		}
		left = append(left, id)
		if i == 0 {
			return ids
		}
	}
	return left
}

func runWindowCapture(args []string) int {
	if len(args) < 2 || args[1] == "" {
		return 2
	}
	if err := os.MkdirAll(args[1], 0755); err != nil {
		fmt.Fprintln(os.Stderr, "inir window previews:", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var code int
	var err error
	switch args[0] {
	case "niri":
		code, err = captureNiriPreviews(ctx, args[1], args[2:])
	case "foreign":
		code, err = captureForeignPreviews(ctx, args[1], args[2:])
	default:
		return 2
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "inir window previews:", err)
	}
	return code
}
