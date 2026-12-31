package main

// Alerts: a macOS notification when something needs the person, and one when it is well
// again. `paddock alerts check` runs every two minutes in their own login session, as a
// LaunchAgent, since the service has no screen: it reads what the service wrote (status.json,
// progress.json and the like), and ends. Each trouble is told once, however long it lasts, and
// only when three checks in a row found it, so a restart, an update or a Mac waking up says
// nothing. Once a day it asks GitHub for a newer Paddock, and tells of one only if every new
// commit carries a pinned key's signature. `paddock status` says the same.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	alertsLabel = labelPrefix + "alerts"
	alertsEvery = 2 * time.Minute
	alertAfter  = 3 // checks in a row that find a trouble before it is told
	wellAfter   = 2 // and that no longer do, before it is over
)

// trouble is something the person should know of. The same ID is the same episode.
type trouble struct {
	ID, Text string
	Over     string // what to say once it is over; "": nothing
	shown    bool   // `paddock status` says it in more detail already
}

// alertInput is what troubles are read from.
type alertInput struct {
	cfg     *Config
	status  *Status   // nil: none
	prog    *Progress // nil: none
	off     bool      // the owner switched the controller off (launchctl disable)
	freeGB  int       // -1: unknown
	refused refusedVersion
	newest  release // a newer signed release, none if none is known
}

// troubles is everything that needs the person now.
func troubles(in alertInput, now time.Time) []trouble {
	var ts []trouble
	if !in.off {
		switch st := in.status; {
		case st == nil || now.Sub(st.Updated) > 90*time.Second:
			ts = append(ts, trouble{ID: "controller", Text: "Paddock isn't running on this Mac, so it takes no jobs. `paddock setup` repairs it.",
				Over: "Paddock is running again.", shown: true})
		case st.AppRejected != "" && st.AppID == in.cfg.AppID:
			ts = append(ts, trouble{ID: "app", Text: "GitHub no longer accepts this Mac's App, so it takes no jobs. `paddock setup` connects a new one.",
				Over: "Paddock is connected to GitHub again.", shown: true})
		default:
			for _, p := range sortedKeys(st.Offline) {
				does := "can't reach GitHub"
				if st.Offline[p].Why != "" {
					does = "can't start a runner"
				}
				ts = append(ts, trouble{ID: "platform:" + p, Text: platformTitle(p) + " virtual machines here " + does + ". `paddock status` says more.",
					Over: platformTitle(p) + " jobs run here again.", shown: true})
			}
			for _, h := range sortedKeys(st.Quiet) {
				ts = append(ts, trouble{ID: "peer:" + h, Text: fmt.Sprintf("Your Mac %s went quiet at %s without shutting down. Is it on and online?",
					h, st.Quiet[h].Format("15:04")), Over: h + " is back."})
			}
		}
	}
	if in.prog != nil && !in.prog.Running {
		for _, s := range in.prog.Steps {
			if s.State == Failed {
				ts = append(ts, trouble{ID: "maintain:" + s.ID, Text: s.Title + " couldn't be prepared or refreshed: " + s.Error + ". Paddock tries again weekly; `paddock setup` does now.",
					Over: s.Title + " is ready again.", shown: true})
			}
		}
	}
	for _, name := range in.cfg.PlatformNames() {
		if r, ok := baseOf(in.cfg, name).refused(); ok {
			ts = append(ts, trouble{ID: "image:" + name + ":" + r.Source, Text: fmt.Sprintf("The newest %s image did not work here (%s, %s): jobs keep the previous one until there is a newer.",
				platformTitle(name), r.At.Format("2 Jan 15:04"), r.Why)})
		}
	}
	if old := windowsOld(in.cfg, time.Now()); old != "" {
		ts = append(ts, trouble{ID: "windows-old", Text: old, Over: "The Windows image is up to date again."})
	}
	if r := in.refused; r.Commit != "" {
		ts = append(ts, trouble{ID: "update:" + r.Commit, Text: fmt.Sprintf("Paddock %s did not work on this Mac (%s, %s): the version before it is back, until there is a newer one.",
			r.Version, r.At.Format("2 Jan 15:04"), r.Why)})
	}
	if in.freeGB >= 0 && in.freeGB < in.cfg.MinFreeDiskGB {
		ts = append(ts, trouble{ID: "disk", Text: fmt.Sprintf("Only %d GB of disk is free, so this Mac takes no jobs. It needs %d GB.", in.freeGB, in.cfg.MinFreeDiskGB),
			Over: "This Mac has disk space again and takes jobs."})
	}
	if n := in.newest; newer(n.Version, version) && n.Commit != in.refused.Commit {
		ts = append(ts, trouble{ID: "version:" + n.Version, Text: fmt.Sprintf("Paddock %s is out, signed by its authors. `paddock update` installs it.", n.Version)})
	}
	return ts
}

// readAlertInput reads it all, for a check and for `paddock status`.
func readAlertInput(cfg *Config, newest release) alertInput {
	in := alertInput{cfg: cfg, off: disabled(labelPrefix + "controller"), freeGB: freeDisk(cfg.StateDir), newest: newest}
	if st, err := readStatus(cfg); err == nil {
		in.status = st
	}
	if p, err := readProgress(cfg); err == nil {
		in.prog = p
	}
	in.refused, _ = readRefused(refusedPath)
	return in
}

// ------------------------------------------------------------------ told once

// alertMemory is what the checks remember, in the person's own Library.
type alertMemory struct {
	Off     bool                `json:"off,omitempty"`
	Seen    map[string]*episode `json:"seen,omitempty"`
	Checked time.Time           `json:"checked,omitzero"` // when it last looked for a newer Paddock
	Newest  release             `json:"newest,omitzero"`  // the newer signed release it found
}

type episode struct {
	Found   int    `json:"found"`             // checks in a row that found it, until it is told
	Told    bool   `json:"told,omitempty"`    // the person knows
	Missing int    `json:"missing,omitempty"` // checks in a row that didn't find it since
	Over    string `json:"over,omitempty"`
}

// tell notes what this check found and returns what to say now.
func (m *alertMemory) tell(ts []trouble) (say []string) {
	if m.Seen == nil {
		m.Seen = map[string]*episode{}
	}
	found := map[string]bool{}
	for _, t := range ts {
		found[t.ID] = true
		e := m.Seen[t.ID]
		if e == nil {
			e = &episode{}
			m.Seen[t.ID] = e
		}
		e.Found, e.Missing, e.Over = e.Found+1, 0, t.Over
		if !e.Told && e.Found >= alertAfter {
			e.Told = true
			say = append(say, t.Text)
		}
	}
	for _, id := range sortedKeys(m.Seen) {
		e := m.Seen[id]
		if found[id] {
			continue
		}
		if e.Missing++; !e.Told || e.Missing >= wellAfter {
			delete(m.Seen, id)
			if e.Told && e.Over != "" {
				say = append(say, e.Over)
			}
		}
	}
	return say
}

func alertsPath() string { return expand("~/Library/Application Support/Paddock/alerts.json") }

func readAlerts() (m alertMemory) {
	b, _ := os.ReadFile(alertsPath())
	_ = json.Unmarshal(b, &m)
	return m
}

func (m alertMemory) save() error {
	if err := os.MkdirAll(filepath.Dir(alertsPath()), 0o755); err != nil {
		return err
	}
	b, _ := json.Marshal(m)
	return writeWhole(alertsPath(), b)
}

// lookForNewer asks GitHub, once a day, for a newer release, and remembers one whose every
// commit is signed as an update requires. Offline, it asks again an hour later.
func (m *alertMemory) lookForNewer(ctx context.Context, src source, now time.Time) {
	if sourceCommit == "" || now.Sub(m.Checked) < 24*time.Hour && now.After(m.Checked) {
		return
	}
	m.Checked = now
	newest, isNew, err := src.newest(ctx, installed())
	if err == nil && isNew && newest != m.Newest {
		_, err = src.verify(ctx, sourceCommit, newest)
	}
	var refused untrusted
	switch {
	case err == nil && isNew:
		m.Newest = newest
	case err == nil || errors.As(err, &refused): // none, or not one to install
		m.Newest = release{}
	default:
		m.Checked = now.Add(-23 * time.Hour)
	}
}

// notify shows a notification. The text is an argument, never part of the script. A variable:
// tests collect them.
var notify = func(title, text string) error {
	return exec.Command("/usr/bin/osascript", "-e", "on run argv", "-e", "display notification (item 1 of argv) with title (item 2 of argv)",
		"-e", "end run", strings.ReplaceAll(text, "`", ""), title).Run()
}

func alertsCmd(cfg *Config, args []string) error {
	m := readAlerts()
	switch strings.Join(args, " ") {
	case "check":
		if m.Off {
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		m.lookForNewer(ctx, source{api: apiURL, archives: codeload, signers: signersPath}, time.Now())
		for _, text := range m.tell(troubles(readAlertInput(cfg, m.Newest), time.Now())) {
			_ = notify("Paddock on "+cfg.Host, text)
		}
		return m.save()
	case "on":
		m.Off, m.Seen = false, nil
		if err := errors.Join(m.save(), installAlerts()); err != nil {
			return err
		}
		fmt.Println("Alerts are on: a notification when Paddock needs you. Turn them off with `paddock alerts off`.")
		return notify("Paddock on "+cfg.Host, "Alerts are on. They look like this.")
	case "off":
		m.Off, m.Seen = true, nil
		if err := m.save(); err != nil {
			return err
		}
		removeAlerts()
		fmt.Println("Alerts are off. `paddock status` still says what needs you.")
		return nil
	case "":
		if m.Off || !fileExists(alertsPlistPath()) {
			fmt.Println("Alerts are off. Turn them on with `paddock alerts on`.")
		} else {
			fmt.Println("Alerts are on. Turn them off with `paddock alerts off`.")
		}
		return nil
	}
	return errors.New("usage: paddock alerts on|off")
}

// ------------------------------------------------------------------ the LaunchAgent

func alertsPlistPath() string {
	return expand("~/Library/LaunchAgents/" + alertsLabel + ".plist")
}

func alertsPlist() string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>` + alertsLabel + `</string>
  <!-- Shows a notification when Paddock needs you. Off: paddock alerts off -->
  <key>ProgramArguments</key>
  <array>
    <string>` + prefix + `/bin/paddock</string>
    <string>alerts</string>
    <string>check</string>
  </array>
  <key>LimitLoadToSessionType</key><string>Aqua</string>
  <key>ProcessType</key><string>Background</string>
  <key>StartInterval</key><integer>` + strconv.Itoa(int(alertsEvery.Seconds())) + `</integer>
</dict>
</plist>
`
}

// installAlerts puts the agent in the person's own LaunchAgents and starts it, unless they
// turned alerts off or it is there already. Without a login session, as over SSH, it starts at the
// next login.
func installAlerts() error {
	if readAlerts().Off {
		return nil
	}
	target := "gui/" + strconv.Itoa(os.Getuid())
	want, path := alertsPlist(), alertsPlistPath()
	have, _ := os.ReadFile(path)
	if string(have) == want && exec.Command("/bin/launchctl", "print", target+"/"+alertsLabel).Run() == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := writeFile(path, []byte(want), 0o644); err != nil {
		return err
	}
	_ = exec.Command("/bin/launchctl", "bootout", target+"/"+alertsLabel).Run()
	_ = exec.Command("/bin/launchctl", "bootstrap", target, path).Run()
	return nil
}

func removeAlerts() {
	_ = os.Remove(alertsPlistPath())
	_ = exec.Command("/bin/launchctl", "bootout", "gui/"+strconv.Itoa(os.Getuid())+"/"+alertsLabel).Run()
}
