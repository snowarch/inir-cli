package shell

import (
	"crypto/md5"
	"encoding/hex"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Instances lists the live qs processes that run the QML file at path, a shell.qml or one of the windows beside it.
// Quickshell indexes instances by the md5 of the path it was given (by-path/<md5> -> by-shell/<dir> holding the
// instance ids) and each process by its pid (by-pid/<pid> -> by-id/<id>); a link left by a process that died, or
// whose pid went to another program, is not counted.
func Instances(path string) []int {
	run := filepath.Join(runtimeDir(), "quickshell")
	sum := md5.Sum([]byte(path))
	byShell, err := filepath.EvalSymlinks(filepath.Join(run, "by-path", hex.EncodeToString(sum[:])))
	if err != nil {
		return nil
	}
	entries, err := os.ReadDir(byShell)
	if err != nil {
		return nil
	}
	ids := make(map[string]bool, len(entries))
	for _, e := range entries {
		ids[e.Name()] = true
	}
	links, _ := filepath.Glob(filepath.Join(run, "by-pid", "*"))
	var pids []int
	for _, link := range links {
		target, err := os.Readlink(link)
		if err != nil || !ids[filepath.Base(target)] {
			continue
		}
		pid, err := strconv.Atoi(filepath.Base(link))
		if err != nil {
			continue
		}
		if _, ok := Exe(strconv.Itoa(pid)); ok {
			pids = append(pids, pid)
		}
	}
	return pids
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
	root := filepath.Join(runtimeDir(), "quickshell", "by-pid")
	for _, pid := range DisplayInstances(filepath.Join(realDir, "shell.qml"), display) {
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
