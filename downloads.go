package main

// `paddock downloads off`: a Mac that must save data, on a metered connection say. It keeps
// the images and the runner software it has, and nothing large is fetched, whoever asks for
// it: the weekly `maintain`, setup, an update. Paddock's own updates, security fixes among them,
// still come. Everything else works on, so such a Mac can still look after the pool, or take
// jobs with what it has, until GitHub retires its runner software (runnerRetired).

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func downloadsPath(cfg *Config) string { return filepath.Join(cfg.StateDir, "downloads") }

func downloadsOff(cfg *Config) bool {
	b, _ := os.ReadFile(downloadsPath(cfg))
	return strings.TrimSpace(string(b)) == "off"
}

func setDownloads(cfg *Config, word string) error {
	return writeFile(downloadsPath(cfg), []byte(word+"\n"), 0o644)
}

func downloadsCmd(cfg *Config, args []string) error {
	word := strings.Join(args, " ")
	switch word {
	case "":
		word = "on"
		if downloadsOff(cfg) {
			word = "off"
		}
	case "on", "off":
		if _, err := controlRequest(cfg, "downloads "+word); err != nil {
			return err
		}
	default:
		return errors.New("usage: paddock downloads on|off")
	}
	if word == "off" {
		fmt.Println("Downloads are off: this Mac keeps the images and runner software it has. Updates of Paddock itself still come.")
	} else {
		fmt.Println("Downloads are on: images and runner software are refreshed weekly. `paddock setup` does it now.")
	}
	return nil
}

var errDownloadsOff = errors.New("downloads were switched off")

// whileDownloadsOn is ctx, ended with errDownloadsOff once its owner switches downloads off.
func whileDownloadsOn(ctx context.Context, cfg *Config) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if downloadsOff(cfg) {
					cancel(errDownloadsOff)
				}
			}
		}
	}()
	return ctx, func() { cancel(nil) }
}

// keepAsIs is `maintain` while downloads are off: it says what this Mac keeps, and how old it is.
func keepAsIs(cfg *Config, prog *progressWriter, log *slog.Logger) {
	log.Info("downloads are off: keeping the images and runner software as they are")
	const why = ": downloads are off"
	prog.skip("runners", "none here"+why)
	for _, name := range cfg.PlatformNames() {
		if at := baseOf(cfg, name).made(); !at.IsZero() {
			prog.done(name, "kept from "+at.Format("2 January")+why)
		} else {
			prog.skip(name, "none here"+why)
		}
		if pkg, err := RunnerPackage(cfg.RunnerCache, cfg.Platforms[name].RunnerOS); err == nil {
			prog.done("runners", "actions/runner "+packageVersion(pkg)+" kept"+why)
		}
	}
}

// made is when the platform's base was made, zero if there is none.
func (b baseImage) made() time.Time {
	if !fileExists(b.files[0]) {
		return time.Time{}
	}
	for _, f := range []string{b.state + ".source", b.files[0]} { // jobs' clones may touch a Tart base
		if info, err := os.Stat(f); err == nil {
			return info.ModTime()
		}
	}
	return time.Time{}
}

// packageVersion is the runner version of a package's file name.
func packageVersion(pkg string) string {
	m := runnerPkgRe.FindStringSubmatch(filepath.Base(pkg))
	if m == nil {
		return ""
	}
	return m[2] + "." + m[3] + "." + m[4]
}

// ------------------------------------------------------------------ retired runners

// retiredEvery is how often a runner version is asked about.
const retiredEvery = 6 * time.Hour

type runnerEnd struct {
	asked time.Time
	at    time.Time // GitHub takes no runner of the version from then on; zero: no date yet
}

// askRetired asks GitHub when it retires the runner versions this Mac has. It gives a runner
// 63 days after a newer version, and none when a critical security fix is out
// (docs.github.com, Self-hosted runners reference), after which jobs sent here would wait for
// good. repo is any repository the App may administer.
func (c *Controller) askRetired(ctx context.Context, repo string) {
	for _, name := range c.cfg.PlatformNames() {
		pkg, err := RunnerPackage(c.cfg.RunnerCache, c.cfg.Platforms[name].RunnerOS)
		if err != nil {
			continue
		}
		v := packageVersion(pkg)
		c.mu.Lock()
		asked := c.retired[v].asked
		c.mu.Unlock()
		if time.Since(asked) < retiredEvery {
			continue
		}
		var d struct {
			Registration *time.Time `json:"registration_deprecates_at"`
			Runtime      *time.Time `json:"runtime_deprecates_at"`
		}
		if err := c.gh.Get(ctx, "/repos/"+repo+"/actions/runners/deprecations/"+v, &d); err != nil {
			c.log.Warn("asking when GitHub retires a runner version", "version", v, "err", err)
			continue // what was known stands
		}
		end := runnerEnd{asked: time.Now()}
		for _, t := range []*time.Time{d.Registration, d.Runtime} {
			if t != nil && (end.at.IsZero() || t.Before(end.at)) {
				end.at = *t
			}
		}
		c.mu.Lock()
		if c.retired == nil {
			c.retired = map[string]runnerEnd{}
		}
		c.retired[v] = end
		c.mu.Unlock()
		if !end.at.IsZero() {
			c.log.Warn("GitHub retires this Mac's runner software", "version", v, "at", end.at)
		}
	}
}

// runnerRetired: GitHub no longer takes runners of the package pkg's version, so a platform with
// it can run no job.
func (c *Controller) runnerRetired(pkg string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	end := c.retired[packageVersion(pkg)]
	return !end.at.IsZero() && !time.Now().Before(end.at)
}

// retiredVersion is the version GitHub retired that keeps a platform here from running, "" if none.
func (c *Controller) retiredVersion() string {
	for _, name := range c.cfg.PlatformNames() {
		if pkg, err := RunnerPackage(c.cfg.RunnerCache, c.cfg.Platforms[name].RunnerOS); err == nil && c.runnerRetired(pkg) {
			return packageVersion(pkg)
		}
	}
	return ""
}
