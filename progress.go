package main

// Progress: what `maintain` is doing, step by step, in state/progress.json, so that
// `paddock setup` (and `paddock status`) can show it live without reading logs.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type StepState string

const (
	Waiting StepState = "waiting"
	Working StepState = "working"
	Done    StepState = "done"
	Failed  StepState = "failed"
	Skipped StepState = "skipped"
)

type Step struct {
	ID      string    `json:"id"`
	Title   string    `json:"title"`
	State   StepState `json:"state"`
	Detail  string    `json:"detail,omitempty"`
	Percent int       `json:"percent"` // -1: unknown
	Started time.Time `json:"started,omitempty"`
	Error   string    `json:"error,omitempty"`
}

type Progress struct {
	Running bool      `json:"running"`
	Started time.Time `json:"started"` // when this maintain run began
	Updated time.Time `json:"updated"`
	Steps   []Step    `json:"steps"`
}

// progressWriter is maintain's side: every change is written at once (atomically).
type progressWriter struct {
	mu   sync.Mutex
	path string
	p    Progress
}

func newProgress(cfg *Config) *progressWriter {
	w := &progressWriter{path: filepath.Join(cfg.StateDir, "progress.json")}
	w.p.Running, w.p.Started = true, time.Now()
	add := func(id, title string) {
		w.p.Steps = append(w.p.Steps, Step{ID: id, Title: title, State: Waiting, Percent: -1})
	}
	add("runners", "Runner software")
	for _, name := range []string{"linux", "macos", "windows"} {
		if _, ok := cfg.Platforms[name]; ok {
			add(name, platformTitle(name)+" image")
		}
	}
	w.flush()
	return w
}

func platformTitle(name string) string {
	switch name {
	case "linux":
		return "Ubuntu"
	case "macos":
		return "macOS"
	case "windows":
		return "Windows"
	}
	return name
}

func (w *progressWriter) set(id string, f func(*Step)) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for i := range w.p.Steps {
		if w.p.Steps[i].ID == id {
			s := &w.p.Steps[i]
			before := s.State
			f(s)
			if s.State == Working && before != Working {
				s.Started = time.Now()
			}
		}
	}
	w.flush()
}

func (w *progressWriter) start(id, detail string) {
	w.set(id, func(s *Step) { s.State, s.Detail, s.Percent, s.Error = Working, detail, -1, "" })
}
func (w *progressWriter) detail(id, detail string, pct int) {
	w.set(id, func(s *Step) { s.Detail, s.Percent = detail, pct })
}
func (w *progressWriter) done(id, detail string) {
	w.set(id, func(s *Step) { s.State, s.Detail, s.Percent = Done, detail, 100 })
}
func (w *progressWriter) skip(id, detail string) {
	w.set(id, func(s *Step) { s.State, s.Detail = Skipped, detail })
}
func (w *progressWriter) fail(id string, err error) {
	w.set(id, func(s *Step) { s.State, s.Error = Failed, err.Error() })
}

func (w *progressWriter) finish() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.p.Running = false
	w.flush()
}

func (w *progressWriter) flush() {
	w.p.Updated = time.Now()
	b, _ := json.MarshalIndent(w.p, "", "  ")
	tmp := w.path + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, w.path)
	}
}

func readProgress(cfg *Config) (*Progress, error) {
	b, err := os.ReadFile(filepath.Join(cfg.StateDir, "progress.json"))
	if err != nil {
		return nil, err
	}
	var p Progress
	return &p, json.Unmarshal(b, &p)
}

// ------------------------------------------------------------------ rendering

// Lines is a block of status lines redrawn in place on a terminal, one per step, the
// way package managers show their work. Elsewhere (a log), each line is printed once,
// when it changes.
type Lines struct {
	tty   bool
	drawn int
	last  map[string]string
	frame int
}

func NewLines() *Lines {
	fi, _ := os.Stdout.Stat()
	tty := fi != nil && fi.Mode()&os.ModeCharDevice != 0 && os.Getenv("TERM") != "dumb"
	if tty {
		fmt.Print("\x1b[?25l") // hide the cursor while redrawing
	}
	return &Lines{tty: tty, last: map[string]string{}}
}

// Close leaves the last frame on screen and the cursor below it.
func (l *Lines) Close() {
	if l.tty {
		fmt.Print("\x1b[?25h")
	}
}

// Note prints a line above the live block (a heading, an instruction).
func (l *Lines) Note(s string) {
	if l.tty && l.drawn > 0 {
		fmt.Printf("\x1b[%dA\x1b[J", l.drawn)
		l.drawn = 0
	}
	fmt.Println(s)
}

var spinner = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func (l *Lines) Draw(steps []Step) {
	l.frame++
	width := termWidth()
	var out []string
	for _, s := range steps {
		out = append(out, l.line(s, width))
	}
	if !l.tty {
		for i, s := range steps { // plain output: a line each time a step's state changes
			key := string(s.State) + s.Error
			if s.State == Working {
				key += s.Detail
				if s.Percent >= 0 {
					key += fmt.Sprint(s.Percent / 10)
				}
			}
			if l.last[s.ID] != key {
				l.last[s.ID] = key
				fmt.Println(strings.TrimSpace(stripANSI(out[i])))
			}
		}
		return
	}
	var b strings.Builder
	if l.drawn > 0 {
		fmt.Fprintf(&b, "\x1b[%dA", l.drawn)
	}
	for _, line := range out {
		b.WriteString("\x1b[2K" + line + "\n")
	}
	b.WriteString("\x1b[J")
	fmt.Print(b.String())
	l.drawn = len(out)
}

const (
	green = "\x1b[32m"
	red   = "\x1b[31m"
	dim   = "\x1b[2m"
	bold  = "\x1b[1m"
	reset = "\x1b[0m"
)

func (l *Lines) line(s Step, width int) string {
	mark, color := "○", dim
	switch s.State {
	case Done:
		mark, color = "✓", green
	case Failed:
		mark, color = "✗", red
	case Skipped:
		mark, color = "-", dim
	case Working:
		mark, color = spinner[l.frame%len(spinner)], ""
	}
	detail := s.Detail
	if s.State == Waiting && detail == "" {
		detail = "waiting"
	}
	if s.State == Failed {
		detail = s.Error
	}
	if s.State == Working {
		if s.Percent >= 0 {
			detail = bar(s.Percent, 20) + fmt.Sprintf(" %3d%%  ", s.Percent) + detail
		}
		if !s.Started.IsZero() && time.Since(s.Started) > 5*time.Second {
			detail += dim + "  " + since(s.Started) + reset
		}
	}
	text := fmt.Sprintf("%s%s%s %-16s %s", color, mark, reset, s.Title, detail)
	return clip(text, width)
}

func bar(pct, n int) string {
	full := pct * n / 100
	return green + strings.Repeat("━", full) + reset + dim + strings.Repeat("━", n-full) + reset
}

func since(t time.Time) string {
	d := time.Since(t).Round(time.Second)
	if d < time.Minute {
		return d.String()
	}
	if d < time.Hour {
		return fmt.Sprintf("%d min", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh %02dm", int(d.Hours()), int(d.Minutes())%60)
}

// clip shortens a line to the terminal's width, counting visible characters only, so
// that a redraw never wraps.
func clip(s string, width int) string {
	if width <= 0 {
		return s
	}
	var b strings.Builder
	visible, esc := 0, false
	for _, r := range s {
		switch {
		case r == '\x1b':
			esc = true
		case esc:
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
				esc = false
			}
		default:
			if visible >= width-1 {
				return b.String() + reset
			}
			visible++
		}
		b.WriteRune(r)
	}
	return b.String()
}

func stripANSI(s string) string {
	var b strings.Builder
	esc := false
	for _, r := range s {
		switch {
		case r == '\x1b':
			esc = true
		case esc:
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
				esc = false
			}
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
