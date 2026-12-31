package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeBuild is build-image.sh as far as buildWindows sees it: it makes the next base from
// what the ISO holds, and says what it is.
const fakeBuild = `#!/bin/bash
out=$2
[[ ! -f $out/hang ]] || { sleep 60 & trap 'kill $!; touch "$out/ended"; exit 143' TERM; touch "$out/hangs"; wait; }
[[ ! -f $out/breaks ]] || { echo "it broke"; exit 1; }
echo "==> installing"
cp "$1" "$out/base.qcow2-next"; echo vars >"$out/efi-vars.fd-next"
echo "image: $(cat "$out/says")"
`

type windowsHarness struct {
	cfg   *Config
	p     *Platform
	b     baseImage
	dir   string
	tried []string         // the bases tried, by what they hold
	fails map[string]error // what a trial of a base that holds this ends with
}

func newWindowsHarness(t *testing.T) *windowsHarness {
	cfg := defaultConfig()
	root := t.TempDir()
	cfg.StateDir, cfg.LogDir, cfg.RunnerCache = shortDir(t), t.TempDir(), t.TempDir()
	cfg.BinDir = filepath.Join(root, "bin")
	h := &windowsHarness{cfg: cfg, p: cfg.Platforms["windows"], dir: filepath.Join(root, "image"), fails: map[string]error{}}
	h.p.BaseDisk, h.p.EFIVars = filepath.Join(h.dir, "base.qcow2"), filepath.Join(h.dir, "efi-vars.fd")
	h.b = baseOf(cfg, "windows")
	for _, d := range []string{h.dir, filepath.Join(root, "windows")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h.write(t, filepath.Join(root, "windows", "build-image.sh"), fakeBuild)
	h.write(t, filepath.Join(cfg.RunnerCache, "actions-runner-win-arm64-2.0.0.zip"), "package")
	h.write(t, filepath.Join(h.dir, "says"), `{"version":"26H2","build":"26300.1","missing":""}`)
	old := tryWindows
	t.Cleanup(func() { tryWindows = old })
	tryWindows = func(_ context.Context, _ *Config, _, suffix string, _ *os.File) error {
		s := h.disk(suffix)
		h.tried = append(h.tried, s)
		return h.fails[s]
	}
	return h
}

func (h *windowsHarness) write(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o755); err != nil {
		t.Fatal(err)
	}
}

func (h *windowsHarness) disk(suffix string) string {
	b, _ := os.ReadFile(h.p.BaseDisk + suffix)
	return string(b)
}

// iso puts an ISO that holds s in place; each is of another time.
func (h *windowsHarness) iso(t *testing.T, s string) {
	t.Helper()
	h.write(t, WindowsISO(h.p), s)
	at := time.Unix(1_700_000_000+int64(len(s))*1000, 0)
	if err := os.Chtimes(WindowsISO(h.p), at, at); err != nil {
		t.Fatal(err)
	}
}

// age makes the image there is look d old.
func (h *windowsHarness) age(t *testing.T, d time.Duration) {
	t.Helper()
	w := parseWindows(h.b.source())
	w.Built = time.Now().Add(-d)
	h.write(t, h.b.state+".source", w.String())
}

func (h *windowsHarness) build(t *testing.T) (Step, error) {
	t.Helper()
	h.tried = nil
	prog := newProgress(h.cfg)
	err := buildWindows(t.Context(), h.cfg, h.p, slog.New(slog.DiscardHandler), prog, "windows")
	prog.finish()
	p, _ := readProgress(h.cfg)
	for _, s := range p.Steps {
		if s.ID == "windows" {
			return s, err
		}
	}
	return Step{}, err
}

// The image is built once there is an ISO, stays for a month, and is then built anew from the
// same ISO; the one before stays beside it until jobs have started from the new one.
func TestWindowsBuiltAnewMonthly(t *testing.T) {
	h := newWindowsHarness(t)
	if s, err := h.build(t); err != nil || s.State != Skipped {
		t.Fatalf("without an ISO: %+v, %v", s, err)
	}
	h.iso(t, "one")
	s, err := h.build(t)
	if err != nil || s.State != Done || h.disk("") != "one" || h.b.onTrial() || !strings.Contains(s.Detail, "26H2, build 26300.1") {
		t.Fatalf("first build: %+v, %v, base %q", s, err, h.disk(""))
	}
	if !fileExists(WindowsISO(h.p)) {
		t.Fatal("the ISO is gone: nothing to refresh from")
	}
	h.age(t, windowsEvery-time.Hour)
	if _, err := h.build(t); err != nil || h.tried != nil {
		t.Fatalf("within the month: %v, tried %q", err, h.tried)
	}
	h.age(t, windowsEvery+time.Hour)
	if _, err := h.build(t); err != nil || len(h.tried) != 1 || !h.b.onTrial() {
		t.Fatalf("after a month: %v, tried %q, on trial %v", err, h.tried, h.b.onTrial())
	}
	if w := parseWindows(h.b.source()); time.Since(w.Built) > time.Minute {
		t.Errorf("built %v", w.Built)
	}
	h.iso(t, "newer")
	if _, err := h.build(t); err != nil || h.disk("") != "newer" || h.disk(previousBase) != "one" {
		t.Errorf("a new ISO: %v, base %q, previous %q", err, h.disk(""), h.disk(previousBase))
	}
}

// Whatever goes wrong with the next image, jobs keep the one they have.
func TestWindowsRefreshFails(t *testing.T) {
	h := newWindowsHarness(t)
	h.iso(t, "one")
	if _, err := h.build(t); err != nil {
		t.Fatal(err)
	}
	keeps := func(what string) {
		t.Helper()
		if h.disk("") != "one" || h.disk(nextBase) != "" || h.b.onTrial() {
			t.Errorf("%s: base %q, next %q, on trial %v", what, h.disk(""), h.disk(nextBase), h.b.onTrial())
		}
	}
	h.iso(t, "newer")

	h.write(t, filepath.Join(h.dir, "breaks"), "")
	if _, err := h.build(t); err == nil || !strings.Contains(err.Error(), "it broke") {
		t.Errorf("a build that breaks: %v", err)
	}
	keeps("a build that breaks")
	os.Remove(filepath.Join(h.dir, "breaks"))

	h.write(t, filepath.Join(h.dir, "says"), `{"version":"26H2","build":"26300.1","missing":"no network"}`)
	if _, err := h.build(t); err == nil || !strings.Contains(err.Error(), "no network") {
		t.Errorf("without its updates: %v", err)
	}
	keeps("without its updates")
	h.write(t, filepath.Join(h.dir, "says"), `{"version":"26H2","build":"26300.2","missing":""}`)

	// This Mac's trouble, as the current one fails too: tried again next time.
	h.fails["newer"], h.fails["one"] = errors.New("no runner"), errors.New("no runner")
	if _, err := h.build(t); err == nil || len(h.tried) != 2 {
		t.Errorf("both fail: %v, tried %q", err, h.tried)
	}
	if _, refused := h.b.refused(); refused {
		t.Error("both fail, and the new one is refused")
	}
	keeps("both fail")

	// The image's: refused, for a month or until the ISO changes.
	delete(h.fails, "one")
	if s, err := h.build(t); err != nil || s.Detail != keptPrevious {
		t.Errorf("a bad image: %+v, %v", s, err)
	}
	keeps("a bad image")
	if s, err := h.build(t); err != nil || s.Detail != keptPrevious || h.tried != nil {
		t.Errorf("a refused image: %+v, %v, tried %q", s, err, h.tried)
	}
	h.iso(t, "newest")
	if _, err := h.build(t); err != nil || h.disk("") != "newest" {
		t.Errorf("another ISO: %v, base %q", err, h.disk(""))
	}
	if _, refused := h.b.refused(); refused {
		t.Error("the refusal outlives the image that works")
	}
}

// Jobs that can't start from the new image bring the previous one back, which then stays a month.
func TestWindowsGoesBack(t *testing.T) {
	h := newWindowsHarness(t)
	h.iso(t, "one")
	_, _ = h.build(t)
	h.iso(t, "newer")
	if _, err := h.build(t); err != nil || h.disk("") != "newer" {
		t.Fatal(err, h.disk(""))
	}
	if err := h.b.rollBack(errors.New("no runner")); err != nil || h.disk("") != "one" {
		t.Fatal(err, h.disk(""))
	}
	if s, err := h.build(t); err != nil || s.Detail != keptPrevious || h.tried != nil {
		t.Errorf("%+v, %v, tried %q", s, err, h.tried)
	}
}

// A first image that lacks updates serves jobs, and is built anew at the next run.
func TestWindowsFirstLacksUpdates(t *testing.T) {
	h := newWindowsHarness(t)
	h.iso(t, "one")
	h.write(t, filepath.Join(h.dir, "says"), `{"version":"26H2","build":"26300.1","missing":"KB1"}`)
	if s, err := h.build(t); err != nil || h.disk("") != "one" || !strings.Contains(s.Detail, "without all") {
		t.Fatalf("%+v, %v", s, err)
	}
	h.write(t, filepath.Join(h.dir, "says"), `{"version":"26H2","build":"26300.2","missing":""}`)
	if s, err := h.build(t); err != nil || !strings.Contains(s.Detail, "26300.2") {
		t.Errorf("%+v, %v", s, err)
	}
}

// An image from before Paddock kept ISOs has none to be built anew from: it says so, and
// `paddock setup --windows` asks for one. So does one whose Windows gets no more updates.
func TestWindowsNeedsISO(t *testing.T) {
	h := newWindowsHarness(t)
	h.write(t, h.p.BaseDisk, "old")
	h.write(t, h.p.EFIVars, "vars")
	made := time.Now().Add(-90 * 24 * time.Hour)
	os.Chtimes(h.p.BaseDisk, made, made)
	s, err := h.build(t)
	if err != nil || !wantsISO(s, true) || wantsISO(s, false) {
		t.Errorf("%+v, %v", s, err)
	}
	if old := windowsOld(h.cfg, time.Now()); !strings.Contains(old, made.Format("2 January")) {
		t.Errorf("old: %q", old)
	}
	h.iso(t, "one")
	if s, err = h.build(t); err != nil || h.disk("") != "one" || wantsISO(s, true) {
		t.Errorf("given an ISO: %+v, %v", s, err)
	}
	if old := windowsOld(h.cfg, time.Now()); old != "" {
		t.Errorf("renewed: %q", old)
	}
	w := parseWindows(h.b.source())
	for v, day := range map[string]string{"25H2": "2027-10-12", "26H2": "2028-10-10"} { // Microsoft's lifecycle page
		if got := (windowsImage{Version: v}).ends().Format(time.DateOnly); got != day {
			t.Errorf("%s ends %s, not %s", v, got, day)
		}
	}
	if after := w.ends().AddDate(0, 0, 1); !strings.HasSuffix(w.note(w.ISO, after), needsISO) || !strings.Contains(windowsOld(h.cfg, after), "no longer updates") {
		t.Errorf("after its end: %q, %q", w.note(w.ISO, after), windowsOld(h.cfg, after))
	}
	if err := setDownloads(h.cfg, "off"); err != nil || windowsOld(h.cfg, w.ends().AddDate(1, 0, 0)) != "" {
		t.Error("a Mac that saves data is told to renew it")
	}
}

// Downloads switched off end a build under way, and what it started.
func TestWindowsBuildEnds(t *testing.T) {
	h := newWindowsHarness(t)
	h.write(t, filepath.Join(h.dir, "hang"), "")
	ctx, stop := context.WithCancel(t.Context())
	go func() {
		for !fileExists(filepath.Join(h.dir, "hangs")) {
			time.Sleep(10 * time.Millisecond)
		}
		stop()
	}()
	script := filepath.Join(filepath.Dir(h.cfg.BinDir), "windows", "build-image.sh")
	if _, err := runWindowsBuild(ctx, h.cfg, script, "iso", h.dir, "screen", io.Discard, func(string) {}); err == nil {
		t.Error("no error")
	}
	if !fileExists(filepath.Join(h.dir, "ended")) {
		t.Error("the script was not asked to end")
	}
}

// A job's VM keeps the base it began with, whatever takes the base's place.
func TestTakeBase(t *testing.T) {
	h := newWindowsHarness(t)
	for _, f := range h.b.files {
		h.write(t, f, "old")
		h.write(t, f+nextBase, "new")
	}
	vm := &qemuVM{cfg: h.cfg, p: h.p, dir: t.TempDir()}
	vars := filepath.Join(vm.dir, "vars")
	disk, err := vm.takeBase(vars)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.b.install("s", false); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{disk, vars} {
		if b, _ := os.ReadFile(f); string(b) != "old" {
			t.Errorf("%s = %q", f, b)
		}
	}
	if h.disk("") != "new" {
		t.Errorf("base %q", h.disk(""))
	}
}

// Every script of the build parses, and the installer brings each.
func TestWindowsScripts(t *testing.T) {
	files, _ := assets.ReadDir("assets/windows")
	src, _ := os.ReadFile("install.go")
	for _, f := range files {
		if !strings.Contains(string(src), `"`+f.Name()+`"`) {
			t.Errorf("install.go doesn't install %s", f.Name())
		}
	}
	// What it does as it ends leaves its exit status alone, though it has nothing left to end.
	script, _ := assets.ReadFile("assets/windows/build-image.sh")
	for _, line := range strings.Split(string(script), "\n") {
		if strings.HasPrefix(line, "trap ") && strings.HasSuffix(line, " EXIT") {
			if out, err := exec.Command("/bin/bash", "-c", "set -euo pipefail; work=$(mktemp -d)\n"+line+"\necho done").CombinedOutput(); err != nil {
				t.Errorf("a build that is done ends with %v: %s", err, out)
			}
		}
	}
	if out, err := exec.Command("/bin/bash", "-n", "assets/windows/build-image.sh").CombinedOutput(); err != nil {
		t.Errorf("%v: %s", err, out)
	}
}

// What update.ps1 says the image lacks: what Windows took back, not what it only offers again.
func TestWindowsUpdates(t *testing.T) {
	var shell string
	for _, s := range []string{"pwsh", "powershell"} {
		if p, err := exec.LookPath(s); err == nil && shell == "" {
			shell = p
		}
	}
	if shell == "" {
		t.Skip("no PowerShell here")
	}
	out, err := exec.Command(shell, "-NoProfile", "-File", "testdata/update_test.ps1", "assets/windows/update.ps1", t.TempDir()).CombinedOutput()
	if err != nil {
		t.Errorf("%v\n%s", err, out)
	}
	t.Logf("%s", out)
}

// An install that is kept to be tested again is of the ISO there is now: another one, however
// old its file, is installed afresh.
func TestWindowsKeptInstall(t *testing.T) {
	root := t.TempDir()
	out, bin := filepath.Join(root, "out"), filepath.Join(root, "qemu", "bin")
	for _, d := range []string{out, bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	iso := filepath.Join(root, "windows.iso")
	put := func(s string, at int64) string {
		write(iso, s)
		if err := os.Chtimes(iso, time.Unix(at, 0), time.Unix(at, 0)); err != nil {
			t.Fatal(err)
		}
		return isoID(iso)
	}
	for _, c := range []string{"qemu-system-aarch64", "qemu-img", "curl", "ssh"} { // no VM, and no network
		write(filepath.Join(bin, c), "#!/bin/bash\n[[ $0 != *curl ]] || exit 1\n[[ $0 != *ssh ]] || exit 255\n")
	}
	for _, f := range []string{"build.qcow2", "build-vars.fd", "id_ed25519"} {
		write(filepath.Join(out, f), "")
	}
	installed := filepath.Join(out, "build.installed")
	build := func() string {
		cmd := exec.Command("/bin/bash", "assets/windows/build-image.sh", iso, out, filepath.Dir(bin))
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "WALL=(version 1)(allow default)")
		b, err := cmd.CombinedOutput()
		if err == nil {
			t.Errorf("built without a VM: %s", b)
		}
		return string(b)
	}
	const again, afresh = "testing that install again", "virtio-win network driver"

	id := put("one", 1_700_000_000)
	write(installed, "0 "+id+"\n")
	if s := build(); !strings.Contains(s, again) {
		t.Errorf("the same ISO: %s", s)
	}
	if b, _ := os.ReadFile(installed); string(b) != "1 "+id+"\n" {
		t.Errorf("after one failed test: %q", b)
	}
	put("another", 1_600_000_000) // downloaded before the install, put in place after it
	if s := build(); !strings.Contains(s, afresh) || strings.Contains(s, again) || fileExists(installed) {
		t.Errorf("an ISO whose file is older: %s", s)
	}
	write(installed, "0\n") // it doesn't say which
	if s := build(); !strings.Contains(s, afresh) {
		t.Errorf("an install of an unknown ISO: %s", s)
	}
}

// After a build that failed, `paddock setup --windows` takes another ISO, and only then: not
// the same one, not in a plain setup, not on a Mac that saves data.
func TestWindowsOtherISO(t *testing.T) {
	h := newWindowsHarness(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	h.iso(t, "one")
	present := isoID(WindowsISO(h.p))
	s := &setup{newISO: true}
	download := func(name string, size, at int64) string {
		t.Helper()
		p := filepath.Join(home, "Downloads", name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		h.write(t, p, "")
		if err := errors.Join(os.Truncate(p, size), os.Chtimes(p, time.Unix(at, 0), time.Unix(at, 0))); err != nil {
			t.Fatal(err)
		}
		return p
	}
	other := download("Win11_Arm64.iso", 5<<30, 1_600_000_000)
	if _, err := h.build(t); err != nil || failedISO(h.cfg) != "" || s.otherISO(h.cfg) != "" {
		t.Fatalf("a build that works: %v, failed %q, takes %q", err, failedISO(h.cfg), s.otherISO(h.cfg))
	}

	h.age(t, windowsEvery+time.Hour)
	h.write(t, filepath.Join(h.dir, "breaks"), "")
	if _, err := h.build(t); err == nil || failedISO(h.cfg) != present {
		t.Fatalf("a build that breaks: %v, failed %q", err, failedISO(h.cfg))
	}
	if !fileExists(WindowsISO(h.p)) || h.disk("") != "one" {
		t.Error("the ISO or the image went with the build")
	}
	if got := s.otherISO(h.cfg); got != other {
		t.Errorf("takes %q", got)
	}
	if got := (&setup{}).otherISO(h.cfg); got != "" {
		t.Errorf("a plain setup takes %q", got)
	}
	if got := (&setup{newISO: true, noDownloads: true}).otherISO(h.cfg); got != "" {
		t.Errorf("a Mac that saves data takes %q", got)
	}
	if got := findISO(isoID(other)); got != "" {
		t.Errorf("the ISO that failed is taken again: %q", got)
	}

	os.Remove(filepath.Join(h.dir, "breaks")) // it wasn't the ISO
	if _, err := h.build(t); err != nil || failedISO(h.cfg) != "" {
		t.Errorf("the next build works: %v, failed %q", err, failedISO(h.cfg))
	}
	h.iso(t, "newer")
	h.fails["newer"] = errors.New("no runner")
	if _, err := h.build(t); err != nil || failedISO(h.cfg) != isoID(WindowsISO(h.p)) {
		t.Errorf("an image that is refused: %v, failed %q", err, failedISO(h.cfg))
	}
}
