// Paddock runs the GitHub Actions jobs of your private repositories on your own Macs,
// each in a throwaway VM: macOS and Ubuntu with Tart, Windows with QEMU, through GitHub's
// runner scale set API.
//
// The commands a person uses are setup, status, available, route, capacity, update and uninstall;
// run, maintain, install, uninstall-service, teardown and doctor are the service's own.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const usage = `Paddock: GitHub Actions for your private repositories, on your own Macs.

  paddock setup                set up this Mac, or repair it; shows progress until ready
  paddock status               what this Mac runs, and whether all is well
  paddock available on|off     take jobs on this Mac, or only those routed here
  paddock route REPO here      REPO's CI runs here first (or HOST, or auto)
  paddock capacity [days]      how busy each platform was
  paddock alerts on|off        a notification when Paddock needs you
  paddock downloads on|off     refresh images and runner software, or save data
  paddock update               update Paddock to its newest release
  paddock uninstall            remove Paddock from this Mac

setup options: --windows, --no-windows, --no-downloads (save data: keep the images this Mac has),
               --org NAME (an organization's repositories)
`

func main() {
	cfgPath := flag.String("config", configPath, "config file")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()
	cmd, args := flag.Arg(0), flag.Args()
	if len(args) > 0 {
		args = args[1:]
	}
	configPath = *cfgPath

	// Commands that work before Paddock is set up, or need no config.
	switch cmd {
	case "job": // the controller starts these (job.go)
		if err := jobMain(flag.Arg(1)); err != nil {
			fatal(err)
		}
		return
	case "version":
		fmt.Println(versionText())
		return
	case "setup":
		if err := setupCmd(args); err != nil {
			fatal(err)
		}
		return
	case "install":
		if err := installCmd(args); err != nil {
			fatal(err)
		}
		return
	case "uninstall-service":
		if err := uninstall(context.Background(), len(args) > 0 && args[0] == "--all"); err != nil {
			fatal(err)
		}
		return
	case "uninstall":
		uninstallCmd()
		return
	case "update":
		if err := updateCmd(args); err != nil {
			fatal(err)
		}
		return
	case "", "help", "-h", "--help":
		fmt.Print(usage)
		return
	case "run", "maintain", "teardown", "available", "route", "status", "capacity", "doctor", "alerts", "downloads":
	default:
		fmt.Fprintf(os.Stderr, "paddock: there is no command %q. These are Paddock's commands:\n\n%s", cmd, usage)
		os.Exit(2)
	}

	cfg, err := loadConfig(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			fatal(fmt.Errorf("Paddock isn't set up on this Mac: run `paddock setup`"))
		}
		fatal(err)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	switch cmd {
	case "run", "maintain":
		if err := unlockKeychain(); err != nil {
			fatal(err)
		}
	}
	switch cmd {
	case "alerts":
		if err := alertsCmd(cfg, args); err != nil {
			fatal(err)
		}
	case "run":
		c, err := NewController(cfg, log)
		if err != nil {
			fatal(err)
		}
		if err := c.Run(ctx); err != nil {
			fatal(err)
		}
	case "maintain":
		if err := Maintain(ctx, cfg, log); err != nil {
			fatal(err)
		}
	case "teardown":
		if err := teardown(ctx, cfg, log); err != nil {
			fatal(err)
		}
	case "available":
		if err := availableCmd(cfg, args); err != nil {
			fatal(err)
		}
	case "downloads":
		if err := downloadsCmd(cfg, args); err != nil {
			fatal(err)
		}
	case "route":
		if err := routeCmd(cfg, args); err != nil {
			fatal(err)
		}
	case "status":
		os.Exit(status(cfg))
	case "capacity":
		days := 14
		if len(args) > 0 {
			if d, err := strconv.Atoi(args[0]); err == nil && d > 0 {
				days = d
			}
		}
		fmt.Print(capacityReport(cfg, days))
	case "doctor":
		os.Exit(doctor(ctx, cfg))
	}
}

func uninstallCmd() {
	cfg, _ := loadConfig(configPath)
	fmt.Println("This removes Paddock from this Mac: its service, its VM images (about 140 GB) and")
	fmt.Println("its hidden user. Jobs already running here stop. Your repositories are not touched.")
	if !ask("Remove Paddock?", false) {
		return
	}
	c := exec.Command("/usr/bin/sudo", "-p", "Your Mac password: ", self(), "uninstall-service", "--all")
	c.Stdin, c.Stdout, c.Stderr = ttyOr(os.Stdin), os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		os.Exit(1)
	}
	removeAlerts()
	_ = os.RemoveAll(filepath.Dir(alertsPath()))
	fmt.Println("Paddock is removed.")
	if cfg != nil && cfg.AppID != "" { // the App's address changes when its owner renames it, so link the list
		fmt.Println("Its GitHub App stays until you delete it: open https://github.com/settings/apps, choose it, then Advanced.")
	}
}

// lastError is the last error maintain logged about a platform ("macos:" -> its line).
func lastError(cfg *Config, platform string) string {
	b, _ := os.ReadFile(filepath.Join(cfg.LogDir, "maintain.err"))
	name := strings.TrimSuffix(platform, ":")
	last := ""
	inError := false // a final error may span several lines, one per failed step
	for _, line := range strings.Split(string(b), "\n") {
		switch {
		case strings.HasPrefix(line, "paddock:"):
			inError = true
		case strings.HasPrefix(line, "time="):
			inError = false
		}
		if inError && strings.Contains(line, name) {
			last = strings.TrimSpace(strings.TrimPrefix(line, "paddock:"))
		}
	}
	return last
}

// unlockKeychain: Virtualization.framework (macOS 15+) needs an unlocked login
// keychain to start a VM. The paddock user never logs in, so its login keychain has an
// empty password and holds nothing: one that is missing, or that is not ours (a
// password we don't know), is simply recreated. Done by the service itself, in its
// own security session (launchd SessionCreate), where the VMs are booted; a lock
// keeps the controller and `maintain` from doing it at the same moment.
var unlockKeychain = func() error { // a variable: tests leave the person's keychain alone
	dir := expand("~/Library/Keychains")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, ".paddock.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	kc := filepath.Join(dir, "login.keychain-db")
	security := func(args ...string) error {
		out, err := exec.Command("/usr/bin/security", args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("security %s: %v: %s", args[0], err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if fileExists(kc) && security("unlock-keychain", "-p", "", kc) == nil {
		return nil
	}
	_ = security("delete-keychain", kc)
	_ = os.Remove(kc)
	for _, args := range [][]string{
		{"create-keychain", "-p", "", kc},
		{"set-keychain-settings", kc}, // no auto-lock, no lock on sleep
		{"unlock-keychain", "-p", "", kc},
	} {
		if err := security(args...); err != nil {
			return fmt.Errorf("setting up the login keychain: %w", err)
		}
	}
	// Marking it as the login and default keychain is a preference of the session; a
	// second service starting in its own session at the same moment may be refused it.
	// The keychain is in place and unlocked either way, so this only warns.
	for _, args := range [][]string{{"login-keychain", "-s", kc}, {"default-keychain", "-s", kc}} {
		if err := security(args...); err != nil {
			fmt.Fprintln(os.Stderr, "paddock: warning:", err)
		}
	}
	return nil
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "paddock:", err)
	os.Exit(1)
}

// status is what a person checks: is this Mac's Paddock well, and what runs here.
func status(cfg *Config) int {
	st, err := readStatus(cfg)
	if err != nil {
		fmt.Println(err)
		return 1
	}
	code := 0
	age := time.Since(st.Updated).Round(time.Second)
	health := green + "running" + reset
	if st.AppRejected != "" && st.AppID == cfg.AppID {
		health, code = red+"not connected to GitHub"+reset+": "+st.AppRejected+". `paddock setup` connects a new App", 1
	} else if age > 90*time.Second && disabled(labelPrefix+"controller") {
		health = "switched off on this Mac (last ran " + st.Updated.Format("2 January 15:04") + "; `paddock setup` says how to start it)"
	} else if age > 90*time.Second {
		health, code = red+"not running"+reset+" (last seen "+age.String()+" ago; `paddock setup` repairs it)", 1
	} else if st.Paused {
		health = "updating: finishing running jobs, taking no new ones"
	}
	fmt.Printf("%sPaddock%s on %s: %s   %s\n", bold, reset, st.Host, health, dim+st.Version+reset)
	fmt.Println(availableLine(st.Available))
	if p, err := readProgress(cfg); err == nil {
		fmt.Println()
		l := &Lines{last: map[string]string{}}
		for _, s := range p.Steps {
			if s.State == Failed {
				code = 1
			}
			fmt.Println(l.line(s, termWidth()))
		}
	}
	if downloadsOff(cfg) {
		fmt.Println("\nDownloads are off: the images and runner software stay as they are.  (paddock downloads on)")
	}
	if st.Retired != "" {
		fmt.Printf("GitHub no longer takes this Mac's runner software (%s), so it takes no jobs until that is refreshed: "+
			"`paddock downloads on`, then `paddock setup`.\n", st.Retired)
	}
	repos := map[string]bool{}
	var jobs []string
	for _, set := range st.Sets {
		repos[set.Repo] = true
		for _, r := range set.Runners {
			if r.Job != "" {
				jobs = append(jobs, fmt.Sprintf("  %-16s %-8s %s  %s", set.Label, r.State, since(r.Since), r.Job))
			}
		}
	}
	fmt.Printf("\nServing %d repositories", len(repos))
	if len(st.Sets) > 0 {
		var labels []string
		seen := map[string]bool{}
		for _, set := range st.Sets {
			if !seen[set.Label] {
				seen[set.Label] = true
				labels = append(labels, set.Label)
			}
		}
		fmt.Printf(" on %s", strings.Join(labels, ", "))
	}
	fmt.Printf(". VMs use %d of %d GB.\n", st.MemoryGB, st.BudgetGB)
	if t := githubTunnel(); t != "" {
		fmt.Println(vpnLine(t))
	}
	if len(jobs) == 0 {
		fmt.Println("No jobs running.")
	} else {
		fmt.Println("Running:")
		fmt.Println(strings.Join(jobs, "\n"))
	}
	fmt.Println()
	if t, paused := offlineText(st, cfg, time.Now()); t != "" {
		fmt.Print(t)
		if paused {
			code = 1
		}
	}
	for _, t := range troubles(readAlertInput(cfg, readAlerts().Newest), time.Now()) {
		if !t.shown {
			fmt.Println(t.Text)
		}
	}
	fmt.Print(poolText(st))
	fmt.Print(fallbackText(st, cfg))
	fmt.Print(offeredText(st, time.Now()))
	if len(st.Routes) > 0 {
		fmt.Print(routesText(st))
	}
	return code
}

// offeredText names the jobs GitHub has offered this Mac for a while and not assigned, though
// it has room (SetStatus.Offered).
func offeredText(st *Status, now time.Time) string {
	var b strings.Builder
	for _, s := range st.Sets {
		if s.Offered > 0 && now.Sub(s.OfferedAt) >= overflowAfter {
			fmt.Fprintf(&b, "GitHub has held %s of %s for %s since %s without starting them, though this Mac has room. "+
				"If they stay queued, cancel their run and rerun it.\n",
				count(s.Offered, "job", "jobs"), shortRepo(s.Repo), s.Label, s.OfferedAt.Format("15:04"))
		}
	}
	return b.String()
}

// offlineText says which platforms' VMs could not reach GitHub here (Controller.unreachable),
// why as far as Paddock can tell, and when a job tries again; paused, whether one still
// takes no jobs here (rather than trying again with the next).
func offlineText(st *Status, cfg *Config, now time.Time) (text string, paused bool) {
	var b strings.Builder
	for _, p := range sortedKeys(st.Offline) {
		line, p := offlineLine(cfg, p, st.Offline[p], now)
		fmt.Fprintln(&b, line)
		paused = paused || p
	}
	if b.Len() > 0 {
		b.WriteString("\n")
	}
	return b.String(), paused
}

// offlineLine is one platform's offline state in words, for status and doctor alike:
// while paused (before Until), a failure; after, a warning, as the next job tries again.
func offlineLine(cfg *Config, platform string, o Offline, now time.Time) (line string, paused bool) {
	title, log := platformTitle(platform), filepath.Join(cfg.LogDir, "jobs", o.Runner+".log")
	failed, could := "reach GitHub", "reach GitHub"
	if o.Why != "" {
		failed, could = "start a runner", "start a runner: "+o.Why
		o.VPN = "" // no part of it
	}
	if !now.Before(o.Until) {
		return fmt.Sprintf("%s VMs here last failed to %s at %s (%s in a row; the last one's log: %s)%s; "+
			"trying again with the next job.", title, failed, o.Last.Format("15:04"), count(o.Tries, "try", "tries"), log, tunnelNote(o.VPN)), false
	}
	return fmt.Sprintf("%s VMs here could not %s (since %s, %s in a row; the last one's log: %s)%s. "+
		"No %s jobs come to this Mac until %s, when one tries again: the pool's other Macs take them meanwhile. "+
		"GitHub takes back a job already assigned to this Mac only after some 10 minutes. To run it elsewhere now, "+
		"cancel its run and rerun it (`gh run cancel RUN`, then `gh run rerun RUN --failed`).",
		title, could, o.Since.Format("15:04"), count(o.Tries, "try", "tries"), log, tunnelNote(o.VPN), title, o.Until.Format("15:04")), true
}

// poolText shows each Mac's estimate for its next job, as the pool sees it: per-core
// speed times the cores the job would get, and the room it has.
func poolText(st *Status) string {
	var b strings.Builder
	b.WriteString("Pool, by how fast each Mac would run a new job now:\n")
	row := func(p Peer, note string) {
		var free []string
		for _, k := range sortedKeys(p.Free) {
			f := fmt.Sprintf("%s %d", k, p.Free[k])
			if w := p.Why[k]; w != "" {
				f += " (" + w + ")"
			}
			free = append(free, f)
		}
		room := "room: " + strings.Join(free, ", ")
		if len(free) == 0 {
			room = "not serving"
		}
		if !p.Available {
			note = strings.TrimSpace(note + " not available")
		}
		fmt.Fprintf(&b, "  %-12s score %5.0f = %4.1f cores x %5.0f   %s  %s\n", p.Host, p.Score(), p.Cores, p.Speed, room, note)
	}
	me := Peer{Host: st.Host, Estimate: st.Estimate, Available: st.Available}
	if st.Me != nil {
		me.Free, me.Why = st.Me.Free, st.Me.Why
	}
	row(me, fmt.Sprintf("(this Mac; your work uses %.1f of its cores, its jobs %.1f)", st.Load.Other, st.Load.Jobs))
	for _, p := range st.Peers {
		if age := p.age(time.Now()); age > peerStale {
			fmt.Fprintf(&b, "  %-12s not heard from for %s: ignored\n", p.Host, age.Round(time.Minute))
			continue
		}
		row(p, "")
	}
	return b.String()
}

// fallbackText says, from every live Mac's state, which jobs wait for a Mac and why,
// which go to GitHub's runners, and whether GitHub refused jobs lately (fallback.go).
func fallbackText(st *Status, cfg *Config) string {
	me := Peer{Host: st.Host}
	if st.Me != nil {
		me = *st.Me
	}
	macs, now := []Peer{me}, time.Now()
	for _, p := range st.Peers {
		if p.age(now) <= peerStale {
			macs = append(macs, p)
		}
	}
	var b strings.Builder
	if len(st.Missing) > 0 {
		fmt.Fprintf(&b, "No job goes to GitHub's runners: Paddock's App lacks %s (write). `paddock setup` says how to grant it.\n",
			strings.Join(st.Missing, " and "))
	}
	refused := int64(0)
	waiting := map[string]int{}
	var sent []string
	for _, m := range macs {
		refused = max(refused, m.Refused)
		for k, n := range m.Waiting {
			waiting[k] += n
		}
		sent = append(sent, m.Overflow...)
	}
	if t := time.Unix(refused, 0); refused > 0 && now.Sub(t) < refusedFor {
		fmt.Fprintf(&b, "GitHub refused jobs at %s: every job runs on the Macs until %s; those refused run again on them.\n",
			t.Format("15:04"), t.Add(refusedFor).Format("15:04"))
	}
	for _, k := range sortedKeys(waiting) {
		repo, p, _ := strings.Cut(k, "/")
		fmt.Fprintf(&b, "Waiting for a Mac: %s of %s (%s): %s\n", count(waiting[k], "job", "jobs"), repo, platformTitle(p), whyNoRoom(macs, repo, p))
	}
	sort.Strings(sent)
	for _, k := range slices.Compact(sent) {
		repo, p, _ := strings.Cut(k, "/")
		fmt.Fprintf(&b, "Sent to GitHub's runners (%s) until a Mac has room: %s's %s jobs\n", cfg.GitHubRunners[p], repo, platformTitle(p))
	}
	return b.String()
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func doctor(ctx context.Context, cfg *Config) int {
	failed := false
	check := func(what string, ok bool, hint string) {
		mark := "ok  "
		if !ok {
			mark, failed = "FAIL", true
			what += "  -> " + hint
		}
		fmt.Println(mark, what)
	}
	// Images come from the background `maintain` run: while it works, missing ones are
	// on their way, not failures.
	busy := exec.Command("/usr/bin/pgrep", "-U", strconv.Itoa(os.Getuid()), "-f", "paddock .*maintain$").Run() == nil
	pending := false
	image := func(what string, ok bool, hint string) {
		if !ok && busy {
			fmt.Println("...  " + what + "  (downloading/building now: see maintain.err)")
			pending = true
			return
		}
		if !ok {
			if e := lastError(cfg, strings.Fields(what)[0]); e != "" {
				hint = e // the real reason beats a generic hint
			}
		}
		check(what, ok, hint)
	}
	check("tart "+tartBin(cfg), fileExists(tartBin(cfg)), "run `paddock setup`")
	sn, err := os.Stat(filepath.Join(cfg.BinDir, "softnet"))
	check("softnet is setuid root", err == nil && sn.Mode()&os.ModeSetuid != 0 &&
		sn.Sys().(*syscall.Stat_t).Uid == 0, "run `paddock setup`")
	check("gvproxy "+gvproxyBin(cfg)+" (the VPN-safe network)", fileExists(gvproxyBin(cfg)), "run `paddock setup`")
	if t := githubTunnel(); t != "" {
		fmt.Println("note", vpnLine(t))
	}
	if gh, err := NewGitHub(cfg.AppID, cfg.Owner, cfg.AppKey); err != nil {
		check("GitHub App key", false, err.Error())
	} else if repos, err := gh.Repos(ctx); err != nil {
		check("GitHub App installation", false, err.Error())
	} else {
		var served []string
		for _, r := range repos {
			if r.Eligible(cfg.Owner) && !cfg.Excluded(r.Name) {
				if has, _ := gh.HasWorkflows(ctx, r.FullName); has {
					served = append(served, r.Name)
				}
			}
		}
		check(fmt.Sprintf("GitHub App sees %d repos; would serve %d: %s", len(repos), len(served),
			strings.Join(served, ", ")), true, "")
	}
	st, _ := readStatus(cfg)
	for _, name := range cfg.PlatformNames() {
		p := cfg.Platforms[name]
		if st != nil {
			if o, ok := st.Offline[name]; ok {
				if line, paused := offlineLine(cfg, name, o, time.Now()); paused {
					check(name+": VMs reach GitHub", false, line)
				} else {
					fmt.Println("warn", name+": VMs reach GitHub  -> "+line)
				}
			}
		}
		_, err := RunnerPackage(cfg.RunnerCache, p.RunnerOS)
		image(name+": runner package", err == nil, "run `paddock setup`")
		switch p.Driver {
		case "tart":
			image(name+": base VM "+BaseName(p.Image), tartExists(ctx, cfg, BaseName(p.Image)), "run `paddock setup`")
		case "qemu":
			check(name+": qemu", fileExists(cfg.QemuPrefix+"/bin/qemu-system-aarch64"), "run `paddock setup --windows`")
			hint := "run `paddock setup --windows`"
			if fileExists(WindowsISO(p)) {
				hint = "the ISO is in place; `paddock setup` builds the image"
			}
			image(name+": Windows image", fileExists(p.BaseDisk), hint)
		}
	}
	if failed {
		return 1
	}
	if pending {
		return 3 // healthy, images still arriving
	}
	return 0
}
