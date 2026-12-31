package main

// An update is on trial for a minute. Before it changes anything, `paddock install` keeps
// what it replaces: a copy of /opt/paddock (the program, Tart, Softnet, gvproxy, the firewall
// rules and the Windows scripts, all as installed, root's alone) and the services'
// definitions. The new controller must then start, reach GitHub and stay so for trialHold. If it
// doesn't, the previous version comes back in one step, and `paddock update` leaves that version
// alone until there is a newer one.
//
// Whether the version is to blame is asked twice, so that an outage is not: a new controller
// that can't reach GitHub while this Mac can't either proves nothing and stays, and if the
// previous version, once back, does no better, the new one is not refused.
//
// The way back leads only to what root had installed here until a minute ago. Nothing is
// downloaded or chosen for it, and the copy is deleted when the trial ends, so no old version
// stays on the Mac to go back to. The trial holds even if setup is stopped or its window closed.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

const (
	previousPrefix = prefix + ".previous"
	refusedPath    = prefix + "/refused.json"
)

// refusedVersion is a version that did not run on this Mac.
type refusedVersion struct {
	release
	Why string    `json:"why"`
	At  time.Time `json:"at"`
}

func readRefused(path string) (r refusedVersion, ok bool) {
	b, err := os.ReadFile(path)
	return r, err == nil && json.Unmarshal(b, &r) == nil && r.Commit != ""
}

// ------------------------------------------------------------------ the copy

// keepInstalled copies what is installed in dir, and the services' definitions plists, to
// previous: whole, or not at all. APFS shares the copy's blocks, so it takes no time or room.
func keepInstalled(dir, previous string, plists []string) error {
	tmp := previous + ".new"
	if err := errors.Join(os.RemoveAll(tmp), os.RemoveAll(previous)); err != nil {
		return err
	}
	if out, err := exec.Command("/bin/cp", "-cpR", dir, tmp).CombinedOutput(); err != nil {
		_ = os.RemoveAll(tmp)
		return fmt.Errorf("keeping the installed version: %v: %s", err, out)
	}
	if err := os.MkdirAll(filepath.Join(tmp, "daemons"), 0o755); err != nil {
		return err
	}
	for _, p := range plists {
		b, err := os.ReadFile(p)
		if os.IsNotExist(err) {
			continue
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(tmp, "daemons", filepath.Base(p)), b, 0o644)
		}
		if err != nil {
			return err
		}
	}
	return os.Rename(tmp, previous)
}

// putBack makes previous the installed version again, in one step, and returns the services'
// definitions as they were, by file name. What it replaces is deleted.
func putBack(dir, previous string) (map[string][]byte, error) {
	plists := map[string][]byte{}
	files, err := filepath.Glob(filepath.Join(previous, "daemons", "*.plist"))
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		plists[filepath.Base(f)] = b
	}
	if err := swapFiles(dir, previous); err != nil {
		return nil, err
	}
	_ = os.RemoveAll(filepath.Join(dir, "daemons"))
	return plists, os.RemoveAll(previous)
}

// restoreInstalled puts the previous version back, with its firewall rules and services.
func restoreInstalled() error {
	plists, err := putBack(prefix, previousPrefix)
	if err != nil {
		return err
	}
	if err := setuidRoot(prefix + "/bin/softnet"); err != nil {
		return err
	}
	if out, err := exec.Command("/sbin/pfctl", "-a", pfAnchor, "-f", prefix+"/pf/paddock.conf").CombinedOutput(); err != nil {
		return fmt.Errorf("firewall rules: %s", out)
	}
	for _, d := range daemons {
		was, ok := plists[filepath.Base(d.Path())]
		if !ok { // the previous version had none
			_ = exec.Command("/bin/launchctl", "bootout", "system/"+d.Label()).Run()
			_ = os.Remove(d.Path())
			continue
		}
		if err := d.load(was, true); err != nil {
			return fmt.Errorf("%s: %w", d.Name, err)
		}
	}
	return nil
}

// ------------------------------------------------------------------ the trial

// How a controller must do: well (healthy) within trialStart, then for trialHold on end, as one
// process. Variables: tests shorten them.
var trialStart, trialHold, trialEvery = 4 * time.Minute, time.Minute, 2 * time.Second

// trialWatch is what a trial looks at.
type trialWatch struct {
	pid    func() int // the controller launchd runs now, 0 if none
	status func() *Status
	github func() bool // GitHub answers this Mac
}

// trialRuns: installing the program self puts it on trial. It doesn't when self is what is
// installed, when a new App comes with it, or without a controller that is healthy now: then
// there is nothing to compare with, or to go back to.
func trialRuns(self string, newApp bool, w trialWatch) bool {
	return !newApp && !sameFile(self, prefix+"/bin/paddock") && healthy(w.pid(), w.status()) == ""
}

// healthy says what keeps the controller pid from being well, "" if nothing: it reports, GitHub
// accepts it, it has read the repositories, and GitHub's jobs can reach it.
func healthy(pid int, st *Status) string {
	switch {
	case pid == 0 || st == nil || st.PID != pid || time.Since(st.Updated) > 2*time.Minute:
		return "it does not start"
	case st.AppRejected != "" || st.Discovered.IsZero():
		return "it does not reach GitHub"
	}
	for _, s := range st.Sets {
		if s.Connected {
			return ""
		}
	}
	if len(st.Sets) > 0 {
		return "it gets no connection for GitHub's jobs"
	}
	return "" // it serves no repository now
}

// well waits until the controller has been healthy for trialHold on end, and says why it
// was not, "" if it was.
func (w trialWatch) well(ctx context.Context) string {
	var since time.Time // healthy since, as the process held
	held, why := 0, ""
	for end := time.Now().Add(trialStart); ; {
		pid := w.pid()
		if why = healthy(pid, w.status()); why != "" {
			since = time.Time{}
		} else if since.IsZero() || pid != held {
			since, held = time.Now(), pid
		} else if time.Since(since) >= trialHold {
			return ""
		}
		if now := time.Now(); now.After(end) && (since.IsZero() || now.After(end.Add(trialHold))) {
			if why == "" {
				why = "it keeps restarting"
			}
			return why
		}
		select {
		case <-ctx.Done():
			return ctx.Err().Error()
		case <-time.After(trialEvery):
		}
	}
}

// judge tries the new version, and on its failure puts the previous one back and tries that:
// refuse is why the new one is to be refused, and err why it is not installed (both none: it
// is). A new version that can't be judged, as GitHub is out of reach or rejects this Mac's
// App whatever the version, stays.
func judge(ctx context.Context, w trialWatch, back func() error) (refuse string, err error) {
	why := w.well(ctx)
	if why == "" {
		return "", nil
	}
	if st := w.status(); st != nil && st.PID == w.pid() && st.AppRejected != "" || !w.github() {
		return "", nil
	}
	if err := back(); err != nil {
		return why, fmt.Errorf("the new version does not work on this Mac (%s), and the previous one could not be put back: %w. Run `paddock setup`", why, err)
	}
	if w.well(ctx) != "" { // so it was not the version
		return "", fmt.Errorf("the new version was not kept: %s. Nor does the previous one, now back, so something else is wrong: `paddock status` may say what", why)
	}
	return why, fmt.Errorf("the new version does not work on this Mac: %s. The previous one is back and works", why)
}

var launchdPID = regexp.MustCompile(`(?m)^\s*pid = (\d+)$`)

// controllerWatch looks at this Mac's own controller.
func controllerWatch(cfg *Config) trialWatch {
	return trialWatch{
		pid: func() int {
			out, _ := exec.Command("/bin/launchctl", "print", "system/"+labelPrefix+"controller").Output()
			if m := launchdPID.FindSubmatch(out); m != nil {
				n, _ := strconv.Atoi(string(m[1]))
				return n
			}
			return 0
		},
		status: func() *Status {
			st, err := readStatus(cfg)
			if err != nil {
				return nil
			}
			return st
		},
		github: func() bool {
			c := http.Client{Timeout: 20 * time.Second}
			for range 3 { // each must answer: a GitHub that comes and goes judges nothing
				resp, err := c.Head(apiURL)
				if err != nil {
					return false
				}
				resp.Body.Close()
				if resp.StatusCode >= 500 {
					return false
				}
				time.Sleep(trialEvery)
			}
			return true
		},
	}
}
