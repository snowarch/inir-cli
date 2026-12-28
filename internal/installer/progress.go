package installer

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
)

// Progress follows a running setup from what it says: where it is, what it is
// doing now and how much of the whole is done.
type Progress struct {
	stages  []*Stage
	cur     int      // the running stage, -1 before the first
	Log     []string // what setup printed, the newest last
	start   time.Time
	most    float64 // the furthest it got: a bar never goes back
	detail  string  // what the running stage is on, when it counts
	measure string  // and how far along: "12.4 / 38.1 MB", "43 of 180"
	real    float64 // the running stage's own count, 0 when it has none
	// what pacman said it brings, how many it has downloaded and installed
	packages map[string]bool
	got, put int
	Err      error
	Stopped  bool
	Ended    bool
	Elapsed  time.Duration
	Reboot   []string // why the machine needs a restart before iNiR is all there
}

func NewProgress(stages []*Stage) *Progress {
	return &Progress{stages: stages, cur: -1, start: time.Now()}
}

func (m *Progress) Stages() []*Stage { return m.stages }

// Failed is the stage that did not make it, nil when none did.
func (m *Progress) Failed() *Stage {
	for _, s := range m.stages {
		if s.Status == Failed {
			return s
		}
	}
	return nil
}

// Warnings is everything setup warned about, in order.
func (m *Progress) Warnings() (out []string) {
	for _, s := range m.stages {
		out = append(out, s.Warnings...)
	}
	return out
}

// Take follows one message from the running setup.
func (m *Progress) Take(msg any) {
	switch msg := msg.(type) {
	case EventMsg:
		m.event(msg)
	case OutputMsg:
		m.output(string(msg))
	case DoneMsg:
		m.Err, m.Ended = msg.Err, true
		m.Elapsed = time.Since(m.start)
		now := time.Now()
		for i, s := range m.stages {
			switch {
			case i == m.cur && msg.Err != nil:
				s.Status, s.End = Failed, now
			case i == m.cur:
				s.Status, s.End = Done, now
			case s.Status == Waiting:
				s.Status = Skipped
			}
		}
	}
}

var (
	// dnf numbers what it installs: "[43/180] Installing qt6-base".
	counted = regexp.MustCompile(`^\[\s*(\d+)/\s*(\d+)\] ((?:re)?installing|upgrading) (\S+)`)
	// pacman lists it all first, "Packages (180) qt6-base-6.12.1-1 …", then names each one twice, in the
	// system's language: "qt6-base-6.12.1-1-x86_64 downloading...", "installing qt6-base...".
	pacmanList = regexp.MustCompile(`^\S+ \((\d+)\) +(\S+-[^-\s]+-[^-\s]+(?: .*)?)$`)
	pacmanGets = regexp.MustCompile(`^(\S+)-[^-\s]+-[^-\s]+-(?:x86_64|aarch64|any) \S+\.\.\.$`)
	pacmanPuts = regexp.MustCompile(`^\S+ (\S+)\.\.\.$`)
	release    = regexp.MustCompile(`-[^-]+-[^-]+$`)
)

func (m *Progress) output(line string) {
	if i := strings.LastIndexByte(strings.TrimRight(line, "\r"), '\r'); i >= 0 {
		line = line[i+1:] // a progress meter redrawing itself: what a terminal would show last
	}
	line = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < ' ' {
			return -1
		}
		return r
	}, ansi.Strip(line)))
	// setup's own step header ("● ◉ ○ 2/7 Syncing files") says what the stages already do.
	if line == "" || strings.ContainsAny(line[:min(len(line), 4)], "●◉○") {
		return
	}
	if m.Log = append(m.Log, line); len(m.Log) > 2000 {
		m.Log = m.Log[len(m.Log)-1500:]
	}
	count := func(name string, n *int) {
		*n++
		m.detail, m.measure = name, fmt.Sprintf("%d of %d", *n, len(m.packages))
	}
	if c := counted.FindStringSubmatch(strings.ToLower(line)); c != nil {
		m.detail, m.measure = strings.TrimRight(c[4], ".…"), c[1]+" of "+c[2]
	} else if c := pacmanList.FindStringSubmatch(line); c != nil {
		m.packages, m.got, m.put = map[string]bool{}, 0, 0
		for _, p := range strings.Fields(c[2]) {
			m.packages[release.ReplaceAllString(p, "")] = true
		}
	} else if c := pacmanGets.FindStringSubmatch(line); c != nil && m.packages[c[1]] {
		count("downloading "+c[1], &m.got)
	} else if c := pacmanPuts.FindStringSubmatch(line); c != nil && m.packages[c[1]] {
		count("installing "+c[1], &m.put)
	}
}

func (m *Progress) event(e EventMsg) {
	now := time.Now()
	switch e.Kind {
	case "reboot":
		m.Reboot = append(m.Reboot, e.Text)
		return
	case "stage":
		for i, s := range m.stages {
			if s.Key != e.Text {
				continue
			}
			if m.cur >= 0 && m.stages[m.cur].Status == Running {
				m.stages[m.cur].Status, m.stages[m.cur].End = Done, now
			}
			for _, before := range m.stages[:i] {
				if before.Status == Waiting {
					before.Status = Skipped
				}
			}
			m.cur = i
			s.Status, s.Start = Running, now
			m.detail, m.measure, m.real = "", "", 0
			return
		}
		return
	}
	if m.cur < 0 {
		m.cur = 0
		m.stages[0].Status, m.stages[0].Start = Running, now
	}
	s := m.stages[m.cur]
	if e.Kind == "bytes" {
		f := strings.Split(e.Text, "\t")
		if len(f) != 3 {
			return
		}
		got, _ := strconv.ParseFloat(f[1], 64)
		total, _ := strconv.ParseFloat(f[2], 64)
		if total <= 0 || f[0] == "" {
			m.detail, m.measure, m.real = "", "", 0
			return
		}
		m.detail, m.measure, m.real = f[0], fmt.Sprintf("%.1f / %.1f MB", got/1e6, total/1e6), got/total
		return
	}
	s.Last = strings.TrimRight(e.Text, ".…")
	m.detail, m.measure, m.real = s.Last, "", 0
	if e.Kind == "warn" || e.Kind == "error" {
		s.Warnings = append(s.Warnings, e.Text)
	}
}

// Doing is the running stage, what it is on and how far along that is.
func (m *Progress) Doing() (stage, detail, measure string) {
	if m.cur < 0 {
		return "Starting", "", ""
	}
	return m.stages[m.cur].Title, m.detail, m.measure
}

// Fraction of the whole job done: finished stages by their usual weight, the
// running one by its own count or, without one, easing toward its share as its
// usual time passes.
func (m *Progress) Fraction() float64 {
	if m.Ended && m.Err == nil && !m.Stopped {
		return 1
	}
	var total, done float64
	for _, s := range m.stages {
		w := s.Expected.Seconds()
		switch s.Status {
		case Done, Failed, Skipped:
			done += w
		case Running:
			spent := time.Since(s.Start).Seconds()
			share := eased(spent / w)
			if m.real > 0 {
				share = m.real
			}
			if m.real > 0.02 { // slower than usual: the stage weighs what it is taking
				w = max(w, spent/m.real)
			}
			done += w * share
		}
		total += w
	}
	m.most = max(m.most, min(done/total, 0.99))
	return m.most
}

// eased is how much of a stage to show after x of its usual time: straight
// up to 90%, then creeping toward the end without reaching it.
func eased(x float64) float64 {
	if x < 0.9 {
		return x
	}
	return 0.9 + 0.1*(1-math.Exp(-(x-0.9)/0.3))
}

// Duration is how long, the way a person says it: 4s, 2m 05s, 1h 02m.
func Duration(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm %02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh %02dm", int(d.Hours()), int(d.Minutes())%60)
}
