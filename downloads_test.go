package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// With downloads off, maintain fetches nothing and fails nothing: a Mac with an image keeps it,
// one without says so.
func TestDownloadsOff(t *testing.T) {
	cfg, _, _ := tartHarness(t)
	calls := filepath.Join(t.TempDir(), "calls")
	if err := os.WriteFile(filepath.Join(cfg.BinDir, "tart"), []byte("#!/bin/bash\necho \"$@\" >> "+calls+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := setDownloads(cfg, "off"); err != nil {
		t.Fatal(err)
	}
	run := func() map[string]Step {
		if err := Maintain(t.Context(), cfg, slog.New(slog.DiscardHandler)); err != nil {
			t.Fatal(err)
		}
		p, err := readProgress(cfg)
		if err != nil || p.Running {
			t.Fatalf("%v %+v", err, p)
		}
		steps := map[string]Step{}
		for _, s := range p.Steps {
			steps[s.ID] = s
		}
		return steps
	}
	runner := filepath.Join(cfg.RunnerCache, "actions-runner-linux-arm64-2.0.0.tar.gz")
	if err := os.Rename(runner, runner+".away"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"linux", "runners"} {
		if s := run()[id]; s.State != Skipped || s.Detail != "none here: downloads are off" {
			t.Errorf("%s, with nothing here: %+v", id, s)
		}
	}
	_ = os.Rename(runner+".away", runner)
	if s := run()["runners"]; s.State != Done || s.Detail != "actions/runner 2.0.0 kept: downloads are off" {
		t.Errorf("with a runner: %+v", s)
	}
	b := baseOf(cfg, "linux")
	_ = os.MkdirAll(b.files[0], 0o755)
	_ = os.WriteFile(b.state+".source", nil, 0o644)
	made := time.Date(2026, 11, 27, 12, 0, 0, 0, time.Local)
	_ = os.Chtimes(b.state+".source", made, made)
	if s := run()["linux"]; s.State != Done || s.Detail != "kept from 27 November: downloads are off" {
		t.Errorf("with one: %+v", s)
	}
	if fileExists(calls) {
		out, _ := os.ReadFile(calls)
		t.Errorf("tart was asked for: %s", out)
	}
	if got := imageTroubles(cfg); got != "" {
		t.Errorf("alerts nag: %s", got)
	}
}

// Switched off while maintain works: what is being fetched ends.
func TestDownloadsOffMeanwhile(t *testing.T) {
	cfg := defaultConfig()
	cfg.StateDir = t.TempDir()
	ctx, stop := whileDownloadsOn(t.Context(), cfg)
	defer stop()
	_ = setDownloads(cfg, "off")
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("carries on")
	}
}

// A platform whose runner software GitHub retired takes no jobs; one with no date, or whose date is to come, does.
func TestRetiredRunner(t *testing.T) {
	asked := 0
	answer := `{"registration_deprecates_at":null,"runtime_deprecates_at":null}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/me/app/actions/runners/deprecations/2.330.0" {
			asked++
			_, _ = w.Write([]byte(answer))
		}
	}))
	defer srv.Close()
	h := newHarness(t, 1)
	c := h.c
	c.gh = &GitHub{apiURL: srv.URL, http: srv.Client(), etags: map[string]etagEntry{}, token: "t", tokenExpiry: time.Now().Add(time.Hour)}
	c.cfg.RunnerCache = t.TempDir()
	c.cfg.Platforms = map[string]*Platform{"macos": {Driver: "tart", RunnerOS: "osx", MemoryGB: 4, Max: 1}}
	pkg := filepath.Join(c.cfg.RunnerCache, "actions-runner-osx-arm64-2.330.0.tar.gz")
	_ = os.WriteFile(pkg, nil, 0o644)
	for _, x := range []struct {
		answer  string
		retired bool
	}{
		{answer, false},
		{`{"registration_deprecates_at":null,"runtime_deprecates_at":"2999-01-01T00:00:00Z"}`, false},
		{`{"registration_deprecates_at":"2026-01-01T00:00:00Z","runtime_deprecates_at":"2999-01-01T00:00:00Z"}`, true},
		{`{"registration_deprecates_at":null,"runtime_deprecates_at":"2026-01-01T00:00:00Z"}`, true},
	} {
		c.mu.Lock()
		c.retired = nil
		c.mu.Unlock()
		answer = x.answer
		c.askRetired(t.Context(), "me/app")
		c.askRetired(t.Context(), "me/app") // not again so soon
		if got := c.runnerRetired(pkg); got != x.retired || (c.retiredVersion() == "2.330.0") != x.retired {
			t.Errorf("%s: retired %v, want %v", x.answer, got, x.retired)
		}
	}
	if asked != 4 {
		t.Errorf("asked %d times, want 4", asked)
	}
}
