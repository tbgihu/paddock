package main

// The base each platform's jobs are cloned from, when it changes: a new one is tried before
// it takes the old one's place (tryBase, build-image.sh), takes it in one step, so that at
// no moment there is none, and the old one stays beside it until job VMs have started from
// the new one. If they can't, the old one comes back by itself, and what the new one was
// made from is not tried again until it changes.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"
)

// baseImage is one platform's base: a Tart VM's folder, or Windows' disk and UEFI variables.
type baseImage struct {
	files []string // what it consists of; beside each, with a suffix, the next and the previous
	lock  string   // the folder whose lock keeps anyone from cloning it meanwhile
	state string   // the path its records start with: .source, .previous, .refused
}

func baseOf(cfg *Config, platform string) baseImage {
	p := cfg.Platforms[platform]
	if p.Driver == "tart" {
		name := BaseName(p.Image)
		return baseImage{[]string{tartDir(name)}, tartHome(), filepath.Join(cfg.StateDir, name)}
	}
	return baseImage{[]string{p.BaseDisk, p.EFIVars}, filepath.Dir(p.BaseDisk), filepath.Join(cfg.StateDir, basePrefix+platform)}
}

const nextBase, previousBase = "-next", "-previous"

// refusal is a base that was made, and failed: not made again from the same source.
type refusal struct {
	Source string    `json:"source"`
	Why    string    `json:"why"`
	At     time.Time `json:"at"`
}

func (b baseImage) source() string { s, _ := os.ReadFile(b.state + ".source"); return string(s) }

func (b baseImage) refused() (r refusal, ok bool) {
	s, err := os.ReadFile(b.state + ".refused")
	return r, err == nil && json.Unmarshal(s, &r) == nil && r.Source != ""
}

func (b baseImage) refuse(source string, why error) error {
	s, _ := json.Marshal(refusal{source, why.Error(), time.Now().Round(time.Second)})
	return writeWhole(b.state+".refused", s)
}

// onTrial: the previous base is still there, to go back to.
func (b baseImage) onTrial() bool { return fileExists(b.files[0] + previousBase) }

func (b baseImage) locked() (unlock func(), err error) {
	f, err := os.Open(b.lock)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil { // Tart's clone takes the same
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// install puts the next base, made from source, in the base's place. What was there stays
// as the previous one if keep, else goes. Cut short at any point, it leaves a base.
func (b baseImage) install(source string, keep bool) error {
	unlock, err := b.locked()
	if err != nil {
		return err
	}
	defer unlock()
	had, old := fileExists(b.files[0]), b.source()
	b.drop(previousBase)
	for _, f := range b.files {
		if !fileExists(f) {
			err = os.Rename(f+nextBase, f)
		} else {
			err = swapFiles(f+nextBase, f)
		}
		if err != nil {
			return err
		}
	}
	_ = os.Remove(b.state + ".refused")
	if err := writeWhole(b.state+".source", []byte(source)); err != nil {
		return err
	}
	if !had || !keep {
		b.drop(nextBase)
		return nil
	}
	if err := writeWhole(b.state+".previous", []byte(old)); err != nil {
		return err
	}
	for i := len(b.files) - 1; i >= 0; i-- { // the first, which onTrial looks for, last
		if err := os.Rename(b.files[i]+nextBase, b.files[i]+previousBase); err != nil {
			return err
		}
	}
	return nil
}

// rollBack brings the previous base back, and refuses the one that was there, for why.
func (b baseImage) rollBack(why error) error {
	unlock, err := b.locked()
	if err != nil {
		return err
	}
	defer unlock()
	if !b.onTrial() {
		return errors.New("no previous image")
	}
	old, err := os.ReadFile(b.state + ".previous")
	if err != nil {
		return err
	}
	if err := b.refuse(b.source(), why); err != nil {
		return err
	}
	for _, f := range b.files {
		if err := swapFiles(f+previousBase, f); err != nil {
			return err
		}
	}
	if err := writeWhole(b.state+".source", old); err != nil {
		return err
	}
	b.drop(previousBase)
	return nil
}

// settle ends the trial: the base stays, and the previous one goes.
func (b baseImage) settle() error {
	unlock, err := b.locked()
	if err != nil {
		return err
	}
	defer unlock()
	b.drop(previousBase)
	return nil
}

// drop deletes the base's files with suffix.
func (b baseImage) drop(suffix string) {
	for _, f := range b.files {
		_ = os.RemoveAll(f + suffix)
	}
	if suffix == previousBase {
		_ = os.Remove(b.state + ".previous")
	}
}

// swapFiles exchanges two files or folders in one step (renameatx_np(2), RENAME_SWAP).
func swapFiles(a, b string) error {
	const sysRenameatxNp, renameSwap = 488, 2
	atFdcwd := -2
	pa, err := syscall.BytePtrFromString(a)
	if err != nil {
		return err
	}
	pb, err := syscall.BytePtrFromString(b)
	if err != nil {
		return err
	}
	if _, _, e := syscall.Syscall6(sysRenameatxNp, uintptr(atFdcwd), uintptr(unsafe.Pointer(pa)),
		uintptr(atFdcwd), uintptr(unsafe.Pointer(pb)), renameSwap, 0); e != 0 {
		return fmt.Errorf("swap %s and %s: %w", a, b, e)
	}
	return nil
}

// writeWhole writes a file whole or not at all.
func writeWhole(path string, b []byte) error {
	if err := os.WriteFile(path+".tmp", b, 0o644); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// ------------------------------------------------------------------ the first jobs

// baseTrial is how the first job VMs of a platform's new base do.
type baseTrial struct {
	started, failed int
	last            time.Time // when the last one failed, or the base went back
	restored        bool      // back on the previous base, none of whose VMs started since
}

// trialStarts: so many runners started from a new base settle it; trialFails: so many VMs
// in a row that could not start their runner, before that, bring the previous one back.
const trialStarts, trialFails = 3, 2

func (c *Controller) trialOf(platform string) *baseTrial { // with c.trials.mu held
	if c.trials.m == nil {
		c.trials.m = map[string]*baseTrial{}
	}
	if c.trials.m[platform] == nil {
		c.trials.m[platform] = &baseTrial{}
	}
	return c.trials.m[platform]
}

// baseStarted records that a runner of platform started from its base.
func (c *Controller) baseStarted(platform string) {
	c.trials.mu.Lock()
	defer c.trials.mu.Unlock()
	t, b := c.trialOf(platform), baseOf(c.cfg, platform)
	t.failed, t.restored = 0, false
	if !b.onTrial() {
		t.started = 0
		return
	}
	if t.started++; t.started >= trialStarts {
		if err := b.settle(); err != nil {
			c.log.Warn("previous image", "platform", platform, "err", err)
			return
		}
		c.log.Info("new image works; the previous one is gone", "platform", platform)
	}
}

// baseFailed records that a VM of platform, started at since, could not start its runner,
// and says whether the previous base is back in place for it.
func (c *Controller) baseFailed(platform string, since time.Time, why error) (back bool) {
	c.trials.mu.Lock()
	defer c.trials.mu.Unlock()
	t, b := c.trialOf(platform), baseOf(c.cfg, platform)
	if since.Before(t.last) {
		return false // it started before the last failure: the same one
	}
	t.last = time.Now()
	if t.restored {
		// The previous base fails too, so the new one was not to blame: it may be tried again.
		t.restored = false
		_ = os.Remove(b.state + ".refused")
	}
	if !b.onTrial() {
		return false
	}
	if t.failed++; t.failed < trialFails {
		return false
	}
	if err := b.rollBack(why); err != nil {
		c.log.Error("previous image: could not go back to it", "platform", platform, "err", err)
		return false
	}
	c.log.Error("the new image's VMs can't start their runner: back to the previous image", "platform", platform, "err", why)
	*t = baseTrial{last: time.Now(), restored: true}
	return true
}
