package doctor

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// mend adds a problem this package repairs itself; the text in fix is what the report says once it did.
func (s *step) mend(problem, fix string, do func() error) {
	s.lines = append(s.lines, Line{Level: LevelFixable, Text: problem, Fix: fix, mend: do})
}

func waitFor(limit time.Duration, done func() bool) bool {
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if done() {
			return true
		}
	}
	return done()
}

// process is one of this person's running programs.
type process struct {
	pid  int
	name string
	args []string
}

// processes lists them from procRoot, this process and its parents left out.
func (c *checker) processes() []process {
	if c.procs != nil {
		return c.procs()
	}
	mine := map[int]bool{}
	for pid := os.Getpid(); pid > 1; {
		mine[pid] = true
		data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
		rest := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
		if err != nil || len(rest) < 2 {
			break
		}
		pid, _ = strconv.Atoi(rest[1])
	}
	entries, _ := os.ReadDir("/proc")
	var out []process
	for _, en := range entries {
		pid, err := strconv.Atoi(en.Name())
		if err != nil || mine[pid] {
			continue
		}
		dir := filepath.Join("/proc", en.Name())
		var st syscall.Stat_t
		if syscall.Stat(dir, &st) != nil || int(st.Uid) != os.Getuid() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, "cmdline"))
		if err != nil || len(data) == 0 {
			continue
		}
		args := strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
		name := filepath.Base(args[0])
		if exe, err := os.Readlink(filepath.Join(dir, "exe")); err == nil && !interpreter.MatchString(filepath.Base(exe)) {
			name = filepath.Base(strings.TrimSuffix(exe, " (deleted)"))
		} else if len(args) > 1 && interpreter.MatchString(name) && !strings.HasPrefix(args[1], "-") {
			name = filepath.Base(args[1])
		}
		out = append(out, process{pid, strings.TrimSuffix(strings.TrimPrefix(name, "."), "-wrapped"), args})
	}
	return out
}

var interpreter = regexp.MustCompile(`^(python|bash|sh|dash|zsh|fish|node|gjs|perl|ruby|env)[0-9.]*$`)

// running keeps the first process of each name.
func (c *checker) running(names ...string) []process {
	var out []process
	for _, p := range c.processes() {
		for _, n := range names {
			if p.name == n {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

func namesOf(ps []process) []string {
	var out []string
	for _, p := range ps {
		if !contains(out, p.name) {
			out = append(out, p.name)
		}
	}
	return out
}

// retire stops programs and keeps them from coming back at the next login: their systemd user unit is disabled and
// the Niri line that spawns them is commented out with Niri's own `/-`.
func (c *checker) retire(ps []process) error {
	names := namesOf(ps)
	if c.systemd() {
		for _, n := range names {
			if _, code := run(5*time.Second, "systemctl", "--user", "cat", n+".service"); code == 0 {
				run(15*time.Second, "systemctl", "--user", "disable", "--now", n+".service")
			}
		}
	}
	for _, sp := range c.niriSpawns(names) {
		if err := sp.turnOff(); err != nil {
			return err
		}
	}
	return stopAll(ps)
}

func alive(pid int) bool {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	rest := strings.TrimSpace(string(data[strings.LastIndexByte(string(data), ')')+1:]))
	return !strings.HasPrefix(rest, "Z")
}

func stopAll(ps []process) error {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		for _, p := range ps {
			syscall.Kill(p.pid, sig)
		}
		if waitFor(3*time.Second, func() bool {
			for _, p := range ps {
				if alive(p.pid) {
					return false
				}
			}
			return true
		}) {
			return nil
		}
	}
	return fmt.Errorf("%s did not stop", strings.Join(namesOf(ps), ", "))
}

// spawn is a line of the person's Niri config that starts a program at login.
type spawn struct {
	file string
	line int
	text string
}

var niriSpawn = regexp.MustCompile(`^\s*(spawn-at-startup|spawn-sh-at-startup)\s+"((?:[^"\\]|\\.)*)"`)

// niriSpawns finds the lines that start one of names.
func (c *checker) niriSpawns(names []string) []spawn {
	root := filepath.Join(c.e.ConfigHome, "niri")
	files, _ := filepath.Glob(filepath.Join(root, "config.d", "*.kdl"))
	var out []spawn
	for _, f := range append([]string{filepath.Join(root, "config.kdl")}, files...) {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for i, l := range strings.Split(string(data), "\n") {
			m := niriSpawn.FindStringSubmatch(l)
			if m == nil {
				continue
			}
			words := strings.Fields(m[2])
			if len(words) > 0 && contains(names, filepath.Base(words[0])) {
				out = append(out, spawn{f, i, l})
			}
		}
	}
	return out
}

func (s spawn) turnOff() error {
	data, err := os.ReadFile(s.file)
	if err != nil {
		return err
	}
	all := strings.Split(string(data), "\n")
	if s.line >= len(all) || all[s.line] != s.text {
		return fmt.Errorf("%s changed meanwhile", s.file)
	}
	if err := keepCopy(s.file); err != nil {
		return err
	}
	indent := s.text[:len(s.text)-len(strings.TrimLeft(s.text, " \t"))]
	all[s.line] = indent + "/-" + s.text[len(indent):]
	return replaceFile(s.file, []byte(strings.Join(all, "\n")))
}

// Change only the regular file inspected by Doctor, not a link or a
// replacement that appeared between diagnosis and repair.
func makeExecutable(path string, expected os.FileInfo) error {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !os.SameFile(expected, info) {
		return fmt.Errorf("%s changed meanwhile", path)
	}
	// Preserve read/write bits and grant execution only to classes
	// that can already read the script.
	mode := info.Mode()
	return f.Chmod(mode | (mode.Perm()&0o444)>>2)
}

// keepCopy leaves a dated copy beside a file that is about to change.
func keepCopy(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return os.WriteFile(path+".bak-"+time.Now().Format("20060102-150405"), data, 0o644)
}

// replaceFile writes whole or not at all, into the file a link points to.
func replaceFile(path string, data []byte) error {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	mode := os.FileMode(0o644)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Chmod(mode), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// sudo runs a command as root, asking for the password only where someone can type it.
func (c *checker) sudo(args ...string) error {
	if os.Getuid() == 0 {
		return commandError(exec.Command(args[0], args[1:]...))
	}
	if lookPath("sudo") == "" {
		return errors.New("needs root: " + strings.Join(args, " "))
	}
	if !c.asks {
		if err := commandError(exec.Command("sudo", append([]string{"-n"}, args...)...)); err != nil {
			return errors.New("needs root: sudo " + strings.Join(args, " "))
		}
		return nil
	}
	cmd := exec.Command("sudo", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, c.out, c.out
	if err := cmd.Run(); err != nil {
		return errors.New("needs root: sudo " + strings.Join(args, " "))
	}
	return nil
}

func commandError(cmd *exec.Cmd) error {
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	if text := lines(strings.TrimSpace(string(out))); len(text) > 0 {
		return errors.New(text[len(text)-1])
	}
	return err
}

func userctl(args ...string) error {
	out, code := run(20*time.Second, "systemctl", append([]string{"--user"}, args...)...)
	if code == 0 {
		return nil
	}
	if text := lines(strings.TrimSpace(out)); len(text) > 0 {
		return errors.New(text[0])
	}
	return fmt.Errorf("systemctl --user %s failed", strings.Join(args, " "))
}

// dig is the value at a dotted key of decoded JSON.
func dig(v any, key string) any {
	for _, k := range strings.Split(key, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

func digString(v any, key string) string { s, _ := dig(v, key).(string); return s }

func digBool(v any, key string, fallback bool) bool {
	if b, ok := dig(v, key).(bool); ok {
		return b
	}
	return fallback
}
