package shell

import (
	"encoding/binary"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
)

// Instances uses the runtime's authoritative lock owner and encoded config
// path. by-path is only a shortcut to by-shell, which can contain more than
// one payload with the same shell ID; it is not an ownership proof.
func Instances(path string) []int {
	links, _ := filepath.Glob(filepath.Join(runtimeDir(), "quickshell", "by-pid", "*"))
	var pids []int
	for _, link := range links {
		pid, err := strconv.Atoi(filepath.Base(link))
		if err != nil || pid <= 0 || !isQSProcess(strconv.Itoa(pid)) {
			continue
		}
		instance, err := filepath.EvalSymlinks(link)
		if err != nil {
			continue
		}
		if ownsInstance(instance, path, pid) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func ownsInstance(dir, path string, pid int) bool {
	f, err := os.Open(filepath.Join(dir, "instance.lock"))
	if err != nil {
		return false
	}
	defer f.Close()
	lock := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart}
	if unix.FcntlFlock(f.Fd(), unix.F_GETLK, &lock) != nil || lock.Type == unix.F_UNLCK || int(lock.Pid) != pid {
		return false
	}
	// Quickshell and qs-rs both start InstanceInfo with two QDataStream
	// QString values: instance ID, then the config path (UTF-16 BE).
	id, err := instanceString(f)
	if err != nil || id != filepath.Base(dir) {
		return false
	}
	config, err := instanceString(f)
	if err != nil || config == "" {
		return false
	}
	canonical := func(p string) string {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			return real
		}
		return filepath.Clean(p)
	}
	return canonical(config) == canonical(path)
}

func instanceString(r io.Reader) (string, error) {
	var size uint32
	if err := binary.Read(r, binary.BigEndian, &size); err != nil {
		return "", err
	}
	if size > 65536 || size%2 != 0 {
		return "", fmt.Errorf("invalid instance string length")
	}
	units := make([]uint16, size/2)
	if err := binary.Read(r, binary.BigEndian, units); err != nil {
		return "", err
	}
	return string(utf16.Decode(units)), nil
}

func DisplayInstances(path, display string) []int {
	var found []int
	for _, pid := range Instances(path) {
		env, err := Environ(pid)
		if err != nil {
			continue
		}
		for _, value := range env {
			if value == "WAYLAND_DISPLAY="+display {
				found = append(found, pid)
				break
			}
		}
	}
	return found
}

// RunningOnDisplay requires the same indexed, live process and responding
// IPC socket on the requested Wayland session. Do not count a nest or another
// login's shell just because it uses the same QML payload.
func RunningOnDisplay(realDir, display string) bool {
	if display == "" {
		return false
	}
	return runningIPC(DisplayInstances(filepath.Join(realDir, "shell.qml"), display))
}

func runningIPC(pids []int) bool {
	root := filepath.Join(runtimeDir(), "quickshell", "by-pid")
	for _, pid := range pids {
		instance, err := filepath.EvalSymlinks(filepath.Join(root, strconv.Itoa(pid)))
		if err != nil {
			continue
		}
		conn, err := net.DialTimeout("unix", filepath.Join(instance, "ipc.sock"), 200*time.Millisecond)
		if err == nil {
			conn.Close()
			return true
		}
	}
	return false
}

// Environ is the environment a process started with.
func Environ(pid int) ([]string, error) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
	if err != nil {
		return nil, err
	}
	var env []string
	for _, kv := range strings.Split(string(data), "\x00") {
		if strings.Contains(kv, "=") {
			env = append(env, kv)
		}
	}
	return env, nil
}

// StopDisplay signals only the live instances indexed for this exact payload
// and display. FindProcess on Linux uses a pidfd where available; recheck
// the index after opening the handle so a reused PID is not signalled.
func StopDisplay(path, display string) error {
	if display == "" {
		return fmt.Errorf("missing Wayland display")
	}
	for _, pid := range DisplayInstances(path, display) {
		p, err := os.FindProcess(pid)
		if err != nil {
			return err
		}
		if slices.Contains(DisplayInstances(path, display), pid) {
			err = p.Signal(syscall.SIGTERM)
		}
		p.Release()
		if err != nil && !errors.Is(err, os.ErrProcessDone) {
			return err
		}
	}
	return nil
}
