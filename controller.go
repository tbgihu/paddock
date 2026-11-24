package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/actions/scaleset"
)

var version = "dev" // set with -ldflags at build time

// setKey is one scale set: a repository's pool set for a platform, or its pin set.
type setKey struct {
	repo, platform string
	pin            bool
}

// Controller discovers which private repositories need runners and keeps one
// Supervisor (scale set) per repository and platform.
type Controller struct {
	cfg    *Config
	gh     *GitHub
	pool   *Pool
	log    *slog.Logger
	appKey string
	instID int64

	rediscover chan struct{}
	dirty      chan struct{}
	diskLow    atomic.Bool
	paused     atomic.Int32 // setups waiting for running jobs to finish, to update
	coord      coordView
	load       loadView
	offline    offlineView // platforms whose VMs could not reach GitHub lately

	mu        sync.Mutex
	sups      map[setKey]*Supervisor
	clients   map[string]*scaleset.Client
	workflows map[string]workflowCache // repo -> has workflows, as of pushed_at
	control   string                   // the control repository (coord.go), once known
	known     map[string]string        // repositories the pool serves: lowercase name -> name
}

type workflowCache struct {
	pushedAt string
	has      bool
}

func NewController(cfg *Config, log *slog.Logger) (*Controller, error) {
	gh, err := NewGitHub(cfg.AppID, cfg.Owner, cfg.AppKey)
	if err != nil {
		return nil, err
	}
	key, err := os.ReadFile(cfg.AppKey)
	if err != nil {
		return nil, err
	}
	return &Controller{cfg: cfg, gh: gh, pool: NewPool(cfg.MemoryBudgetGB, cfg.Platforms), log: log,
		appKey: string(key), rediscover: make(chan struct{}, 1), dirty: make(chan struct{}, 1),
		coord: coordView{notify: make(chan struct{}, 1), available: availableNow(cfg)},
		sups:  map[setKey]*Supervisor{}, clients: map[string]*scaleset.Client{},
		workflows: map[string]workflowCache{}}, nil
}

func (c *Controller) Rediscover() {
	select {
	case c.rediscover <- struct{}{}:
	default:
	}
}

func (c *Controller) statusChanged() {
	select {
	case c.dirty <- struct{}{}:
	default:
	}
}

func (c *Controller) Run(ctx context.Context) error {
	for _, d := range []string{c.cfg.StateDir, filepath.Join(c.cfg.StateDir, "runners"), filepath.Join(c.cfg.LogDir, "jobs")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	id, err := c.gh.InstallationID(ctx)
	var rejected *AppRejectedError
	if errors.As(err, &rejected) {
		// Retrying soon can't mend it: say so where setup and `paddock status` look, and try
		// again only now and then (launchd starts the service again when it ends).
		c.log.Error(rejected.Error() + ". Run `paddock setup`: it connects a new App in its place.")
		c.saveStatus(Status{Host: c.cfg.Host, Pool: c.cfg.Pool, Updated: time.Now(), PID: os.Getpid(),
			Version: version, AppID: c.cfg.AppID, AppRejected: rejected.Error()})
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(rejectedRetry):
		}
	}
	if err != nil {
		return err
	}
	c.instID = id
	c.cleanup(ctx)
	c.load.speed = loadSpeed(c.cfg, hardware())
	c.measureSpeedIfDue(false) // if there is none: before any VM runs, as quiet as the Mac gets
	c.log.Info("paddock up", "version", version, "owner", c.cfg.Owner, "installation", id)

	c.statusChanged() // at once: setup waits for it
	go c.statusWriter(ctx)
	go c.serveControl(ctx)
	go c.coordLoop(ctx)
	go c.fallbackLoop(ctx)
	go c.loadSampler(ctx)
	go c.hostSampler(ctx)
	tick := time.NewTicker(c.cfg.DiscoveryInterval.Duration)
	defer tick.Stop()
	for {
		if err := c.discover(ctx); err != nil {
			c.log.Error("discovery failed", "err", err)
		}
		if _, err := c.checkPermissions(ctx); err != nil { // conditional: a 304 is free
			c.log.Warn("checking the App's permissions", "err", err)
		}
		select {
		case <-ctx.Done():
			c.shutdown()
			return nil
		case <-tick.C:
		case <-c.rediscover:
		}
	}
}

// discover decides which (repository, platform) scale sets should exist:
// every eligible private repository that has workflows, on every platform this
// machine can currently run. Cheap: all requests are conditional.
func (c *Controller) discover(ctx context.Context) error {
	repos, err := c.gh.Repos(ctx)
	if err != nil {
		return err
	}
	ready := c.readyPlatforms(ctx)
	want := map[setKey]Repo{}
	byName := map[string]Repo{}
	known := map[string]string{}
	var served []string
	for _, r := range repos {
		byName[r.FullName] = r
		if !r.Eligible(c.cfg.Owner) || c.cfg.Excluded(r.Name) || c.cfg.Excluded(r.FullName) {
			continue
		}
		has, err := c.hasWorkflows(ctx, r)
		if err != nil {
			c.log.Warn("workflows check", "repo", r.FullName, "err", err)
			has = c.existingFor(r.FullName) // keep serving through a transient error
		}
		if !has {
			continue
		}
		served = append(served, r.FullName)
		known[shortRepo(r.FullName)] = r.Name
		for _, k := range c.setsFor(r.FullName, ready) {
			want[k] = r
		}
	}
	c.mu.Lock()
	c.known = known
	if c.cfg.ControlRepo != "" {
		c.control = c.cfg.ControlRepo
	} else if len(served) > 0 {
		sort.Strings(served) // every Mac of the pool picks the same one
		c.control = served[0]
	}
	var stop []*Supervisor
	for k, s := range c.sups {
		if _, ok := want[k]; ok {
			s.draining.Store(false)
			continue
		}
		// A repository that stopped qualifying (made public, archived) loses its
		// runners at once. Otherwise (this Mac no longer available) running jobs
		// finish first; the scale set takes nothing new and goes when idle.
		if r, ok := byName[k.repo]; ok && r.Eligible(c.cfg.Owner) && s.busy() > 0 {
			if !s.draining.Swap(true) {
				s.log.Info("draining: finishing running jobs, taking no new ones")
				s.capacityChanged()
			}
			continue
		}
		stop = append(stop, s)
		delete(c.sups, k)
	}
	var start []*Supervisor
	for k, r := range want {
		if _, ok := c.sups[k]; ok {
			continue
		}
		s, err := c.newSupervisor(r, k.platform, k.pin)
		if err != nil {
			c.log.Error("supervisor", "repo", k.repo, "platform", k.platform, "err", err)
			continue
		}
		c.sups[k] = s
		start = append(start, s)
	}
	c.mu.Unlock()
	for _, s := range stop {
		s.log.Info("no longer served; removing scale set")
		go s.Stop(true)
	}
	for _, s := range start {
		s.Start(ctx)
	}
	c.statusChanged()
	return nil
}

// setsFor: the scale sets this Mac keeps for repo (a full name) on the ready platforms,
// a pool set and a pin set each, while it serves repo: it is available, or repo is
// routed here. A Mac that is not available has no pin set either, so a job pinned to it
// waits in GitHub's queue until it is available, or the repository is routed to it.
func (c *Controller) setsFor(repo string, ready []string) []setKey {
	if !c.takes(repo) {
		return nil
	}
	var keys []setKey
	for _, p := range ready {
		keys = append(keys, setKey{repo, p, false}, setKey{repo, p, true})
	}
	return keys
}

// knownRepo is the name of a repository the pool serves, given its lowercase name.
func (c *Controller) knownRepo(short string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n, ok := c.known[short]
	return n, ok
}

// controlRepo holds the pool's shared state; "" until discovery has found one.
func (c *Controller) controlRepo() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.control
}

func (c *Controller) forEachSupervisor(f func(*Supervisor)) {
	c.mu.Lock()
	sups := make([]*Supervisor, 0, len(c.sups))
	for _, s := range c.sups {
		sups = append(sups, s)
	}
	c.mu.Unlock()
	for _, s := range sups {
		f(s)
	}
}

func (c *Controller) existingFor(repo string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.sups {
		if k.repo == repo {
			return true
		}
	}
	return false
}

func (c *Controller) hasWorkflows(ctx context.Context, r Repo) (bool, error) {
	c.mu.Lock()
	wc, ok := c.workflows[r.FullName]
	c.mu.Unlock()
	if ok && wc.pushedAt == r.PushedAt {
		return wc.has, nil
	}
	has, err := c.gh.HasWorkflows(ctx, r.FullName)
	if err != nil {
		return false, err
	}
	c.mu.Lock()
	c.workflows[r.FullName] = workflowCache{r.PushedAt, has}
	c.mu.Unlock()
	return has, nil
}

// readyPlatforms are those whose VM image is in place; a platform's scale sets
// appear on their own once `maintain` or the Windows build has produced it.
func (c *Controller) readyPlatforms(ctx context.Context) []string {
	var ready []string
	for _, name := range c.cfg.PlatformNames() {
		p := c.cfg.Platforms[name]
		ok := false
		switch p.Driver {
		case "tart":
			ok = tartExists(ctx, c.cfg, BaseName(p.Image))
		case "qemu":
			ok = fileExists(p.BaseDisk) && fileExists(p.EFIVars) && fileExists(p.SSHKey) &&
				fileExists(c.cfg.QemuPrefix+"/bin/qemu-system-aarch64")
		}
		if _, err := RunnerPackage(c.cfg.RunnerCache, p.RunnerOS); err != nil {
			ok = false
		}
		if ok {
			ready = append(ready, name)
		}
	}
	return ready
}

// diskOK: a full disk would break running jobs and the system alike, so new VMs
// wait (in GitHub's queue) until space is back. Logged once per episode.
func (c *Controller) diskOK() bool {
	free := FreeDiskGB(c.cfg.StateDir)
	ok := free < 0 || free >= c.cfg.MinFreeDiskGB
	if !ok && c.diskLow.CompareAndSwap(false, true) {
		c.log.Error("free disk below min_free_disk_gb; not starting VMs", "free_gb", free, "min_gb", c.cfg.MinFreeDiskGB)
	} else if ok {
		c.diskLow.Store(false)
	}
	return ok
}

// connectWait is how long a started runner may take to reach GitHub (to say it listens for
// its job, or take it). One does within seconds (6 to 31 measured, from its process's
// start); one that can't (no name lookups, no route out of the VM) retries for as long as
// it lives, and nothing in the VM looks stuck meanwhile. Only time in which the Mac had a
// core to spare counts (watchConnect), so a starved Mac's slow runner is not taken for
// one cut off. A variable: tests shorten it.
var connectWait = 5 * time.Minute

// offlineFirst and offlineMax bound how long a platform whose VMs could not reach GitHub
// offers no room: the pause doubles with each try that fails, so a Mac whose network
// stays broken costs a job a try now and then, and one mended takes jobs again within
// offlineMax. Variables: tests shorten them.
var offlineFirst, offlineMax = 10 * time.Minute, 40 * time.Minute

// startFirst is the first pause of a platform whose VM could not start its runner
// (cannotStart), doubling to offlineMax as well: such a VM fails within seconds, where one
// that can't reach GitHub costs its job connectWait, so it may try again sooner, and a
// failure that was a one-off costs little. A variable: tests shorten it.
var startFirst = time.Minute

// offlineView: per platform, this Mac's VMs could not reach GitHub lately (Offline), and
// whether one has reached it since (proven).
type offlineView struct {
	mu     sync.Mutex
	m      map[string]Offline
	proven map[string]bool // a runner of the platform reached GitHub since the last mark, or since the start
}

// Offline is a platform whose last try here could not reach GitHub. Until Until it has no
// room here, so the pool's other Macs take its jobs; then one job tries again. Times are
// wall clock, as status shows them: Go's monotonic clock stops while the Mac sleeps.
type Offline struct {
	Since  time.Time `json:"since"`
	Until  time.Time `json:"until"`
	Runner string    `json:"runner"`        // the last that failed: its job log says why
	VPN    string    `json:"vpn,omitempty"` // the tunnel GitHub's route took then (githubTunnel)
	Tries  int       `json:"tries"`         // tries in a row that failed: an outage counts once
	Last   time.Time `json:"last"`          // when the last try failed: runners started before it fail with it
	Why    string    `json:"why,omitempty"` // what kept its VM from starting a runner at all (cannotStart); none: GitHub's reach
}

// netOK: this Mac's VMs of platform are not paused for failing to reach GitHub.
func (c *Controller) netOK(platform string) bool {
	c.offline.mu.Lock()
	defer c.offline.mu.Unlock()
	o, ok := c.offline.m[platform]
	return !ok || !time.Now().Round(0).Before(o.Until)
}

// netFree is the room for platform's jobs as far as reaching GitHub goes: none while it
// is paused (netOK), one job at a time until a runner of it reaches GitHub, since this
// Mac's start or its last failed try, and the pool's room (Pool.Free) once one has. GitHub
// does not move a job assigned to a scale set to another, even once that scale set is
// gone, so a Mac whose VMs can't reach GitHub must hold as few jobs as it can: one.
func (c *Controller) netFree(platform string) int {
	free := c.pool.Free(platform)
	if !c.netOK(platform) {
		return 0
	}
	c.offline.mu.Lock()
	proven := c.offline.proven[platform]
	c.offline.mu.Unlock()
	if proven {
		return free
	}
	if running, _ := c.pool.Snapshot(); running[platform] > 0 {
		return 0 // its try is in flight
	}
	return min(free, 1)
}

// unreachable records that runner, of platform, started at launched, could not reach
// GitHub within connectWait: the platform offers no room here for a while (offlineFirst,
// doubling with each try that fails), and the pool hears of it at once. A runner started
// before the last mark failed in the same outage: it counts no further.
func (c *Controller) unreachable(platform, runner string, launched time.Time) Offline {
	return c.failedTry(platform, runner, launched, offlineFirst, "")
}

// cannotStart records that runner's VM, of platform, started at since, failed before its
// runner's process began (it did not boot, or the runner's package did not unpack: why).
// What breaks one such VM breaks the next (a Tart or an image that changed), so it counts
// as a try that could not reach GitHub does: without the pause, the job assigned here
// would boot VM after VM, seconds apart, and the Mac would keep offering room it has not,
// so its jobs would never go to another Mac or to GitHub's runners.
func (c *Controller) cannotStart(platform, runner string, since time.Time, why error) Offline {
	return c.failedTry(platform, runner, since, startFirst, why.Error())
}

// failedTry pauses platform after a try that failed: for first, doubling with each try in
// a row that fails, up to offlineMax.
func (c *Controller) failedTry(platform, runner string, launched time.Time, first time.Duration, why string) Offline {
	now, vpn := time.Now(), githubTunnel()
	c.offline.mu.Lock()
	if c.offline.m == nil {
		c.offline.m = map[string]Offline{}
	}
	o, had := c.offline.m[platform]
	if had && launched.Before(o.Last) {
		c.offline.mu.Unlock()
		return o
	}
	if o.Tries == 0 {
		o.Since = now.Round(0)
	}
	o.Tries++
	pause := offlineMax
	if o.Tries <= 8 {
		pause = min(first<<(o.Tries-1), offlineMax)
	}
	o.Until, o.Runner, o.VPN, o.Last, o.Why = now.Add(pause).Round(0), runner, vpn, now, why
	c.offline.m[platform] = o
	delete(c.offline.proven, platform)
	c.offline.mu.Unlock()
	if why != "" {
		c.log.Error("VMs cannot start their runner; no room for their jobs here for now", "platform", platform,
			"runner", runner, "until", o.Until.Format(time.TimeOnly), "err", why)
	} else {
		c.log.Error("VMs cannot reach GitHub; no room for their jobs here for now", "platform", platform,
			"runner", runner, "until", o.Until.Format(time.TimeOnly), "vpn", vpn)
	}
	c.roomChanged()
	afterWall(o.Until, c.roomChanged) // room again: a job assigned here, or the next, tries
	return o
}

// afterWall calls f once the wall clock reaches t: a plain timer runs on Go's monotonic
// clock, which on darwin stops while the Mac sleeps, so it waits in steps of at most a
// minute and looks at the wall clock again after each.
func afterWall(t time.Time, f func()) {
	var step func()
	step = func() {
		if d := time.Until(t.Round(0)); d > 0 {
			time.AfterFunc(min(d, time.Minute), step)
			return
		}
		f()
	}
	step()
}

// reachable records that a runner of platform reached GitHub: its VMs work.
func (c *Controller) reachable(platform string) {
	c.offline.mu.Lock()
	_, was := c.offline.m[platform]
	delete(c.offline.m, platform)
	proven := c.offline.proven[platform]
	if c.offline.proven == nil {
		c.offline.proven = map[string]bool{}
	}
	c.offline.proven[platform] = true
	c.offline.mu.Unlock()
	if was {
		c.log.Info("VMs reach GitHub again", "platform", platform)
	}
	if was || !proven {
		c.roomChanged()
	}
}

func (c *Controller) offlineNow() map[string]Offline {
	c.offline.mu.Lock()
	defer c.offline.mu.Unlock()
	if len(c.offline.m) == 0 {
		return nil
	}
	return maps.Clone(c.offline.m)
}

// starved: this Mac had no logical CPU to spare lately (hostLoad), so a VM's work goes
// slowly for want of a core.
func (c *Controller) starved() bool {
	l := c.hostLoad()
	return l.ok && c.cfg.cores > 0 && l.Other+l.Jobs > float64(c.cfg.cores)-1
}

// roomChanged: what this Mac can take changed; GitHub, the pool and status hear of it,
// and a job assigned here that waited for room starts at once (Pool.Wake: reconcile).
func (c *Controller) roomChanged() {
	c.forEachSupervisor(func(s *Supervisor) { s.capacityChanged() })
	c.pool.Wake()
	c.statusChanged()
}

// githubProbe is an address of github.com, in the range GitHub publishes for its web
// and API (api.github.com/meta, "web"), for when api.github.com's own can't be looked up.
const githubProbe = "140.82.112.3"

// githubTunnel is the interface this Mac's route to GitHub (api.github.com, where
// runners connect first) takes when it is a VPN's tunnel, "" if not. It asks for that
// address's route, not the default one: a split tunnel may carry GitHub or not, and a
// VPN that takes all traffic with two half routes (0/1 and 128/1, as OpenVPN's def1 and
// wg-quick do) leaves the default route alone.
func githubTunnel() string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	addr := githubProbe
	if ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", "api.github.com"); err == nil && len(ips) > 0 {
		addr = ips[0].String()
	}
	out, _ := exec.Command("/sbin/route", "-n", "get", addr).Output()
	return tunnelOf(out)
}

// tunnelNote is what a person reads of tunnel (githubTunnel), "" for none.
func tunnelNote(tunnel string) string {
	if tunnel == "" {
		return ""
	}
	return " (this Mac's traffic to GitHub goes through a VPN, " + tunnel + ", so its VMs use the VPN-safe " +
		"network, which reaches GitHub the way this Mac's own apps do; if they still can't, the VPN or the " +
		"network behind it blocks GitHub or inspects its encrypted traffic, and Paddock tries again by itself)"
}

// vpnLine is what status and doctor say while tunnel (githubTunnel) carries GitHub's route.
func vpnLine(tunnel string) string {
	return "This Mac's route to GitHub goes through a VPN (" + tunnel + "): new macOS and Ubuntu VMs use the " +
		"VPN-safe network, which reaches GitHub the way this Mac's own apps do, and Windows VMs always do."
}

// tunnelOf reads route(8)'s `get`: its "interface:" line, if a tunnel's: utun (most
// VPNs, NetworkExtension ones among them), ipsec (macOS's own IKEv2) or ppp (L2TP).
func tunnelOf(out []byte) string {
	for _, l := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), ":"); ok && k == "interface" {
			v = strings.TrimSpace(v)
			for _, p := range []string{"utun", "ipsec", "ppp"} {
				if strings.HasPrefix(v, p) {
					return v
				}
			}
		}
	}
	return ""
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func (c *Controller) client(repo Repo) (*scaleset.Client, error) {
	if cl := c.clients[repo.FullName]; cl != nil {
		return cl, nil
	}
	cl, err := scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
		GitHubConfigURL: "https://github.com/" + repo.FullName,
		GitHubAppAuth:   scaleset.GitHubAppAuth{ClientID: c.cfg.AppID, InstallationID: c.instID, PrivateKey: c.appKey},
		SystemInfo:      scaleset.SystemInfo{System: "paddock", Version: version, Subsystem: "controller"},
	})
	if err != nil {
		return nil, err
	}
	c.clients[repo.FullName] = cl
	return cl, nil
}

// newSupervisor runs with c.mu held.
func (c *Controller) newSupervisor(r Repo, platform string, pin bool) (*Supervisor, error) {
	cl, err := c.client(r)
	if err != nil {
		return nil, err
	}
	name, label := c.cfg.ScaleSetName(platform), c.cfg.Label(platform)
	if pin {
		name, label = c.cfg.PinSetName(platform), c.cfg.PinLabel(platform)
	}
	return &Supervisor{
		c: c, repo: r.FullName, platform: platform, name: name, label: label, pin: pin, api: cl,
		log: c.log.With("repo", r.Name, "scale_set", name),
		open: func(ctx context.Context, setID int) (Session, error) {
			return cl.MessageSessionClient(ctx, setID, c.cfg.Host)
		},
		newVM: func(platform, name string, log *os.File) (VM, error) { return NewVM(c.cfg, platform, name, log) },
	}, nil
}

func (c *Controller) shutdown() {
	c.mu.Lock()
	sups := make([]*Supervisor, 0, len(c.sups))
	for _, s := range c.sups {
		sups = append(sups, s)
	}
	c.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range sups {
		wg.Add(1)
		go func() { defer wg.Done(); s.Stop(false) }() // scale sets stay; queued jobs wait for us
	}
	wg.Wait()
	c.writeStatus()
	c.log.Info("stopped")
}

// ------------------------------------------------------------------ crash safety

type trackedRunner struct {
	Repo string `json:"repo"`
	Name string `json:"name"`
	ID   int    `json:"id"`
}

// trackRunner records each registered runner on disk until it is gone, so that a
// crash or power loss never leaves a registered runner behind.
func (c *Controller) trackRunner(repo, name string, id int, add bool) {
	p := filepath.Join(c.cfg.StateDir, "runners", name+".json")
	if !add {
		_ = os.Remove(p)
		return
	}
	b, _ := json.Marshal(trackedRunner{repo, name, id})
	_ = os.WriteFile(p, b, 0o600)
}

// cleanup removes whatever a previous run left: job VMs and their gvproxy networks,
// Windows overlays and QEMU processes, and runners still registered with GitHub.
func (c *Controller) cleanup(ctx context.Context) {
	if out, err := tart(ctx, c.cfg, "list", "--source", "local", "--quiet"); err == nil {
		for _, name := range strings.Fields(string(out)) {
			if strings.HasPrefix(name, jobPrefix) {
				c.log.Info("removing leftover VM", "vm", name)
				tartHalt(c.cfg, name, nil)
				_, _ = tart(ctx, c.cfg, "delete", name)
			}
		}
	}
	reapRelays(c.cfg, func(name string) bool { return strings.HasPrefix(name, jobPrefix) })
	_ = exec.Command("/usr/bin/pkill", "-U", fmt.Sprint(os.Getuid()), "-f", "qemu-system-aarch64 -name "+jobPrefix).Run()
	_ = os.RemoveAll(filepath.Join(c.cfg.StateDir, "vms"))
	files, _ := filepath.Glob(filepath.Join(c.cfg.StateDir, "runners", "*.json"))
	for _, f := range files {
		var t trackedRunner
		b, _ := os.ReadFile(f)
		if json.Unmarshal(b, &t) == nil && t.ID != 0 {
			c.mu.Lock()
			cl, err := c.client(Repo{FullName: t.Repo})
			c.mu.Unlock()
			if err == nil {
				if err := cl.RemoveRunner(ctx, int64(t.ID)); err == nil || isNotFound(err) {
					c.log.Info("removed leftover runner", "runner", t.Name, "repo", t.Repo)
				}
			}
		}
		_ = os.Remove(f)
	}
}

// ------------------------------------------------------------------ status

type SetStatus struct {
	Repo       string   `json:"repo"`
	Label      string   `json:"label"`
	Name       string   `json:"name"`
	ScaleSetID int      `json:"scale_set_id"`
	Assigned   int      `json:"assigned_jobs"`
	Runners    []Runner `json:"runners"`
}

type Status struct {
	Host      string             `json:"host"`
	Pool      string             `json:"pool"`
	Control   string             `json:"control_repo,omitempty"`
	Paused    bool               `json:"paused,omitempty"`
	Available bool               `json:"available"`
	Estimate  Estimate           `json:"estimate"`     // for this Mac's next job, now
	Load      hostLoad           `json:"load"`         // logical CPUs busy
	Me        *Peer              `json:"me,omitempty"` // as this Mac last published itself
	Peers     []Peer             `json:"peers,omitempty"`
	Routes    map[string]string  `json:"routes,omitempty"`
	Missing   []string           `json:"missing_permissions,omitempty"` // the fallback's, not yet granted
	Updated   time.Time          `json:"updated"`
	PID       int                `json:"pid"`
	Version   string             `json:"version"`
	Running   map[string]int     `json:"running"`
	MemoryGB  int                `json:"memory_gb"`
	BudgetGB  int                `json:"memory_budget_gb"`
	Sets      []SetStatus        `json:"scale_sets"`
	Offline   map[string]Offline `json:"offline,omitempty"` // platforms whose VMs could not reach GitHub
	// AppRejected: GitHub rejects the App's credentials (AppRejectedError), so nothing
	// runs; AppID is the App it rejected.
	AppRejected string `json:"app_rejected,omitempty"`
	AppID       string `json:"app_id,omitempty"`
}

// rejectedRetry: how long a service whose App GitHub rejects waits before it tries again.
var rejectedRetry = 10 * time.Minute

func (c *Controller) statusWriter(ctx context.Context) {
	heartbeat := time.NewTicker(30 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.dirty:
		case <-heartbeat.C:
		}
		c.writeStatus()
		time.Sleep(250 * time.Millisecond) // coalesce bursts
	}
}

func (c *Controller) writeStatus() {
	c.mu.Lock()
	sups := make([]*Supervisor, 0, len(c.sups))
	for _, s := range c.sups {
		sups = append(sups, s)
	}
	c.mu.Unlock()
	running, used := c.pool.Snapshot()
	st := Status{Host: c.cfg.Host, Pool: c.cfg.Pool, Control: c.controlRepo(), Paused: c.paused.Load() > 0,
		Estimate: c.estimateNow(), Load: c.hostLoad(), Updated: time.Now(), PID: os.Getpid(), Version: version,
		Running: running, MemoryGB: used, BudgetGB: c.cfg.MemoryBudgetGB, Offline: c.offlineNow()}
	c.coord.mu.Lock()
	st.Available, st.Routes, st.Missing = c.coord.available, c.coord.routes, c.coord.missing
	if c.coord.published {
		me := c.coord.me
		st.Me = &me
	}
	for _, p := range c.coord.peers {
		st.Peers = append(st.Peers, p)
	}
	c.coord.mu.Unlock()
	sort.Slice(st.Peers, func(i, j int) bool { return st.Peers[i].Host < st.Peers[j].Host })
	for _, s := range sups {
		st.Sets = append(st.Sets, s.snapshot())
	}
	sort.Slice(st.Sets, func(i, j int) bool {
		return st.Sets[i].Repo+st.Sets[i].Label < st.Sets[j].Repo+st.Sets[j].Label
	})
	c.saveStatus(st)
}

func (c *Controller) saveStatus(st Status) {
	b, _ := json.MarshalIndent(st, "", "  ")
	tmp := filepath.Join(c.cfg.StateDir, "status.json.tmp")
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, filepath.Join(c.cfg.StateDir, "status.json"))
	}
}

// teardown deletes this machine's scale sets from every repository the App can
// see, so that no workflow waits on a runner that will never come. For uninstalling.
// Where no other live Mac serves a repository, it also deletes the platform variables
// Paddock set there (fallback.go): nothing is left to bring its jobs back.
func teardown(ctx context.Context, cfg *Config, log *slog.Logger) error {
	c, err := NewController(cfg, log)
	if err != nil {
		return err
	}
	if c.instID, err = c.gh.InstallationID(ctx); err != nil {
		return err
	}
	repos, err := c.gh.Repos(ctx)
	if err != nil {
		return err
	}
	vars := map[string][]variable{}
	var failures []error // variables that would not delete: reported at the end, once every scale set is gone
	var others []Peer    // the other live Macs of the pool, from the control repository's variables
	for _, r := range repos {
		v, err := c.gh.Variables(ctx, r.FullName)
		if err != nil {
			continue // no Actions, or no access: nothing of Paddock's there
		}
		vars[r.FullName] = v
		for _, x := range v {
			var p Peer
			if strings.HasPrefix(x.Name, hostVarPrefix) && json.Unmarshal([]byte(x.Value), &p) == nil &&
				p.Host != cfg.Host && p.age(time.Now()) <= peerStale {
				others = append(others, p)
			}
		}
	}
	for _, r := range repos {
		if rec := sentRecord(vars[r.FullName]); len(rec) > 0 && steward(others, shortRepo(r.FullName)) == "" {
			failed := false
			for p, l := range rec {
				for _, x := range vars[r.FullName] {
					if x.Name == platformVar(p) && x.Value == l {
						if err := c.gh.DeleteVariable(ctx, r.FullName, x.Name); err != nil {
							log.Error("delete variable: left for the next teardown, which deletes it", "repo", r.FullName, "variable", x.Name, "err", err)
							failed = true
							failures = append(failures, fmt.Errorf("%s: variable %s: %w", r.FullName, x.Name, err))
						}
					}
				}
			}
			if !failed { // the record stays while a variable it names does, so a second run finds both
				if err := c.gh.DeleteVariable(ctx, r.FullName, sentVar); err != nil {
					log.Error("delete variable: left for the next teardown, which deletes it", "repo", r.FullName, "variable", sentVar, "err", err)
					failures = append(failures, fmt.Errorf("%s: variable %s: %w", r.FullName, sentVar, err))
				} else {
					log.Info("deleted the runs-on variables Paddock set", "repo", r.FullName)
				}
			}
		}
		cl, err := c.client(r)
		if err != nil {
			return err
		}
		var names []string
		for _, p := range cfg.PlatformNames() {
			names = append(names, cfg.ScaleSetName(p), cfg.PinSetName(p))
		}
		for _, name := range names {
			set, err := cl.GetRunnerScaleSet(ctx, 1, name)
			if err != nil || set == nil {
				continue
			}
			if err := cl.DeleteRunnerScaleSet(ctx, set.ID); err != nil {
				log.Error("delete scale set", "repo", r.FullName, "label", set.Name, "err", err)
				continue
			}
			log.Info("deleted scale set", "repo", r.FullName, "label", set.Name)
		}
	}
	return errors.Join(failures...)
}
