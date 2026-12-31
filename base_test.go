package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeTart is a tart whose VMs are folders with a disk.img: "clone" copies one, "exec" runs
// nothing and fails for a VM whose disk says "broken". "run" stays up until "stop".
const fakeTart = `#!/bin/bash
v="$TART_HOME/vms"
case $1 in
  fqn) cat "$TART_HOME/digest" ;;
  get) [ -d "$v/$2" ] ;;
  clone) s="$v/$2"; [ -d "$s" ] || s="$TART_HOME/image"; [ ! -e "$v/$3" ] && cp -R "$s" "$v/$3" ;;
  set) ;;
  run) rm -f "$v/$2/stopped"; until [ -e "$v/$2/stopped" ] || [ ! -d "$v/$2" ]; do sleep 0.02; done ;;
  stop) touch "$v/$2/stopped" ;;
  delete) rm -rf "$v/$2" ;;
  exec) shift; [ "$1" = -i ] && { shift; cat >/dev/null; }
    echo "$1" >>"$TART_HOME/execs"
    case "$*" in *Runner.Listener*) ! grep -q broken "$v/$1/disk.img" ;; esac ;;
esac
`

// tartHarness is a Mac with fakeTart, its image, and a runner's package.
func tartHarness(t *testing.T) (cfg *Config, image func(digest, disk string), disk func(suffix string) string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("TART_HOME", home)
	keychain := unlockKeychain
	unlockKeychain = func() error { return nil }
	t.Cleanup(func() { unlockKeychain = keychain })
	cfg = defaultConfig()
	cfg.StateDir, cfg.LogDir, cfg.BinDir, cfg.RunnerCache = shortDir(t), t.TempDir(), t.TempDir(), t.TempDir()
	cfg.Softnet, cfg.Nice = false, 0
	cfg.Platforms["linux"].Provision = "true"
	for path, b := range map[string]string{filepath.Join(cfg.BinDir, "tart"): fakeTart,
		filepath.Join(cfg.RunnerCache, "actions-runner-linux-arm64-2.0.0.tar.gz"): "package"} {
		if err := os.WriteFile(path, []byte(b), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{"vms", "image"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	image = func(digest, disk string) {
		os.WriteFile(filepath.Join(home, "digest"), []byte(digest), 0o644)
		os.WriteFile(filepath.Join(home, "image", "disk.img"), []byte(disk), 0o644)
	}
	disk = func(suffix string) string {
		b, _ := os.ReadFile(filepath.Join(tartDir(BaseName(cfg.Platforms["linux"].Image)+suffix), "disk.img"))
		return string(b)
	}
	return cfg, image, disk
}

func build(cfg *Config) (string, error) {
	return buildBase(context.Background(), cfg, "linux", cfg.Platforms["linux"], slog.New(slog.DiscardHandler), func(string) {})
}

func TestBuildBaseTriesBeforeItSwaps(t *testing.T) {
	if githubTunnel() != "" {
		t.Skip("this Mac's route to GitHub goes through a VPN")
	}
	cfg, image, disk := tartHarness(t)
	b := baseOf(cfg, "linux")

	image("d1", "broken 0")
	if _, err := build(cfg); err == nil || disk("") != "" {
		t.Fatalf("a first image that fails its trial: err %v, base %q", err, disk(""))
	}
	if _, refused := b.refused(); refused {
		t.Fatal("refused with nothing to compare it to")
	}
	image("d1", "one")
	if note, err := build(cfg); err != nil || note != "ready" || disk("") != "one" || b.onTrial() {
		t.Fatalf("first image: %q %v, base %q, on trial %v", note, err, disk(""), b.onTrial())
	}
	image("d2", "two")
	if note, err := build(cfg); err != nil || note != "ready" || disk("") != "two" || disk(previousBase) != "one" {
		t.Fatalf("second image: %q %v, base %q, previous %q", note, err, disk(""), disk(previousBase))
	}

	// An image that fails where the current one works is refused, and not tried again.
	image("d3", "broken 3")
	if note, err := build(cfg); err != nil || note != keptPrevious || disk("") != "two" {
		t.Fatalf("broken image: %q %v, base %q", note, err, disk(""))
	}
	if !strings.Contains(imageTroubles(cfg), "The newest Ubuntu image did not work here") {
		t.Errorf("status says %q", imageTroubles(cfg))
	}
	os.Remove(filepath.Join(tartHome(), "execs"))
	if note, err := build(cfg); err != nil || note != keptPrevious || fileExists(filepath.Join(tartHome(), "execs")) {
		t.Fatalf("the same image again: %q %v, and it was booted: %v", note, err, fileExists(filepath.Join(tartHome(), "execs")))
	}
	image("d4", "four")
	if _, err := build(cfg); err != nil || disk("") != "four" || imageTroubles(cfg) != "" {
		t.Fatalf("the next image: %v, base %q, status %q", err, disk(""), imageTroubles(cfg))
	}

	// One that fails where the current one fails too says nothing about the image.
	os.WriteFile(filepath.Join(tartDir(BaseName(cfg.Platforms["linux"].Image)), "disk.img"), []byte("broken 4"), 0o644)
	image("d5", "broken 5")
	if _, err := build(cfg); err == nil || imageTroubles(cfg) != "" {
		t.Fatalf("this Mac's own trouble: err %v, status %q", err, imageTroubles(cfg))
	}
	left, _ := filepath.Glob(filepath.Join(tartHome(), "vms", "*"))
	for _, l := range left {
		if strings.HasSuffix(l, nextBase) || strings.HasSuffix(l, "-trial") {
			t.Errorf("left behind: %s", l)
		}
	}
}

func TestBuildBaseKeepsNoPreviousOnAFullDisk(t *testing.T) {
	if githubTunnel() != "" {
		t.Skip("this Mac's route to GitHub goes through a VPN")
	}
	cfg, image, disk := tartHarness(t)
	image("d1", "one")
	if _, err := build(cfg); err != nil {
		t.Fatal(err)
	}
	diskFull.Store(true)
	defer diskFull.Store(false)
	image("d2", "two")
	if _, err := build(cfg); err != nil || disk("") != "two" || disk(previousBase) != "" {
		t.Fatalf("%v, base %q, previous %q", err, disk(""), disk(previousBase))
	}
}

// The first job VMs of a new base decide: they start, and it stays, or they can't, and the
// previous one is back.
func TestNewBaseOnTrial(t *testing.T) {
	h := newHarness(t, 2)
	t.Setenv("TART_HOME", t.TempDir())
	b := baseOf(h.c.cfg, "macos")
	put := func(suffix, disk string) {
		os.MkdirAll(b.files[0]+suffix, 0o755)
		os.WriteFile(filepath.Join(b.files[0]+suffix, "disk.img"), []byte(disk), 0o644)
	}
	disk := func() string { d, _ := os.ReadFile(filepath.Join(b.files[0], "disk.img")); return string(d) }
	swapIn := func(source, disk string) {
		t.Helper()
		put(nextBase, disk)
		if err := b.install(source, true); err != nil {
			t.Fatal(err)
		}
	}
	why := errors.New("boot: no")
	put("", "one")
	writeWhole(b.state+".source", []byte("s1"))

	swapIn("s2", "two")
	h.c.cannotStart("macos", "r1", time.Now(), why)
	h.c.reachable("macos") // a failure, then a runner: not in a row
	h.c.cannotStart("macos", "r2", time.Now(), why)
	if disk() != "two" || !b.onTrial() {
		t.Fatalf("after one failure: base %q, on trial %v", disk(), b.onTrial())
	}
	h.c.reachable("macos")
	h.c.reachable("macos")
	if disk() != "two" || b.onTrial() {
		t.Fatalf("after %d runners: base %q, on trial %v", trialStarts, disk(), b.onTrial())
	}

	swapIn("s3", "three")
	start := time.Now()
	h.c.cannotStart("macos", "r3", start, why)
	h.c.cannotStart("macos", "r4", start, why) // started with r3: the same failure
	if disk() != "three" {
		t.Fatal("two VMs that failed together count as one")
	}
	h.c.cannotStart("macos", "r5", time.Now(), why)
	if r, _ := b.refused(); disk() != "two" || b.source() != "s2" || r.Source != "s3" || b.onTrial() {
		t.Fatalf("after two failures: base %q from %q, refused %+v, on trial %v", disk(), b.source(), r, b.onTrial())
	}
	if !h.c.netOK("macos") {
		t.Error("the previous base tries at once")
	}
	h.c.cannotStart("macos", "r6", time.Now(), why)
	if _, refused := b.refused(); refused || disk() != "two" {
		t.Errorf("the previous one fails too: refused %v, base %q", refused, disk())
	}
}

// Cut short between its steps, a swap leaves a base, and the next build mends the rest.
func TestInstallCutShort(t *testing.T) {
	cfg := defaultConfig()
	cfg.StateDir = t.TempDir()
	dir := t.TempDir()
	cfg.Platforms["windows"].BaseDisk, cfg.Platforms["windows"].EFIVars = filepath.Join(dir, "base.qcow2"), filepath.Join(dir, "efi-vars.fd")
	b := baseOf(cfg, "windows")
	for _, f := range b.files {
		os.WriteFile(f, []byte("old"), 0o444)
		os.WriteFile(f+nextBase, []byte("new"), 0o444)
	}
	if err := swapFiles(b.files[0]+nextBase, b.files[0]); err != nil { // and then the power goes
		t.Fatal(err)
	}
	for _, f := range b.files {
		os.WriteFile(f+nextBase+"2", []byte("new"), 0o444)
		os.Rename(f+nextBase+"2", f+nextBase)
	}
	if err := b.install("s", true); err != nil {
		t.Fatal(err)
	}
	for _, f := range b.files {
		if got, _ := os.ReadFile(f); string(got) != "new" {
			t.Errorf("%s = %q", f, got)
		}
	}
	if !b.onTrial() || b.source() != "s" {
		t.Errorf("on trial %v, source %q", b.onTrial(), b.source())
	}
}
