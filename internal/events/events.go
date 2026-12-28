// Package events is what a job started by `inir update` or `inir install` tells
// the screen that shows it: one "kind<TAB>text" line at a time on the
// descriptor INIR_EVENTS_FD names, the same one setup's inir_event writes to.
package events

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MeterEnv is set by a screen that understands "bytes" lines; an older one
// would show them as text.
const MeterEnv = "INIR_EVENTS_BYTES"

var out = sync.OnceValue(func() *os.File {
	fd, err := strconv.Atoi(os.Getenv("INIR_EVENTS_FD"))
	if err != nil || fd < 3 || os.Getenv(MeterEnv) == "" {
		return nil
	}
	return os.NewFile(uintptr(fd), "events")
})

// Meter adds up what several downloads at once have brought, and says so ten
// times a second at most.
type Meter struct {
	mu         sync.Mutex
	w          io.Writer
	names      []string
	got, total int64
	said       time.Time
}

type meterKey struct{}

// WithMeter gives the downloads under ctx one meter between them.
func WithMeter(ctx context.Context) context.Context {
	if f := out(); f != nil {
		return context.WithValue(ctx, meterKey{}, &Meter{w: f})
	}
	return ctx
}

type part struct {
	*Meter
	name        string
	got, expect int64
}

// Download is a writer that counts one download of size bytes for ctx's
// meter; finished (or given up) it is closed with whether it arrived.
func Download(ctx context.Context, name string, size int64) (w io.Writer, end func(arrived bool)) {
	m, _ := ctx.Value(meterKey{}).(*Meter)
	if m == nil || size <= 0 {
		return io.Discard, func(bool) {}
	}
	p := &part{Meter: m, name: name, expect: size}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.total += size
	m.names = append(m.names, name)
	m.say(true)
	return p, p.end
}

func (p *part) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.got += int64(len(b))
	p.Meter.got += int64(len(b))
	p.say(false)
	return len(b), nil
}

func (p *part) end(arrived bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, n := range p.names {
		if n == p.name {
			p.names = append(p.names[:i], p.names[i+1:]...)
			break
		}
	}
	if !arrived { // the next attempt counts it from nothing
		p.total -= p.expect
		p.Meter.got -= p.got
	}
	p.say(true)
}

func (m *Meter) say(now bool) {
	if !now && time.Since(m.said) < 100*time.Millisecond {
		return
	}
	m.said = time.Now()
	fmt.Fprintf(m.w, "bytes\t%s\t%d\t%d\n", strings.Join(m.names, ", "), m.got, m.total)
}
