// Package testutil provides the real process/lock seam used in shell and Doctor
// tests; no Quickshell or graphical session is needed.
package testutil

import (
	"encoding/binary"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/unix"
)

// QSChild is called by TestQSFixtureChild in the calling test package.
func QSChild(t *testing.T) {
	path := os.Getenv("INIR_TEST_QS_LOCK")
	if path == "" {
		return
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	lock := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart}
	if err := unix.FcntlFlock(f.Fd(), unix.F_SETLK, &lock); err != nil {
		t.Fatal(err)
	}
	writeString := func(s string) {
		units := utf16.Encode([]rune(s))
		if err := binary.Write(f, binary.BigEndian, uint32(len(units)*2)); err != nil {
			t.Fatal(err)
		}
		if err := binary.Write(f, binary.BigEndian, units); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []string{filepath.Base(filepath.Dir(path)), os.Getenv("INIR_TEST_QS_CONFIG"), "inir"} {
		writeString(s)
	}
	// Null application ID, local launch time, owning PID and runtime display.
	for _, v := range []any{uint32(0xffffffff), int64(2440588), uint32(0), uint8(0), int32(os.Getpid())} {
		if err := binary.Write(f, binary.BigEndian, v); err != nil {
			t.Fatal(err)
		}
	}
	display := os.Getenv("WAYLAND_DISPLAY")
	if override := os.Getenv("INIR_TEST_QS_DISPLAY"); override != "" {
		display = override
	}
	writeString("wayland/" + display)
	if os.Getenv("INIR_TEST_QS_NO_PROC_ENV") == "1" {
		if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path+".ready", nil, 0600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Second)
}

func StartQS(t *testing.T, instance, config, display string) int {
	t.Helper()
	if err := os.MkdirAll(instance, 0700); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "qs")
	if err := os.Symlink(executable, bin); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(instance, "instance.lock")
	cmd := exec.Command(bin, "-test.run=^TestQSFixtureChild$")
	cmd.Env = append(os.Environ(), "INIR_TEST_QS_LOCK="+lock, "INIR_TEST_QS_CONFIG="+config, "WAYLAND_DISPLAY="+display)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	for i := 0; i < 200; i++ {
		if _, err := os.Stat(lock + ".ready"); err == nil {
			return cmd.Process.Pid
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("fake Quickshell did not lock its instance")
	return 0
}
