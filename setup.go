package main

// `paddock setup`: everything, from one command, run as the Mac's own (admin) user.
// It asks for the Mac's password once, has the owner click twice on GitHub, and, for
// Windows, download one file from Microsoft; the rest it does itself, showing each step
// on one line. It returns when CI is ready, or says exactly what failed. Run again, it
// repairs, updates, or simply shows that all is well; closing it never stops the work,
// which runs in the background service.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const needDiskGB = 150 // images (~120 GB) and room to work

func setupCmd(args []string) error {
	var org string
	var withWindows, noWindows, noDownloads bool
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.StringVar(&org, "org", "", "create the GitHub App for this organization instead of your account")
	fs.BoolVar(&withWindows, "windows", false, "run Windows jobs too (don't ask)")
	fs.BoolVar(&noWindows, "no-windows", false, "no Windows jobs on this Mac (don't ask)")
	fs.BoolVar(&noDownloads, "no-downloads", false, "save data: keep the images and runner software this Mac has")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if os.Geteuid() == 0 {
		return errors.New("run `paddock setup` as yourself, not with sudo: it asks for your password when it needs it")
	}
	if runtime.GOARCH != "arm64" {
		return errors.New("Paddock needs a Mac with Apple silicon")
	}
	if v := macOSMajor(); v < 26 {
		return fmt.Errorf("Paddock needs macOS 26 or later (this Mac has %d)", v)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	s := &setup{ctx: ctx, org: org, noDownloads: noDownloads, lines: NewLines(), log: setupLog()}
	defer s.lines.Close()
	s.newISO = withWindows
	err := s.run(withWindows, noWindows)
	if ctx.Err() != nil {
		s.lines.Note("")
		if s.installed {
			s.lines.Note("Setup stopped watching. Paddock carries on in the background; `paddock setup` shows it again.")
		} else {
			s.lines.Note("Setup stopped. Run `paddock setup` to start again.")
		}
		return nil
	}
	return err
}

type setup struct {
	ctx         context.Context
	org         string
	noDownloads bool // --no-downloads
	lines       *Lines
	log         *os.File
	steps       []Step   // setup's own steps, above maintain's
	installed   bool     // the service is in place: Ctrl-C no longer stops anything
	paused      net.Conn // holds the running controller's pause until the update is in place
	appsURL     string   // where the account's GitHub Apps are listed, once setup made one
	later       []string // what the person still has to do, said once, at the end

	newISO            bool        // --windows: an image that only a new ISO brings up to date gets one
	isoAsked, isoWait bool        // the service needs a Windows ISO
	isoFound          chan string // a Windows ISO turned up in Downloads
}

// step adds a step, or starts it again if setup has it already (a second round of watch).
func (s *setup) step(id, title string) {
	for i := range s.steps {
		if s.steps[i].ID == id {
			s.steps[i] = Step{ID: id, Title: title, State: Waiting, Percent: -1}
			return
		}
	}
	s.steps = append(s.steps, Step{ID: id, Title: title, State: Waiting, Percent: -1})
}

func (s *setup) set(id string, state StepState, detail string) {
	s.update(id, state, detail)
	s.lines.Draw(s.steps)
}

// update changes a step without drawing it: watch draws it, with maintain's, next frame.
func (s *setup) update(id string, state StepState, detail string) {
	for i := range s.steps {
		if s.steps[i].ID == id {
			if state == Working && s.steps[i].State != Working {
				s.steps[i].Started = time.Now()
			}
			s.steps[i].State, s.steps[i].Detail = state, detail
			if state == Failed {
				s.steps[i].Error = detail
			}
		}
	}
}

// setupConfig is the configuration setup starts from, and whether this Mac is set up
// already. Only a Mac without config.json, or with one that has no App yet (setup stopped
// before GitHub), is new; a config without its App may still name this Mac, and the App
// is named after that name. A config with an App that doesn't load (or that can't be
// read) is an error to report: setup never asks a set-up Mac's questions again or
// creates a second App for it.
func setupConfig(path string) (cfg *Config, existing bool, err error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return defaultConfig(), false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("%s can't be read: %w", path, err)
	}
	c, err := loadConfig(path)
	if err == nil {
		return c, true, nil
	}
	var named struct {
		Host  string `json:"host"`
		AppID string `json:"app_id"`
	}
	if json.Unmarshal(b, &named) != nil || named.AppID != "" {
		return nil, false, fmt.Errorf("%w\nCorrect that in %s, then run `paddock setup` again.", err, path)
	}
	cfg = defaultConfig()
	if named.Host != "" {
		cfg.Host = named.Host
	}
	return cfg, false, nil
}

func (s *setup) run(withWindows, noWindows bool) error {
	h := hardware()
	cfg, existing, err := setupConfig(configPath)
	if err != nil {
		return err
	}
	s.lines.Note(bold + "Paddock" + reset + "  GitHub Actions for your private repositories\n")

	// ------------------------------------------------------------ the Mac
	free := FreeDiskGB("/")
	s.step("mac", "This Mac")
	s.lines.Draw(s.steps)
	if free >= 0 && free < needDiskGB && !existing {
		s.set("mac", Failed, fmt.Sprintf("needs %d GB free disk, has %d GB", needDiskGB, free))
		return errors.New("free some disk space, then run `paddock setup` again")
	}
	kind := "desktop"
	if h.Laptop {
		kind = "laptop"
	}
	s.set("mac", Done, fmt.Sprintf("%s, %d cores, %d GB memory, %d GB free disk, %s", modelName(), h.Cores, h.MemGB, free, kind))

	// ------------------------------------------------------------ Windows, yes or no
	windows := false
	if _, ok := cfg.Platforms["windows"]; ok { // "windows": null in config.json: declined earlier
		switch {
		case noWindows:
		case withWindows, existing:
			windows = true
		default:
			s.lines.Note("Windows jobs need Windows 11, which you download from Microsoft yourself:")
			s.lines.Note("one 8 GB file and a few clicks, while the rest installs. You can add it later too.")
			windows = ask("Run Windows jobs on this Mac too?", true)
			s.lines.Note("")
		}
	}

	// ------------------------------------------------------------ the password, once
	if exec.Command("/usr/bin/sudo", "-n", "-v").Run() != nil {
		s.lines.Note("Paddock needs your Mac password once, to set up its own service account.")
		cmd := exec.Command("/usr/bin/sudo", "-v", "-p", "Password: ")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = ttyOr(os.Stdin), os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return errors.New("the password wasn't accepted (it is this Mac's login password, and your account must be an administrator)")
		}
		s.lines.Note("")
	}
	go keepSudo(s.ctx)

	// ------------------------------------------------------------ QEMU, for Windows
	if windows {
		s.step("qemu", "QEMU")
		if s.savesData(cfg) && !fileExists(cfg.QemuPrefix+"/bin/qemu-system-aarch64") {
			s.set("qemu", Skipped, "not installed: downloads are off")
		} else if err := s.qemu(cfg); err != nil {
			s.set("qemu", Failed, err.Error())
			return err
		}
	}

	// ------------------------------------------------------------ GitHub
	s.step("github", "GitHub")
	var creds *AppCreds
	switch why, rejected := serviceProblem(cfg, time.Time{}); {
	case cfg.AppID == "":
		if creds, err = s.newApp(cfg.Host, s.org); err != nil {
			return err
		}
	case rejected: // the service found it so before: no use installing it again first
		if creds, err = s.replaceApp(cfg, why); err != nil {
			return err
		}
	default:
		s.set("github", Done, "connected as "+cfg.Owner)
	}

	// ------------------------------------------------------------ the service, until ready
	for {
		kicked, err := s.installService(cfg, creds, windows)
		if err != nil {
			return err
		}
		if cfg, _ = loadConfig(configPath); cfg == nil {
			return errors.New("the service's config is missing")
		}
		if off := switchedOff(); len(off) > 0 { // nothing to watch
			s.lines.Close()
			fmt.Println("\nPaddock is installed. Parts of its service stay switched off on this Mac, as its owner left them. To start them:")
			for _, d := range off {
				fmt.Printf("  sudo launchctl enable system/%s && sudo launchctl bootstrap system %s\n", d.Label(), d.Path())
			}
			s.printLater()
			return nil
		}
		err = s.watch(cfg, kicked)
		var rej *appRejection
		if !errors.As(err, &rej) {
			return err
		}
		if creds != nil { // an App this setup just connected: another wouldn't fare better
			s.set("github", Failed, rej.why)
			return fmt.Errorf("%s, although this setup just connected it. Run `paddock setup` again; if it says so again, "+
				"the log is %s", rej.why, filepath.Join(cfg.LogDir, "controller.log"))
		}
		if creds, err = s.replaceApp(cfg, rej.why); err != nil {
			return err
		}
	}
}

// savesData: this Mac's owner wants nothing large downloaded (downloads.go).
func (s *setup) savesData(cfg *Config) bool { return s.noDownloads || downloadsOff(cfg) }

// newApp creates and installs a GitHub App for this Mac, for org if given (manifest flow).
func (s *setup) newApp(host, org string) (*AppCreds, error) {
	s.set("github", Working, "opening your browser…")
	c, err := createApp(s.ctx, host, org, func(url string) {
		s.lines.Note("Your browser opened GitHub. There:")
		s.lines.Note("  1. Click " + bold + "Create GitHub App" + reset + ".")
		s.lines.Note("  2. Click " + bold + "Install" + reset + ", for all repositories or only the ones Paddock should run.")
		s.lines.Note(dim + "  No browser? Open " + url + reset)
		s.lines.Note("")
		s.set("github", Working, "waiting for you in the browser")
	})
	if err != nil {
		if s.ctx.Err() == nil {
			s.set("github", Failed, err.Error())
		}
		return nil, err
	}
	s.appsURL = appsURL(org)
	s.set("github", Done, "connected as "+c.Owner)
	return c, nil
}

// replaceApp: GitHub rejects the App this Mac has (the service said why). Its key can't
// be had again, so setup connects a new App, for the same account, in its place; the
// person deletes the old one(s) once the new one is in place (oldAppsNote).
func (s *setup) replaceApp(cfg *Config, why string) (*AppCreds, error) {
	s.set("github", Working, "replacing this Mac's App, which no longer works")
	s.lines.Note("This Mac's GitHub App no longer works (" + why + ").")
	s.lines.Note("Setup connects a new one in its place: two clicks on GitHub, as when this Mac was set up.")
	s.lines.Note("")
	org := s.org
	if org == "" && cfg.Owner != "" {
		isOrg, err := accountIsOrg(s.ctx, apiURL, cfg.Owner)
		if err != nil {
			err = fmt.Errorf("couldn't ask GitHub about %s (%v): run `paddock setup` again", cfg.Owner, err)
			s.set("github", Failed, err.Error())
			return nil, err
		}
		if isOrg { // a private App can be installed only on the account that owns it
			org = cfg.Owner
		}
	}
	c, err := s.newApp(cfg.Host, org)
	if err != nil {
		return nil, err
	}
	s.later = oldAppsNote(s.appsURL, cfg.Host, c.Slug)
	return c, nil
}

// appsURL is the page listing an account's GitHub Apps: the signed-in user's, or org's.
func appsURL(org string) string {
	if org == "" {
		return "https://github.com/settings/apps"
	}
	return "https://github.com/organizations/" + org + "/settings/apps"
}

// oldAppsNote says how to delete this Mac's earlier Apps once keep replaced them: they
// no longer work, but could still be given access. Paddock names every App of a Mac
// paddock-<host>-<6 characters> (appName), so they are told apart by name.
func oldAppsNote(url, host, keep string) []string {
	return []string{
		"Paddock now uses the new App " + bold + keep + reset + ". Delete this Mac's earlier App(s), which no longer work:",
		"  1. Open " + url,
		"  2. For each App named " + bold + appName(host, "") + "…" + reset + " other than " + keep + ": click " + bold + "Edit" + reset +
			", then " + bold + "Advanced" + reset + ", then " + bold + "Delete GitHub App" + reset + ".",
		"     GitHub may ask you to confirm your password first.",
	}
}

// installService installs (or repairs, or updates) the service, with a new App's
// credentials if given, and returns when it did.
func (s *setup) installService(cfg *Config, creds *AppCreds, windows bool) (time.Time, error) {
	s.step("service", "Paddock service")
	if running(labelPrefix+"controller") && !sameFile(self(), prefix+"/bin/paddock") {
		if err := s.drain(cfg); err != nil {
			return time.Time{}, err
		}
	}
	doing := "installing"
	if trialRuns(self(), creds != nil, controllerWatch(cfg)) {
		doing += ", and watching the new version for a minute"
	}
	s.set("service", Working, doing)
	kicked := time.Now()
	installArgs := []string{"install"}
	if creds != nil {
		key, err := os.CreateTemp("", "paddock-key-")
		if err != nil {
			return kicked, err
		}
		_ = key.Chmod(0o600)
		_, _ = key.WriteString(creds.Key)
		key.Close()
		defer os.Remove(key.Name())
		installArgs = append(installArgs, "--app-id", creds.ID, "--owner", creds.Owner, "--app-key", key.Name())
	}
	if !windows {
		installArgs = append(installArgs, "--no-windows")
	}
	if s.noDownloads {
		installArgs = append(installArgs, "--no-downloads")
	}
	iso := s.otherISO(cfg)
	if iso != "" {
		installArgs = append(installArgs, "--windows-iso", iso)
	}
	err := s.sudo(installArgs...)
	if s.paused != nil {
		s.paused.Close() // the old controller is gone, or (a failed install) takes jobs again
		s.paused = nil
	}
	if err != nil {
		s.set("service", Failed, err.Error())
		if creds != nil && storedAppID(configPath) != creds.ID {
			// Its key is gone with this process: the App is of no use, and shouldn't linger.
			s.lines.Note("GitHub App " + bold + creds.Slug + reset + " was created, but this Mac couldn't keep it. Delete it:")
			s.lines.Note("  open " + s.appsURL + "/" + creds.Slug + "/advanced and click " + bold + "Delete GitHub App" + reset + ".")
			s.lines.Note("")
		}
		return kicked, err
	}
	s.installed = true
	s.isoAsked = s.isoAsked || iso != "" // and it is in place
	if err := installAlerts(); err != nil && s.log != nil {
		fmt.Fprintf(s.log, "%s alerts: %v\n", time.Now().Format(time.RFC3339), err)
	}
	s.set("service", Done, serviceIs(switchedOff()))
	return kicked, nil
}

// serviceIs is what became of the installed service, given what its owner switched off.
func serviceIs(off []daemon) string {
	if slices.ContainsFunc(off, func(d daemon) bool { return d.Name == "controller" }) {
		return "installed, but switched off on this Mac: it takes no jobs"
	}
	return "running as the hidden user paddock"
}

// storedAppID is the App ID config.json at path holds, or "".
func storedAppID(path string) string {
	var c struct {
		AppID string `json:"app_id"`
	}
	b, _ := os.ReadFile(path)
	_ = json.Unmarshal(b, &c)
	return c.AppID
}

// appRejection: the service reports that GitHub rejects the App's credentials.
type appRejection struct{ why string }

func (e *appRejection) Error() string { return e.why }

// serviceProblem says, from what the service last wrote (status.json), what keeps it from
// serving: GitHub rejects cfg's App (rejected), or it hasn't written since `since`, so it
// isn't running. "" when it is running, connected.
func serviceProblem(cfg *Config, since time.Time) (problem string, rejected bool) {
	st, err := readStatus(cfg)
	switch {
	case err == nil && st.AppRejected != "" && st.AppID == cfg.AppID && !st.Updated.Before(since):
		return st.AppRejected, true
	case err != nil || st.Updated.Before(since) || st.AppRejected != "":
		return "not running: it hasn't reported since setup installed it", false
	}
	return "", false
}

// serviceWait: how long setup gives the service to report once it is installed.
var serviceWait = 2 * time.Minute

// serviceDown says that the service doesn't run, and where its log says why, instead of
// saying that all is ready.
func (s *setup) serviceDown(cfg *Config, problem string) error {
	s.lines.Close()
	fmt.Println()
	fmt.Printf("%s✗ Paddock service:%s %s.\n", red, reset, problem)
	log := filepath.Join(cfg.LogDir, "controller.log")
	if last := logTail(log); last != "" {
		fmt.Printf("  Its log (%s) ends with:\n  %s\n", log, last)
	}
	fmt.Println("\nRun `paddock setup` again to retry. It picks up where it stopped.")
	s.printLater()
	return errors.New("setup didn't finish")
}

// printLater says, once and last, what the person still has to do (s.later).
func (s *setup) printLater() {
	if len(s.later) > 0 {
		fmt.Println()
		fmt.Println(strings.Join(s.later, "\n"))
	}
}

// logTail is the last line of a log, read from its end (a log can be large).
func logTail(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, 4096)
	if info, err := f.Stat(); err == nil && info.Size() > int64(len(buf)) {
		_, _ = f.Seek(-int64(len(buf)), io.SeekEnd)
	}
	n, _ := io.ReadFull(f, buf)
	return lastLine(buf[:n])
}

// pollPermissions: an App created before the GitHub fallback lacks two of the
// permissions it needs (fallbackPermissions). Its owner adds them to the App, then
// accepts them for its installation, both on GitHub. The service asks GitHub (setup
// can't read the App's key), over the control socket: this sends what it answers until
// nothing is missing, or until it hasn't answered for two minutes (it may be starting).
// It runs beside the images, which take long and need nobody meanwhile.
func pollPermissions(ctx context.Context, cfg *Config, out chan<- permCheck) {
	start := time.Now()
	for {
		var pc PermissionsCheck
		msg, err := controlRequest(cfg, "permissions")
		if err == nil {
			err = json.Unmarshal([]byte(msg), &pc)
		}
		if err == nil {
			start = time.Now() // only two minutes in a row without an answer give up
		}
		if err == nil || time.Since(start) >= 2*time.Minute {
			select {
			case out <- permCheck{&pc, err}:
			case <-ctx.Done():
				return
			}
			if err != nil || len(pc.Installation) == 0 {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(permissionsEvery):
		}
	}
}

var permissionsEvery = 5 * time.Second

type permCheck struct {
	pc  *PermissionsCheck
	err error
}

// permissions shows what pollPermissions found and says, step by step and once each,
// what to do on GitHub. It returns whether the step is settled.
func (s *setup) permissions(r permCheck, asked *string) bool {
	pc := r.pc
	switch {
	case r.err != nil:
		s.update("permissions", Skipped, "couldn't check them now ("+r.err.Error()+"); `paddock setup` checks again")
		return true
	case len(pc.Installation) == 0:
		s.update("permissions", Done, "Actions and Commit statuses: read and write")
		return true
	case len(pc.App) > 0 && *asked != "app":
		*asked = "app"
		_ = exec.Command("/usr/bin/open", pc.AppURL).Run()
		notes, detail := permissionNotes(pc, "app")
		for _, n := range notes {
			s.lines.Note(n)
		}
		s.update("permissions", Working, detail)
	case len(pc.App) == 0 && *asked != "installation":
		*asked = "installation"
		_ = exec.Command("/usr/bin/open", pc.InstallURL).Run()
		notes, detail := permissionNotes(pc, "installation")
		for _, n := range notes {
			s.lines.Note(n)
		}
		s.update("permissions", Working, detail)
	}
	return false
}

// permissionNotes is what to tell the person for one round on GitHub ("app": the App's
// settings, "installation": accepting what it asks), and the step's line while waiting.
func permissionNotes(pc *PermissionsCheck, round string) (notes []string, detail string) {
	if round == "app" {
		notes = append(notes,
			"Paddock's GitHub App needs two more permissions, to send jobs to GitHub's own runners while your",
			"Macs are full and to say so on your commits. It takes "+bold+"two rounds"+reset+" on GitHub.",
			"",
			bold+"Round 1 of 2"+reset+": your browser opened the App's settings. There:")
		n := 1
		for _, p := range pc.App {
			notes = append(notes, fmt.Sprintf("  %d. Under %sRepository permissions%s, set %s%s%s to %sRead and write%s.",
				n, bold, reset, bold, permLabel(p), reset, bold, reset))
			n++
		}
		return append(notes,
			fmt.Sprintf("  %d. Scroll down and click %sSave changes%s.", n, bold, reset),
			dim+"  No browser? Open "+pc.AppURL+reset,
			"",
			"Then GitHub asks you to accept them: that is round 2, and it is required.",
			""), "round 1 of 2: save the App's settings on GitHub"
	}
	return []string{
		bold + "Round 2 of 2" + reset + " (required): the App's new permissions are saved, but GitHub applies them only once",
		"you accept them. Your browser opened the App's installation, which says " + bold + "requesting updated permissions" + reset + ".",
		"Click the green " + bold + "Accept new permissions" + reset + " button.",
		dim + "  No browser? Open " + pc.InstallURL + reset,
		"",
		"Setup keeps waiting until you have.",
		"",
	}, "round 2 of 2: click Accept new permissions on GitHub"
}

// permLabel is a permission's name on GitHub's settings page.
func permLabel(p string) string {
	if p == "statuses" {
		return "Commit statuses"
	}
	return "Actions"
}

// progressCurrent: whether progress.json shows a maintain run that counts for this
// setup: one that wrote since the install kicked it, or one still at work, however long
// ago it last wrote (a Windows build is quiet for an hour at a time). Running alone
// isn't enough, as a run cut short by a power cut never cleared it: launchd is asked.
func progressCurrent(prog *Progress, kicked time.Time, maintainRunning func() bool) bool {
	if prog == nil {
		return false
	}
	return prog.Updated.After(kicked.Add(-2*time.Second)) || prog.Running && maintainRunning()
}

// wantsISO: maintain found no ISO to build the Windows image from, or, if renew, none that
// brings the image there is up to date.
func wantsISO(st Step, renew bool) bool {
	return st.ID == "windows" && (st.State == Skipped || renew && st.State == Done && strings.HasSuffix(st.Detail, needsISO))
}

// watch shows maintain's progress until every image is ready (or failed) and the App's
// permissions are settled, and says all is ready only once the service runs, connected
// to GitHub. It returns an *appRejection as soon as the service says GitHub rejects the
// App's credentials.
func (s *setup) watch(cfg *Config, kicked time.Time) error {
	installed := kicked
	tick := time.NewTicker(120 * time.Millisecond)
	defer tick.Stop()
	s.step("permissions", "GitHub permissions")
	s.update("permissions", Working, "checking")
	perms := make(chan permCheck)
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	go pollPermissions(ctx, cfg, perms)
	permsAsked, permsSettled := "", false
	if s.isoFound == nil {
		s.isoFound = make(chan string, 1)
	}
	isoFound := s.isoFound
	if failed := failedISO(cfg); failed != "" && s.newISO && !s.isoAsked && !s.savesData(cfg) {
		s.isoAsked = true
		s.lines.Note("The last new Windows image failed. The network or Windows Update may be why, so Paddock keeps the ISO it")
		s.lines.Note("has and tries it again by itself. If that keeps failing, download the ISO anew from")
		s.lines.Note("https://www.microsoft.com/software-download/windows11arm64: Paddock takes it from your Downloads folder,")
		s.lines.Note("now or when you next run `paddock setup --windows`.")
		s.lines.Note("")
		go watchISO(s.ctx, isoFound, failed)
	}
	rerun := false // the ISO arrived after this maintain run had looked for it
	live, liveAt := false, time.Time{}
	maintainRunning := func() bool { // launchd is asked every few seconds, not every frame
		if time.Since(liveAt) > 5*time.Second {
			live, liveAt = running(labelPrefix+"maintain"), time.Now()
		}
		return live
	}
	for {
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case iso := <-isoFound:
			s.isoWait = false
			if err := s.sudo("install", "--windows-iso", iso); err != nil {
				return fmt.Errorf("moving the Windows ISO into place: %w", err)
			}
			rerun = true
		case r := <-perms:
			permsSettled = s.permissions(r, &permsAsked)
		case <-tick.C:
		}
		if why, rejected := serviceProblem(cfg, installed); rejected {
			s.update("permissions", Skipped, "the service can't connect to GitHub")
			return &appRejection{why}
		}
		prog, _ := readProgress(cfg)
		fresh := progressCurrent(prog, kicked, maintainRunning)
		steps := append([]Step{}, s.steps...)
		if fresh && !s.isoAsked && !s.savesData(cfg) {
			for _, st := range prog.Steps {
				if wantsISO(st, s.newISO) {
					s.isoAsked, s.isoWait = true, true
					if iso := findISO(""); iso != "" {
						isoFound <- iso
					} else {
						s.windowsInstructions()
						go watchISO(s.ctx, isoFound, "")
					}
				}
			}
		}
		if fresh {
			for _, st := range prog.Steps {
				if st.ID == "windows" && s.isoWait {
					st.State, st.Detail = Waiting, "waiting for the ISO in your Downloads folder"
				}
				steps = append(steps, st)
			}
		} else {
			steps = append(steps, Step{ID: "images", Title: "VM images", State: Working, Detail: "starting", Percent: -1})
		}
		s.lines.Draw(steps)
		if !fresh || prog.Running {
			continue
		}
		// A run that began before this install (it was busy then) worked with what was
		// installed before: run once more, so a repair takes effect.
		if prog.Started.Before(kicked) {
			rerun = true
		}
		if rerun {
			rerun, kicked = false, time.Now()
			_ = exec.Command("/usr/bin/sudo", "-n", "/bin/launchctl", "kickstart", "system/"+labelPrefix+"maintain").Run()
			continue
		}
		if s.isoWait || !permsSettled {
			continue
		}
		if problem, _ := serviceProblem(cfg, installed); problem != "" {
			if time.Since(installed) < serviceWait {
				continue
			}
			return s.serviceDown(cfg, problem)
		}
		return s.finish(cfg, prog)
	}
}

func (s *setup) finish(cfg *Config, prog *Progress) error {
	var failed []Step
	ready := map[string]bool{}
	for _, st := range prog.Steps {
		switch st.State {
		case Failed:
			failed = append(failed, st)
		case Done:
			ready[st.ID] = true
		}
	}
	s.lines.Close()
	fmt.Println()
	if len(failed) > 0 {
		for _, st := range failed {
			fmt.Printf("%s✗ %s:%s %s\n", red, st.Title, reset, st.Error)
		}
		fmt.Println("\nRun `paddock setup` again to retry. It picks up where it stopped.")
		s.printLater()
		return errors.New("setup didn't finish")
	}
	fmt.Printf("%s✓ Paddock is ready on %s.%s\n\n", green+bold, cfg.Host, reset)
	fmt.Println("In a workflow of a private repository, give each job the line for its system:")
	for _, p := range []struct{ id, what string }{
		{"linux", "Ubuntu 24.04"}, {"macos", "macOS with Xcode"}, {"windows", "Windows 11"},
	} {
		if ready[p.id] {
			fmt.Printf("  runs-on: %-46s # %s\n", runsOn(cfg, p.id), p.what)
		}
	}
	fmt.Println()
	if availableNow(cfg) {
		fmt.Println("This Mac takes jobs until you say otherwise:  paddock available off   (and on)")
	} else {
		fmt.Println("This Mac takes jobs once you say so:  paddock available on   (and off)")
	}
	fmt.Println("See what runs:  paddock status")
	if s.savesData(cfg) {
		fmt.Println("Downloads are off: this Mac keeps the images and runner software it has.  paddock downloads on   (and off)")
	}
	if !readAlerts().Off {
		fmt.Println("If it ever needs you, a notification says so:  paddock alerts off   (and on)")
	}
	s.printLater()
	return nil
}

// ------------------------------------------------------------------ helpers

func (s *setup) sudo(args ...string) error {
	cmd := exec.CommandContext(context.WithoutCancel(s.ctx), "/usr/bin/sudo", append([]string{"-n", self()}, args...)...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if s.log != nil {
		fmt.Fprintf(s.log, "%s sudo paddock %s\n%s\n", time.Now().Format(time.RFC3339), strings.Join(args, " "), out.String())
	}
	if err != nil {
		msg := strings.TrimSpace(out.String())
		msg = strings.TrimPrefix(msg[strings.LastIndex(msg, "\n")+1:], "paddock: ")
		if msg == "" {
			msg = err.Error()
		}
		return errors.New(msg)
	}
	return nil
}

// drain: before replacing a running service, let its jobs finish (it takes no new ones).
// The pause lasts while setup holds its connection: when setup ends, however, it lapses.
func (s *setup) drain(cfg *Config) error {
	conn, err := controlHold(cfg, "pause")
	if err != nil {
		return nil // not answering: nothing to wait for
	}
	s.paused = conn
	for {
		st, err := readStatus(cfg)
		n := 0
		if err == nil {
			n = withJobs(st)
		}
		if n == 0 {
			return nil
		}
		s.set("service", Working, "updating once "+count(n, "running job finishes", "running jobs finish"))
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// withJobs counts the runners running a job. One still booting, or idle, has none: the
// restart ends it, and GitHub offers the job it was made for again, so an update never
// waits on a VM that can't start.
func withJobs(st *Status) int {
	n := 0
	for _, set := range st.Sets {
		for _, r := range set.Runners {
			if r.State == "busy" || r.State == "finishing" {
				n++
			}
		}
	}
	return n
}

func (s *setup) qemu(cfg *Config) error {
	if fileExists(cfg.QemuPrefix + "/bin/qemu-system-aarch64") {
		s.set("qemu", Done, "installed")
		return nil
	}
	brew := "/opt/homebrew/bin/brew"
	if !fileExists(brew) {
		s.set("qemu", Working, "installing Homebrew, which provides QEMU")
		if err := s.homebrew(); err != nil {
			return fmt.Errorf("installing Homebrew: %w", err)
		}
	}
	s.set("qemu", Working, "installing QEMU, which runs the Windows VMs")
	if err := s.runLogged(exec.CommandContext(s.ctx, brew, "install", "qemu")); err != nil {
		return fmt.Errorf("brew install qemu: %w", err)
	}
	s.set("qemu", Done, "installed")
	return nil
}

// brewInstaller is Homebrew's own install script, at one commit and with the SHA-256 it
// must have. It installs Homebrew's newest release, so an older script still does.
var brewInstaller = tool{"https://raw.githubusercontent.com/Homebrew/install/d17e74230425aaad45f4c5da9c7d563744cb9b80/install.sh",
	"1a3e980f037257256f665a6dd3a67091d6f760e62459ea73c1bbd2e454c6530b"}

func (s *setup) homebrew() error {
	dir, err := os.MkdirTemp("", "paddock-homebrew-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	script := filepath.Join(dir, "install.sh")
	if err := download(s.ctx, brewInstaller.url, script, brewInstaller.sha256); err != nil {
		return err
	}
	cmd := exec.CommandContext(s.ctx, "/bin/bash", script)
	cmd.Env = append(os.Environ(), "NONINTERACTIVE=1")
	return s.runLogged(cmd)
}

func (s *setup) runLogged(cmd *exec.Cmd) error {
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if s.log != nil {
		s.log.Write(out.Bytes())
	}
	if err != nil {
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		return fmt.Errorf("%v: %s (log: %s)", err, lines[len(lines)-1], s.log.Name())
	}
	return nil
}

func (s *setup) windowsInstructions() {
	_ = exec.Command("/usr/bin/open", "https://www.microsoft.com/software-download/windows11arm64").Run()
	s.lines.Note("Windows: your browser opened Microsoft's download page. There:")
	s.lines.Note("  1. Under " + bold + "Download Windows 11 Disk Image (ISO) for Arm64" + reset + ", choose")
	s.lines.Note("     " + bold + "Windows 11 (multi-edition ISO for Arm64)" + reset + " and click " + bold + "Download Now" + reset + ".")
	s.lines.Note("  2. Choose " + bold + "English (United States)" + reset + " and click " + bold + "Confirm" + reset + ".")
	s.lines.Note("  3. Click " + bold + "Download Now" + reset + ". The file (8 GB) goes to your Downloads folder.")
	s.lines.Note("Paddock picks it up from there by itself; everything else carries on meanwhile.")
	s.lines.Note(dim + "  No browser? Open https://www.microsoft.com/software-download/windows11arm64" + reset)
	s.lines.Note("")
}

var isoRe = regexp.MustCompile(`(?i)^win.*arm64.*\.iso$`)

// findISO is a finished Windows 11 Arm64 ISO in Downloads: big enough, and not grown
// for 15 seconds (browsers write under another name and rename when done). One that is not
// (isoID) is passed over.
func findISO(not string) string {
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, "Downloads")
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !isoRe.MatchString(e.Name()) || e.Type()&fs.ModeType != 0 {
			continue
		}
		info, err := e.Info()
		if err == nil && info.Size() > 4<<30 && time.Since(info.ModTime()) > 15*time.Second {
			if iso := filepath.Join(dir, e.Name()); isoID(iso) != not {
				return iso
			}
		}
	}
	return ""
}

// otherISO is an ISO in Downloads to take in place of the one the last build failed with, for
// --windows only. Until there is one, Paddock keeps what it has: the ISO needn't be why.
func (s *setup) otherISO(cfg *Config) string {
	failed := failedISO(cfg)
	if failed == "" || !s.newISO || s.savesData(cfg) {
		return ""
	}
	return findISO(failed)
}

func watchISO(ctx context.Context, found chan<- string, not string) {
	for {
		if iso := findISO(not); iso != "" {
			found <- iso
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// keepSudo keeps the password the owner typed valid until setup ends, so it is asked once.
func keepSudo(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(60 * time.Second):
			_ = exec.Command("/usr/bin/sudo", "-n", "-v").Run()
		}
	}
}

func self() string {
	p, _ := os.Executable()
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

func ttyOr(f *os.File) *os.File {
	if t, err := os.Open("/dev/tty"); err == nil {
		return t
	}
	return f
}

func setupLog() *os.File {
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, "Library/Logs/Paddock")
	_ = os.MkdirAll(dir, 0o755)
	f, _ := os.OpenFile(filepath.Join(dir, "setup.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	return f
}

func macOSMajor() int {
	out, _ := exec.Command("/usr/bin/sw_vers", "-productVersion").Output()
	v, _ := strconv.Atoi(strings.SplitN(strings.TrimSpace(string(out)), ".", 2)[0])
	return v
}

func modelName() string {
	out, _ := exec.Command("/usr/sbin/system_profiler", "SPHardwareDataType").Output()
	if m := regexp.MustCompile(`Model Name: (.+)`).FindSubmatch(out); m != nil {
		return string(m[1])
	}
	return "Mac"
}
