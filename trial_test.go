package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func trialTimes(t *testing.T) {
	old := [3]time.Duration{trialStart, trialHold, trialEvery}
	trialStart, trialHold, trialEvery = 60*time.Millisecond, 40*time.Millisecond, 2*time.Millisecond
	t.Cleanup(func() { trialStart, trialHold, trialEvery = old[0], old[1], old[2] })
}

func wellStatus(pid int) *Status {
	return &Status{PID: pid, Updated: time.Now(), Discovered: time.Now(), Sets: []SetStatus{{}, {Connected: true}}}
}

func TestHealthy(t *testing.T) {
	for _, x := range []struct {
		what   string
		pid    int
		change func(*Status)
		want   string
	}{
		{"well", 7, func(*Status) {}, ""},
		{"serving nothing", 7, func(s *Status) { s.Sets = nil }, ""},
		{"not running", 0, func(s *Status) { s.PID = 0 }, "it does not start"},
		{"the old one's report", 8, func(*Status) {}, "it does not start"},
		{"hung", 7, func(s *Status) { s.Updated = time.Now().Add(-3 * time.Minute) }, "it does not start"},
		{"rejected", 7, func(s *Status) { s.AppRejected = "no" }, "it does not reach GitHub"},
		{"no repositories read", 7, func(s *Status) { s.Discovered = time.Time{} }, "it does not reach GitHub"},
		{"no session", 7, func(s *Status) { s.Sets[1].Connected = false }, "it gets no connection for GitHub's jobs"},
	} {
		st := wellStatus(7)
		x.change(st)
		if got := healthy(x.pid, st); got != x.want {
			t.Errorf("%s: %q, want %q", x.what, got, x.want)
		}
	}
	if healthy(7, nil) == "" {
		t.Error("no report at all is well")
	}
}

// An update's trial: which version ends up installed, and whether the new one is refused.
func TestJudge(t *testing.T) {
	trialTimes(t)
	n := 0
	restarts := func() int { n++; return 100 + n } // another process each time
	for _, x := range []struct {
		what         string
		newPID       func() int
		newStatus    func(pid int) *Status
		oldWell      bool
		github       bool
		back, refuse bool
	}{
		{what: "works", newPID: func() int { return 7 }, newStatus: wellStatus, github: true},
		{what: "never starts", newPID: func() int { return 0 }, newStatus: func(int) *Status { return nil }, oldWell: true, github: true, back: true, refuse: true},
		{what: "keeps restarting", newPID: restarts, newStatus: func(int) *Status { return wellStatus(100 + n) }, oldWell: true, github: true, back: true, refuse: true},
		{what: "never connects", newPID: func() int { return 7 }, newStatus: func(p int) *Status { s := wellStatus(p); s.Sets[1].Connected = false; return s },
			oldWell: true, github: true, back: true, refuse: true},
		{what: "GitHub is down", newPID: func() int { return 0 }, newStatus: func(int) *Status { return nil }, oldWell: true},
		{what: "GitHub is half down: the old one fails too", newPID: func() int { return 0 }, newStatus: func(int) *Status { return nil }, github: true, back: true},
		{what: "the App is rejected", newPID: func() int { return 7 }, newStatus: func(p int) *Status { return &Status{PID: p, Updated: time.Now(), AppRejected: "no"} },
			oldWell: true, github: true},
	} {
		back := false
		w := trialWatch{
			pid: func() int {
				if back {
					return 6
				}
				return x.newPID()
			},
			status: func() *Status {
				if !back {
					return x.newStatus(7)
				}
				if x.oldWell {
					return wellStatus(6)
				}
				return nil
			},
			github: func() bool { return x.github },
		}
		refuse, err := judge(t.Context(), w, func() error { back = true; return nil })
		if back != x.back || (refuse != "") != x.refuse || (err != nil) != x.back {
			t.Errorf("%s: back %v, refused %q, %v; want back %v, refused %v", x.what, back, refuse, err, x.back, x.refuse)
		}
	}
	w := trialWatch{pid: func() int { return 0 }, status: func() *Status { return nil }, github: func() bool { return true }}
	if _, err := judge(t.Context(), w, func() error { return errors.New("disk") }); err == nil || !strings.Contains(err.Error(), "paddock setup") {
		t.Errorf("a way back that fails: %v", err)
	}
}

// What an update replaces comes back exactly, with its modes, and nothing of the new stays.
func TestKeepAndPutBack(t *testing.T) {
	d := t.TempDir()
	dir, previous, plist := filepath.Join(d, "paddock"), filepath.Join(d, "paddock.previous"), filepath.Join(d, "x.plist")
	write := func(p, s string, mode os.FileMode) {
		t.Helper()
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(dir+"/bin/paddock", "old", 0o755)
	write(dir+"/.tart.version", "1", 0o644)
	_ = os.Symlink(dir+"/tart.app/tart", dir+"/bin/tart")
	write(plist, "old plist", 0o644)
	write(previous+"/stale", "of an install cut short", 0o644)
	if err := keepInstalled(dir, previous, []string{plist, filepath.Join(d, "none.plist")}); err != nil {
		t.Fatal(err)
	}
	was, _ := exec.Command("/bin/ls", "-lR", dir).Output()
	write(dir+"/bin/paddock", "new", 0o755)
	write(dir+"/bin/added", "new", 0o755)
	write(dir+"/.tart.version", "2", 0o644)
	plists, err := putBack(dir, previous)
	if err != nil || string(plists["x.plist"]) != "old plist" || len(plists) != 1 {
		t.Fatalf("%v %q", err, plists)
	}
	if is, _ := exec.Command("/bin/ls", "-lR", dir).Output(); string(is) != string(was) {
		t.Errorf("put back:\n%s\nwant\n%s", is, was)
	}
	if b, _ := os.ReadFile(dir + "/bin/paddock"); string(b) != "old" {
		t.Errorf("the program is %q", b)
	}
	if fileExists(previous) {
		t.Error("the copy stays")
	}
}

func TestWellStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w := trialWatch{pid: func() int { return 0 }, status: func() *Status { return nil }}
	if w.well(ctx) == "" {
		t.Error("cut short is well")
	}
}

// A new version is on trial only beside one that is well now; setup says so only then.
func TestTrialRuns(t *testing.T) {
	well := &Status{PID: 7, Updated: time.Now(), Discovered: time.Now(), Sets: []SetStatus{{Connected: true}}}
	old := *well // an installed version from before it reported its connections
	old.Sets = []SetStatus{{}}
	for _, x := range []struct {
		name   string
		newApp bool
		pid    int
		st     *Status
		want   bool
	}{
		{"beside one that is well", false, 7, well, true},
		{"with a new App", true, 7, well, false},
		{"beside one that doesn't run", false, 0, well, false},
		{"beside one that never reported", false, 7, nil, false},
		{"beside one that says too little", false, 7, &old, false},
	} {
		w := trialWatch{pid: func() int { return x.pid }, status: func() *Status { return x.st }}
		if got := trialRuns("/nowhere/paddock", x.newApp, w); got != x.want {
			t.Errorf("%s: %v", x.name, got)
		}
	}
}

func TestServiceIs(t *testing.T) {
	controller, maintain := daemon{Name: "controller"}, daemon{Name: "maintain"}
	for want, off := range map[string][][]daemon{
		"running":      {nil, {maintain}},
		"switched off": {{controller}, {maintain, controller}},
	} {
		for _, o := range off {
			if got := serviceIs(o); !strings.Contains(got, want) {
				t.Errorf("%d off: %q", len(o), got)
			}
		}
	}
}
