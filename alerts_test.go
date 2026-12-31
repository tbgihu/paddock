package main

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// imageTroubles is what alerts and status say of refused images.
func imageTroubles(cfg *Config) string {
	var s []string
	for _, t := range troubles(alertInput{cfg: cfg, off: true, freeGB: -1}, time.Now()) {
		s = append(s, t.Text)
	}
	return strings.Join(s, "\n")
}

func TestTroubles(t *testing.T) {
	now := time.Now()
	cfg := defaultConfig()
	cfg.StateDir, cfg.AppID = t.TempDir(), "1"
	well := func() alertInput {
		return alertInput{cfg: cfg, status: &Status{Updated: now}, prog: &Progress{Steps: []Step{{ID: "linux", State: Done}}}, freeGB: 500}
	}
	if ts := troubles(well(), now); len(ts) != 0 {
		t.Errorf("a Mac that is well: %+v", ts)
	}
	for _, x := range []struct {
		id     string
		change func(*alertInput)
	}{
		{"controller", func(in *alertInput) { in.status = nil }},
		{"controller", func(in *alertInput) { in.status.Updated = now.Add(-3 * time.Minute) }},
		{"", func(in *alertInput) { in.status, in.off = nil, true }}, // switched off by its owner
		{"app", func(in *alertInput) { in.status.AppRejected, in.status.AppID = "no", "1" }},
		{"platform:linux", func(in *alertInput) { in.status.Offline = map[string]Offline{"linux": {}} }},
		{"peer:mini", func(in *alertInput) { in.status.Quiet = map[string]time.Time{"mini": now} }},
		{"maintain:macos", func(in *alertInput) { in.prog.Steps = []Step{{ID: "macos", State: Failed}} }},
		{"", func(in *alertInput) { in.prog.Steps, in.prog.Running = []Step{{ID: "macos", State: Failed}}, true }},
		{"disk", func(in *alertInput) { in.freeGB = cfg.MinFreeDiskGB - 1 }},
		{"", func(in *alertInput) { in.freeGB = -1 }},
		{"update:abc", func(in *alertInput) { in.refused.Commit = "abc" }},
		{"version:9.0.0", func(in *alertInput) { in.newest = release{"9.0.0", "def"} }},
		{"update:def", func(in *alertInput) { in.newest, in.refused.release = release{"9.0.0", "def"}, release{"9.0.0", "def"} }}, // never both
	} {
		in := well()
		x.change(&in)
		var ids []string
		for _, tr := range troubles(in, now) {
			ids = append(ids, tr.ID)
		}
		if got := strings.Join(ids, " "); got != x.id {
			t.Errorf("got %q, want %q", got, x.id)
		}
	}
}

// Told once per episode, only when it lasts, and once more when it is over.
func TestAlertsOncePerEpisode(t *testing.T) {
	down := []trouble{{ID: "controller", Text: "down", Over: "up"}}
	image := trouble{ID: "image:linux:x", Text: "image"}
	var m alertMemory
	for i, x := range []struct {
		found []trouble
		say   string
	}{
		{down, ""}, {nil, ""}, // a restart
		{down, ""}, {down, ""}, {down, "down"}, {down, ""}, {down, ""},
		{nil, ""}, {down, ""}, // a check that missed it
		{nil, ""}, {nil, "up"}, {nil, ""},
		{down, ""}, {down, ""}, {append(slices.Clone(down), image), "down"}, // a new episode
		{append(slices.Clone(down), image), ""}, {append(slices.Clone(down), image), "image"},
		{nil, ""}, {nil, "up"}, // the image's end is no news
	} {
		if got := strings.Join(m.tell(x.found), " "); got != x.say {
			t.Errorf("check %d: says %q, want %q", i, got, x.say)
		}
	}
	if len(m.Seen) != 0 {
		t.Errorf("remembers %v", m.Seen)
	}
}

func TestQuietMac(t *testing.T) {
	now := time.Now()
	peer := func(age time.Duration, laptop bool) Peer { return Peer{TS: now.Add(-age).Unix(), Laptop: laptop} }
	v := &coordView{peers: map[string]Peer{"dark": peer(9*time.Minute, false), "bye": peer(time.Minute, false),
		"laptop": peer(9*time.Minute, true), "here": peer(time.Minute, false)}}
	v.noteQuiet(map[string]Peer{"here": peer(0, false)}, now)
	if len(v.quiet) != 1 || v.quiet["dark"].IsZero() {
		t.Errorf("quiet: %v", v.quiet)
	}
	v.noteQuiet(map[string]Peer{"dark": peer(0, false)}, now)
	if len(v.quiet) != 0 {
		t.Errorf("back, and still quiet: %v", v.quiet)
	}
}

// A newer version is told of only once its signatures check out, and asked for once a day.
func TestLookForNewer(t *testing.T) {
	h := newHub(t)
	srv := httptest.NewServer(http.HandlerFunc(h.serve))
	defer srv.Close()
	src := source{api: srv.URL, archives: srv.URL, signers: h.pin()}
	was, number := sourceCommit, version
	t.Cleanup(func() { sourceCommit, version = was, number })
	version, sourceCommit = "0.1.0", base(h).Commit
	now := time.Now()
	var m alertMemory
	m.lookForNewer(t.Context(), src, now)
	if m.Newest != (release{}) {
		t.Fatalf("up to date, and tells of %q", m.Newest)
	}
	h.commit("release", nil)
	m.lookForNewer(t.Context(), src, now.Add(-25*time.Hour))
	if m.Newest != (release{}) {
		t.Errorf("tells of a commit without a release: %q", m.Newest)
	}
	signed := h.release("release", "0.1.1")
	m.lookForNewer(t.Context(), src, now.Add(-24*time.Hour))
	if m.Newest != (release{}) {
		t.Error("asked again within the day")
	}
	m.lookForNewer(t.Context(), src, now.Add(25*time.Hour))
	if m.Newest != signed {
		t.Fatalf("newest %q, want %q", m.Newest, signed)
	}
	if ts := troubles(alertInput{cfg: defaultConfig(), off: true, freeGB: -1, newest: m.Newest}, now); len(ts) != 1 || !strings.HasPrefix(ts[0].Text, "Paddock 0.1.1 is out") {
		t.Errorf("says %+v", ts)
	}
	h.release("stranger", "0.1.2")
	m.lookForNewer(t.Context(), src, now.Add(50*time.Hour))
	if m.Newest != (release{}) {
		t.Errorf("tells of a version signed by a stranger: %q", m.Newest)
	}
	srv.Close()
	m.lookForNewer(t.Context(), src, now.Add(75*time.Hour))
	if again := m.Checked.Add(24 * time.Hour); !again.Equal(now.Add(76 * time.Hour)) {
		t.Errorf("offline: asks again at %v", again)
	}
}

func TestAlertsPlist(t *testing.T) {
	c := exec.Command("/usr/bin/plutil", "-lint", "-")
	c.Stdin = strings.NewReader(alertsPlist())
	if out, err := c.CombinedOutput(); err != nil {
		t.Errorf("%s", out)
	}
}
