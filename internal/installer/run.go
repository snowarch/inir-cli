package installer

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/snowarch/inir-cli/internal/events"
)

// Stage is one part of setup's install pipeline, as setup announces it on the
// events descriptor ("stage<TAB>deps").
type Stage struct {
	Key, Title string
	Expected   time.Duration // how long it usually takes, so the bar keeps its pace
	Start, End time.Time
	Status     Status
	Last       string   // the latest thing setup said in this stage
	Warnings   []string // what it warned about, for the summary
}

type Status int

const (
	Waiting Status = iota
	Running
	Done
	Failed
	Skipped
)

// InstallStages in the order setup's run_install goes through them, with the
// time each took on a fresh Arch install (measured in a clean container).
func InstallStages() []*Stage {
	return []*Stage{
		{Key: "conflicts", Title: "Checking what is here", Expected: 2 * time.Second},
		{Key: "deps", Title: "Packages", Expected: 9 * time.Minute},
		{Key: "system", Title: "System setup", Expected: 10 * time.Second},
		{Key: "files", Title: "Shell and configs", Expected: 90 * time.Second},
		{Key: "finish", Title: "Finishing up", Expected: 3 * time.Second},
	}
}

// UpdateStages are run_update's seven steps, keyed by their number, with
// times from a real update of two commits (the restart waits on the shell).
func UpdateStages() []*Stage {
	return []*Stage{
		{Key: "1", Title: "Downloading", Expected: 2 * time.Second},
		{Key: "2", Title: "Putting files in place", Expected: 3 * time.Second},
		{Key: "3", Title: "Checking your setup", Expected: time.Second},
		{Key: "4", Title: "Finishing", Expected: time.Second},
		{Key: "5", Title: "Dependencies", Expected: 2 * time.Second},
		{Key: "6", Title: "YT Music", Expected: 2 * time.Second},
		{Key: "7", Title: "Restarting the shell", Expected: 6 * time.Second},
	}
}

// Messages from a running setup.
type (
	EventMsg  struct{ Kind, Text string } // a line from the events descriptor
	OutputMsg string                      // a line of setup's own output
	DoneMsg   struct{ Err error }         // setup exited
)

// Run is a setup install in progress.
type Run struct {
	cmd     *exec.Cmd
	Log     string // everything setup printed, for when something goes wrong
	waitErr error
	done    chan struct{}
}

// Start runs `setup <sub> -y <args>` from setupDir with env added, quietly:
// no terminal on stdin (setup asks nothing), its output to the log and to send,
// and its progress events on descriptor 3. detach also takes the terminal away
// from it, so a sudo with no ticket fails at once instead of stopping the whole
// group on a read from a terminal the progress view owns.
func Start(setupDir, sub string, args, env []string, detach bool, send func(any)) (*Run, error) {
	logDir := filepath.Join(stateHome(), "inir", sub)
	logPath := filepath.Join(logDir, time.Now().Format("2006-01-02-150405")+".log")
	if sub == "update" {
		logPath = updateLogPath()
		logDir = filepath.Dir(logPath)
	}
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return nil, err
	}
	logf, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	evR, evW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	if sub == "update" {
		if err := writeUpdateStatus("updating"); err != nil {
			logf.Close()
			evR.Close()
			evW.Close()
			outR.Close()
			outW.Close()
			return nil, err
		}
	}
	cmd := exec.Command(filepath.Join(setupDir, "setup"), append([]string{sub, "-y"}, args...)...)
	cmd.Dir = setupDir
	cmd.Stdout, cmd.Stderr = outW, outW
	cmd.ExtraFiles = []*os.File{evW} // descriptor 3
	cmd.Env = append(os.Environ(), append([]string{"INIR_CLI_DELEGATED=1", "INIR_EVENTS_FD=3", events.MeterEnv + "=1", "INIR_STATUS_OWNER=cli"}, env...)...)
	// Its own process group, so stopping the install stops everything it started.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: !detach, Setsid: detach}
	if err := cmd.Start(); err != nil {
		if sub == "update" {
			io.WriteString(logf, err.Error()+"\n")
			_ = writeUpdateStatus("failed:1:" + err.Error())
		}
		logf.Close()
		evR.Close()
		evW.Close()
		outR.Close()
		outW.Close()
		return nil, err
	}
	evW.Close()
	outW.Close()
	r := &Run{cmd: cmd, Log: logPath, done: make(chan struct{})}
	if send == nil {
		send = func(any) {}
	}
	var wg sync.WaitGroup
	wg.Add(2)
	var logMu sync.Mutex
	go func() {
		defer wg.Done()
		shell := newShellProgress(sub)
		sc := bufio.NewScanner(evR)
		for sc.Scan() {
			kind, text, _ := strings.Cut(sc.Text(), "\t")
			if kind != "bytes" {
				logMu.Lock()
				io.WriteString(logf, "[inir] "+kind+": "+text+"\n")
				logMu.Unlock()
			}
			shell.take(EventMsg{kind, text})
			send(EventMsg{kind, text})
		}
	}()
	go func() {
		defer wg.Done()
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			logMu.Lock()
			io.WriteString(logf, line+"\n")
			logMu.Unlock()
			send(OutputMsg(line))
		}
	}()
	go func() {
		r.waitErr = cmd.Wait()
		// Something setup started in the background (the shell it restarts) can
		// hold the pipes open: what is left after a moment is not setup's.
		read := make(chan struct{})
		go func() { wg.Wait(); close(read) }()
		select {
		case <-read:
		case <-time.After(2 * time.Second):
			evR.Close()
			outR.Close()
			<-read
		}
		if sub == "update" {
			if r.waitErr != nil {
				status, _ := os.ReadFile(updateStatusPath())
				if !strings.HasPrefix(strings.TrimSpace(string(status)), "failed:") {
					_ = writeUpdateStatus(fmt.Sprintf("failed:%d", r.ExitCode()))
				}
			} else {
				_ = writeUpdateStatus("success")
			}
		}
		logf.Close()
		close(r.done)
		send(DoneMsg{r.waitErr})
	}()
	return r, nil
}

// shellProgress keeps the running shell told how far the update is, in the
// file every family's update surface reads: "progress:43:100:Downloading qs-rs".
type shellProgress struct {
	*Progress
	said string
	at   time.Time
}

func newShellProgress(sub string) *shellProgress {
	if sub != "update" {
		return &shellProgress{}
	}
	return &shellProgress{Progress: NewProgress(UpdateStages())}
}

func (s *shellProgress) take(e EventMsg) {
	if s.Progress == nil {
		return
	}
	s.Take(e)
	if e.Kind == "bytes" && time.Since(s.at) < 500*time.Millisecond {
		return
	}
	percent := int(s.Fraction() * 100)
	stage, detail, _ := s.Doing()
	if s.cur == len(s.stages)-1 { // the shell that reads this next is the restarted one
		percent = 100
	}
	if e.Kind == "bytes" && detail != "" {
		stage += "\t" + detail // the surface says the stage in the person's language
	}
	// setup gave up and said why: that stays, whatever it prints after.
	if now, _ := os.ReadFile(updateStatusPath()); strings.HasPrefix(string(now), "failed:") {
		return
	}
	if said := fmt.Sprintf("progress:%d:100:%s", percent, stage); said != s.said {
		s.said, s.at = said, time.Now()
		_ = writeUpdateStatus(said)
	}
}

func (r *Run) Wait() error {
	<-r.done
	return r.waitErr
}

func (r *Run) ExitCode() int {
	if r.cmd.ProcessState == nil {
		return 1
	}
	if code := r.cmd.ProcessState.ExitCode(); code >= 0 {
		return code
	}
	return 1
}

func updateLogPath() string {
	return filepath.Join(stateHome(), "quickshell", "user", "update.log")
}

func updateStatusPath() string {
	return filepath.Join(stateHome(), "quickshell", "user", "update-status")
}

func writeUpdateStatus(status string) error {
	path := updateStatusPath()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".update-status-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := io.WriteString(f, status+"\n"); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Stop interrupts setup and everything under it.
func (r *Run) Stop() {
	syscall.Kill(-r.cmd.Process.Pid, syscall.SIGINT)
	select {
	case <-r.done:
	case <-time.After(5 * time.Second):
		syscall.Kill(-r.cmd.Process.Pid, syscall.SIGKILL)
	}
}

func stateHome() string {
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return d
	}
	return filepath.Join(os.Getenv("HOME"), ".local", "state")
}

func SetupStagesCommand(args []string, out, stderr io.Writer) int {
	switch {
	case len(args) == 1 && args[0] == "--probe":
		fmt.Fprintln(out, "setup-stages-v1")
	case len(args) == 2 && args[0] == "status":
		if err := writeUpdateStatus(args[1]); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	case len(args) == 7 && args[0] == "install":
		packaged, repair := args[1] == "true", args[2] == "true"
		for _, stage := range InstallStages() {
			switch stage.Key {
			case "conflicts":
				continue
			case "deps":
				if packaged || args[3] == "true" {
					continue
				}
			case "system":
				if args[4] == "true" {
					continue
				}
			case "files":
				if args[5] == "true" {
					continue
				}
			case "finish":
				if repair {
					continue
				}
			}
			fmt.Fprintln(out, stage.Key)
		}
		if args[6] == "void" && !packaged && !repair && args[4] != "true" {
			fmt.Fprintln(out, "void-login")
		}
	case len(args) == 8 && args[0] == "update":
		switch {
		case args[1] == "true":
			fmt.Fprintln(out, "package")
		case args[2] == "package-manager":
			fmt.Fprintln(out, "managed")
		case args[3] == "1":
			fmt.Fprintln(out, "pulled")
		case args[3] == "local":
			fmt.Fprintln(out, "local")
		case args[4] == "0.0.0" && args[5] == "true":
			fmt.Fprintln(out, "untracked")
		case args[6] != "" && args[6] == args[7]:
			fmt.Fprintln(out, "current")
		default:
			fmt.Fprintln(out, "sync")
		}
	default:
		return 2
	}
	return 0
}
