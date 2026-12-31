package main

// The Windows image: every Mac builds its own, unattended, from the ISO its owner downloaded
// (assets/windows), and builds it anew every month from the same ISO, with what Windows Update,
// PowerShell and Git for Windows offer by then. A whole new image each time, not the old one
// patched: nothing piles up in it, and the build that made the first is the one that is known
// to work. It is made beside the image jobs use, tried and swapped in like the others (base.go).

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// windowsEvery is how old the image gets before it is built anew: maintain runs weekly, so
// it happens every fourth time, and Windows' own updates come monthly.
const windowsEvery = 27 * 24 * time.Hour

// WindowsISO is where setup puts a Mac's Windows ISO.
func WindowsISO(p *Platform) string { return filepath.Join(filepath.Dir(p.BaseDisk), "windows.iso") }

// windowsImage is what a Windows base was made from and holds: the record of its source.
type windowsImage struct {
	ISO     string    `json:"iso"`    // isoID
	Recipe  string    `json:"recipe"` // recipeID
	Built   time.Time `json:"built"`
	Version string    `json:"version,omitempty"` // "26H2"
	Build   string    `json:"build,omitempty"`   // "26300.9457"
	Missing string    `json:"missing,omitempty"` // the updates it could not get, or why
}

func (w windowsImage) String() string { b, _ := json.Marshal(w); return string(b) }

func parseWindows(source string) (w windowsImage) { _ = json.Unmarshal([]byte(source), &w); return w }

// ends is when Microsoft stops updating the image's version of Windows 11 Pro: 24 months after
// its autumn release, on October's second Tuesday (its lifecycle page). Zero if unknown.
func (w windowsImage) ends() time.Time {
	var year int
	if n, err := fmt.Sscanf(w.Version, "%dH2", &year); n != 1 || err != nil {
		return time.Time{}
	}
	t := time.Date(2000+year+2, time.October, 8, 0, 0, 0, 0, time.UTC) // the first day a second week has
	for t.Weekday() != time.Tuesday {
		t = t.AddDate(0, 0, 1)
	}
	return t
}

// needsISO ends the image's line when only its owner can bring it up to date; setup --windows
// then asks for the ISO.
const needsISO = "it needs a new Windows ISO: `paddock setup --windows`"

// note is the image's line: what it is, and what stands in the way of the next.
func (w windowsImage) note(iso string, now time.Time) string {
	s := "ready, from " + w.Built.Format("2 January")
	if w.Version != "" {
		s = fmt.Sprintf("ready: %s, build %s, from %s", w.Version, w.Build, w.Built.Format("2 January"))
	}
	if w.Missing != "" {
		return "ready, without all of Windows' updates: Paddock builds it anew within a week"
	}
	if end := w.ends(); iso == "" || !end.IsZero() && now.After(end) && iso == w.ISO {
		s += "; to stay up to date " + needsISO
	}
	return s
}

// isoID tells one ISO from another; "" if there is none.
func isoID(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d-%d", info.Size(), info.ModTime().Unix())
}

// failedISO is the ISO the last build failed with, or made an image from that jobs couldn't
// start on; "" if it did neither. The ISO needn't be why.
func failedISO(cfg *Config) string {
	if p := cfg.Platforms["windows"]; p == nil || p.Driver != "qemu" {
		return ""
	}
	b := baseOf(cfg, "windows")
	if s, err := os.ReadFile(b.state + ".failed"); err == nil {
		return string(s)
	}
	r, _ := b.refused()
	return parseWindows(r.Source).ISO
}

// recipeID is the SHA-256 of the build's scripts in dir.
func recipeID(dir string) string {
	h := sha256.New()
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	for _, f := range files {
		b, _ := os.ReadFile(f)
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// buildWindows builds the Windows base from its ISO, if there is none, if there is a new ISO,
// or if the base is a month old. Jobs keep the one there is until the next has been tried.
func buildWindows(ctx context.Context, cfg *Config, p *Platform, log *slog.Logger, prog *progressWriter, id string) (err error) {
	b, isoPath, dir := baseOf(cfg, id), WindowsISO(p), filepath.Join(filepath.Dir(cfg.BinDir), "windows")
	next := windowsImage{ISO: isoID(isoPath), Recipe: recipeID(dir)}
	have := fileExists(b.files[0])
	if have {
		if b.source() == "" { // from before Paddock kept a record
			if err := writeWhole(b.state+".source", []byte(windowsImage{Built: b.made()}.String())); err != nil {
				return err
			}
		}
		now, is := time.Now(), parseWindows(b.source())
		if next.ISO == "" || next.ISO == is.ISO && now.Sub(is.Built) < windowsEvery {
			prog.done(id, is.note(next.ISO, now))
			return nil
		}
		if r, ok := b.refused(); ok && now.Sub(r.At) < windowsEvery { // by then Windows Update has others
			if was := parseWindows(r.Source); was.ISO == next.ISO && was.Recipe == next.Recipe {
				prog.done(id, keptPrevious)
				return nil
			}
		}
	} else if next.ISO == "" {
		prog.skip(id, "waiting for the Windows ISO (paddock setup)")
		return nil
	}
	if free := freeDisk(cfg.StateDir); free >= 0 && free < cfg.MinFreeDiskGB+imageHeadroomGB {
		return fmt.Errorf("not enough free disk: %d GB, needs %d", free, cfg.MinFreeDiskGB+imageHeadroomGB)
	}
	if _, err := RunnerPackage(cfg.RunnerCache, p.RunnerOS); err != nil {
		return err // what the image is tried with, hours from now
	}
	if err := wallHolds(wall); err != nil {
		return err
	}
	logf, err := os.Create(filepath.Join(cfg.LogDir, "windows-build.log"))
	if err != nil {
		return err
	}
	defer logf.Close()
	prog.start(id, "starting")
	if have { // its VM counts like a job's; without an image there are no jobs to count with
		release, err := holdSlot(ctx, cfg, id, func() { prog.detail(id, "waiting for a free "+platformTitle(id)+" slot", -1) })
		if err != nil {
			return err
		}
		defer release()
	}
	b.drop(nextBase) // a run cut short
	defer b.drop(nextBase)
	defer func() {
		if err != nil && ctx.Err() == nil {
			_ = writeWhole(b.state+".failed", []byte(next.ISO))
		}
	}()
	screen := filepath.Join(cfg.LogDir, "windows-screen.png")
	log.Info("building the Windows image", "log", logf.Name(), "screen", screen)
	says, err := runWindowsBuild(ctx, cfg, filepath.Join(dir, "build-image.sh"), isoPath, filepath.Dir(p.BaseDisk), screen, logf,
		func(stage string) { prog.detail(id, stage, -1) })
	if err != nil {
		return fmt.Errorf("build failed: %w (see %s, and its screen %s)", err, logf.Name(), screen)
	}
	is := parseWindows(says)
	next.Built, next.Version, next.Build, next.Missing = time.Now().Round(time.Second), is.Version, is.Build, is.Missing
	if next.Missing != "" {
		if have {
			return fmt.Errorf("Windows Update failed in the new image, so jobs keep the previous one: %s (see %s)", next.Missing, logf.Name())
		}
		log.Warn("the Windows image lacks updates", "missing", next.Missing)
		next.Built = time.Time{} // jobs can start; the next run builds it anew
	}
	prog.detail(id, "trying it out", -1)
	if bad := tryWindows(ctx, cfg, id, nextBase, logf); bad != nil {
		if ctx.Err() != nil {
			return bad
		}
		// The image, or this Mac? What the current base does now tells them apart.
		if !have || tryWindows(ctx, cfg, id, "", logf) != nil {
			return fmt.Errorf("the new image's trial failed (see %s): %w", logf.Name(), bad)
		}
		log.Error("new image refused: it failed where the current one works", "platform", id, "err", bad)
		prog.done(id, keptPrevious)
		return b.refuse(next.String(), bad)
	}
	keep := freeDisk(cfg.StateDir) >= cfg.MinFreeDiskGB+imageHeadroomGB
	if err := b.install(next.String(), keep); err != nil {
		return err
	}
	_ = os.Remove(b.state + ".failed")
	log.Info("Windows image ready", "version", next.Version, "build", next.Build, "previous_kept", have && keep)
	prog.done(id, next.note(next.ISO, time.Now()))
	return nil
}

// runWindowsBuild runs build-image.sh, and returns what it says the image is. Its stages, lines
// that start with "==> ", go to stage.
func runWindowsBuild(ctx context.Context, cfg *Config, script, iso, out, screen string, logf io.Writer, stage func(string)) (says string, err error) {
	cmd := exec.CommandContext(ctx, "/bin/bash", script, iso, out, cfg.QemuPrefix)
	cmd.Env = append(os.Environ(), "SCREENSHOT="+screen, "VCPUS="+strconv.Itoa(cfg.VCPUs("windows")), "WALL="+wall)
	// Ended early, the script ends its VM and its download before it goes.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 2 * time.Minute
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return "", err
	}
	sc := bufio.NewScanner(pipe)
	last := ""
	for sc.Scan() {
		line := sc.Text()
		fmt.Fprintln(logf, line)
		if strings.TrimSpace(line) != "" {
			last = strings.TrimSpace(line)
		}
		if s, ok := strings.CutPrefix(line, "==> "); ok {
			stage(s)
		}
		if s, ok := strings.CutPrefix(line, "image: "); ok {
			says = s
		}
	}
	if err := cmd.Wait(); err != nil {
		return "", errors.New(last)
	}
	return says, nil
}

// windowsTrial is a job's start without a job, as trialScript is: the runner's program runs,
// and the guest reaches GitHub, whatever GitHub answers.
const windowsTrial = `$ErrorActionPreference='Stop'; C:\r\bin\Runner.Listener.exe --version; if ($LASTEXITCODE) { exit 1 }; ` +
	`Invoke-WebRequest https://api.github.com/ -SkipHttpErrorCheck -ConnectionTimeoutSeconds 10 -MaximumRetryCount 30 -RetryIntervalSec 2 | Out-Null`

// tryWindows boots the base with suffix as a job's VM, and starts a runner in it as far as
// that goes without a job. A variable: tests boot no Windows.
var tryWindows = func(ctx context.Context, cfg *Config, platform, suffix string, logf *os.File) error {
	p := *cfg.Platforms[platform]
	p.BaseDisk, p.EFIVars = p.BaseDisk+suffix, p.EFIVars+suffix
	vm := &qemuVM{cfg: cfg, p: &p, platform: platform, name: basePrefix + platform + "-trial", log: logf}
	fmt.Fprintf(logf, "paddock: trying %s as a job's VM\n", p.BaseDisk)
	_ = os.RemoveAll(vm.vmDir()) // a run cut short
	ctx, stuck := context.WithCancelCause(ctx)
	defer stuck(nil)
	go watchStall(ctx, stallCheck, vmStall, func() string { return vm.Progress() + filesProgress(logf.Name()) },
		func() { stuck(errStuck("trying "+p.BaseDisk, vmStall)) })
	defer vm.Destroy()
	err := vm.Boot(ctx)
	if err == nil {
		err = vm.addRunner(ctx)
	}
	if err == nil {
		if err = command(ctx, logf, "/usr/bin/ssh", vm.sshArgs(sshConnect, windowsTrial)...).Run(); err != nil {
			err = fmt.Errorf("its runner did not run, or did not reach GitHub: %w", err)
		}
	}
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	if err != nil {
		fmt.Fprintf(logf, "paddock: %s failed: %v\n", p.BaseDisk, err)
	}
	return err
}

// windowsOld is why the Windows image lacks security updates for long, in words; "" while it
// is refreshed, or its owner saves data.
func windowsOld(cfg *Config, now time.Time) string {
	if p := cfg.Platforms["windows"]; p == nil || p.Driver != "qemu" || downloadsOff(cfg) {
		return ""
	}
	w := parseWindows(baseOf(cfg, "windows").source())
	if end := w.ends(); !end.IsZero() && now.After(end) {
		return fmt.Sprintf("Microsoft no longer updates Windows 11 %s, which your Windows jobs run on. `paddock setup --windows` takes a new ISO.", w.Version)
	}
	if !w.Built.IsZero() && now.Sub(w.Built) > 2*windowsEvery {
		return fmt.Sprintf("The Windows image is from %s and lacks the security updates since. `paddock setup --windows` renews it.", w.Built.Format("2 January 2006"))
	}
	return ""
}
