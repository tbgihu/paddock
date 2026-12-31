package main

// Stall detection. Paddock never fails work for being slow: a busy Mac may give its niced
// VMs a small share of the CPU for minutes on end, and then everything simply takes
// longer. A VM is given up on only when it makes no progress at all for a long stretch,
// read from signs that fall silent when it is stuck and keep coming, however slowly,
// while it works:
//
//   - its disk being written (the files of its VM folder or overlay changing size or
//     modification time): a booting or provisioning guest writes its logs, journal and
//     page file from its first seconds;
//   - the output of what runs in it (the job's log growing).
//
// Its host process's CPU time is no such sign: an idle guest, one stuck at a prompt
// included, still spends CPU on its timer ticks, so it would never fall silent.
//
// The disk alone misses one case: a guest that has booted but never lets SSH in (a
// Windows whose network or sshd did not come up) sits idle, and an idle Windows still
// writes a little every few minutes. So a VM whose host process can tell (VMActivity) is
// also given up on once it has sat idle, all told, for as long (watchIdle): its CPUs
// halted, no thread of it wanting a core. A VM the Mac starves is not idle: its threads
// are runnable, only not run.
//
// Waiting for something outside, which is not work, has plain time limits instead: a
// runner waiting for a job (idle_timeout), and a job once it runs, which GitHub itself
// ends (job_timeout mirrors GitHub's limit).

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// vmStall is how long a VM may go without writing its disk or printing anything while
// it boots, is provisioned, or starts its runner, before it counts as stuck. A working
// guest does both within seconds of running; 30 minutes leaves room for a Mac that gives
// the VM a tenth of what it asks for, or less, for a long while. A variable: tests
// shorten it.
var vmStall = 30 * time.Minute

// stallCheck is how often the signs are read: a few stat calls, nothing a busy Mac notices.
var stallCheck = 30 * time.Second

// watchStall calls stuck, once, when progress has returned the same reading for window,
// read every `every`; it returns then, or when ctx ends.
func watchStall(ctx context.Context, every, window time.Duration, progress func() string, stuck func()) {
	last, since := progress(), time.Now()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if p := progress(); p != last {
			last, since = p, time.Now()
		} else if time.Since(since) >= window {
			if ctx.Err() == nil {
				stuck()
			}
			return
		}
	}
}

// VMActivity is a VM whose host process tells whether its guest is idle (watchIdle).
type VMActivity interface {
	// Activity is the host process's CPU time so far, in seconds, and whether one of its
	// threads wants a core now; ok is false while there is no process to ask. Safe to call
	// at any time, from any goroutine.
	Activity() (cpu float64, wants, ok bool)
}

// idleCheck is how often watchIdle reads a VM's CPU time; it looks for threads wanting a
// core a dozen times as often. A variable: tests shorten it.
var idleCheck = time.Minute

// watchIdle calls stuck, once, when the VM has been idle for window all told: spans of
// every in which its host process used less than a tenth of a core and none of its
// threads was seen wanting one. It returns then, or when ctx ends.
func watchIdle(ctx context.Context, every, window time.Duration, activity func() (float64, bool, bool), stuck func()) {
	t := time.NewTicker(max(every/12, time.Millisecond))
	defer t.Stop()
	var idle time.Duration
	cpu0, t0, have, woke := 0.0, time.Now(), false, false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		cpu, wants, ok := activity()
		if !ok {
			have = false
			continue
		}
		woke = woke || wants
		if !have {
			cpu0, t0, have, woke = cpu, time.Now(), true, false
			continue
		}
		if span := time.Since(t0); span >= every {
			if !woke && (cpu-cpu0)*10 < span.Seconds() {
				idle += span
			}
			cpu0, t0, woke = cpu, time.Now(), false
		}
		if idle >= window {
			if ctx.Err() == nil {
				stuck()
			}
			return
		}
	}
}

// watchConnect calls unreached, once, when a runner has had window to reach GitHub,
// counting only the time in which the Mac had a core to spare (starved says it had not):
// a runner that reaches GitHub in seconds on a Mac with room can take ten times as long on
// a starved one, and a runner merely slow must not be taken for one cut off. Time asleep
// does not count either: Go's monotonic clock on darwin (mach_absolute_time) stops then,
// as does the VM. It returns then, or when ctx ends.
func watchConnect(ctx context.Context, every, window time.Duration, starved func() bool, unreached func()) {
	t := time.NewTicker(every)
	defer t.Stop()
	var spent time.Duration
	last := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			if !starved() {
				spent += now.Sub(last)
			}
			last = now
		}
		if spent >= window {
			if ctx.Err() == nil {
				unreached()
			}
			return
		}
	}
}

// processActivity is VMActivity for a process: its CPU time, and whether one of its
// threads is runnable (R) or waiting on the disk (U), as ps(1) gives each thread's state.
func processActivity(pid int) (cpu float64, wants, ok bool) {
	cpu, ok = cpuTimes([]int{pid})[pid]
	if !ok {
		return 0, false, false
	}
	out, err := exec.Command("/bin/ps", "-M", "-o", "state=", "-p", strconv.Itoa(pid)).Output()
	return cpu, err == nil && threadsWant(out), true
}

// threadsWant reads `ps -M -o state=`: a header line, then the process and each of its
// threads, the state last.
func threadsWant(out []byte) bool {
	for i, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); i > 0 && len(f) > 0 && strings.ContainsAny(f[len(f)-1][:1], "RU") {
			return true
		}
	}
	return false
}

// filesProgress fingerprints files by size and modification time, so any write to them
// shows. A missing file reads as missing: its appearance is progress too.
func filesProgress(paths ...string) string {
	var b strings.Builder
	for _, p := range paths {
		if info, err := os.Stat(p); err == nil {
			fmt.Fprintf(&b, "%s %d %d;", filepath.Base(p), info.Size(), info.ModTime().UnixNano())
		} else {
			fmt.Fprintf(&b, "%s -;", filepath.Base(p))
		}
	}
	return b.String()
}

// dirProgress fingerprints the files directly in dir (a Tart VM's disk, NVRAM, config).
func dirProgress(dir string) string {
	entries, _ := os.ReadDir(dir)
	paths := make([]string, len(entries))
	for i, e := range entries {
		paths[i] = filepath.Join(dir, e.Name())
	}
	return filesProgress(paths...)
}

// errStuck is why work given up by watchStall ended.
func errStuck(what string, window time.Duration) error {
	return fmt.Errorf("%s made no progress for %s (nothing written, nothing printed): stuck", what, window)
}

// errIdle is why a VM given up by watchIdle ended.
func errIdle(what string, window time.Duration) error {
	return fmt.Errorf("%s sat idle for %s without its runner starting (its CPUs halted, nothing waiting to run): stuck", what, window)
}
