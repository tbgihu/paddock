package main

// Pool coordination: each job goes to the Mac of the pool that would finish it soonest,
// or to where its repository is routed first. A Mac that is not available (`paddock
// available off`, and a laptop until its owner says otherwise) serves only the
// repositories routed to it.
//
// GitHub gives a job to any scale set with its label that reports room on its long poll
// (scaleset.go), so the pool steers by capacity: for each repository and platform, only
// one Mac, the leader, offers GitHub room for new jobs. Every Mac works the leader out by
// itself, from the same shared state, with the same rule (leader), so they agree without
// talking to each other.
//
// The shared state is Actions variables in the control repository, read with one
// conditional request (a 304 costs no rate limit):
//
//	PADDOCK_HOST_STUDIO   {"host":"studio","ts":1764000000,"speed":4.1,"cores":9.6,
//	                       "free":{"linux":6,"macos":2},"repos":["app","web"],"available":true}
//	PADDOCK_ROUTE_WEBAPP  {"repo":"webapp","host":"laptop"}
//
// Each Mac writes only its own PADDOCK_HOST_ variable, so concurrent writers never
// clobber each other: its estimate for the next job (speed.go), its free slots per
// platform, the repositories it serves, whether it is available, and a timestamp. A
// variable older than peerStale is ignored, one older than peerExpire deleted by any
// Mac, and a Mac that stops deletes its own: a Mac that sleeps, crashes or leaves never
// holds CI up for longer than peerStale.
//
// A route is a preference with overflow: the routed Mac takes the repository's jobs
// first, and the rest of the pool takes what doesn't fit. A route to a Mac that is
// stale, absent or doesn't serve the repository is ignored: automatic.
// A strict pin already exists, in the workflow: `runs-on: studio-linux`.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	hostVarPrefix  = "PADDOCK_HOST_"
	routeVarPrefix = "PADDOCK_ROUTE_"

	peerStale  = 3 * time.Minute  // older: ignored
	peerExpire = 10 * time.Minute // older: deleted

	heartbeatLeading = time.Minute       // others hold back for this Mac: keep it fresh
	heartbeatQuiet   = 150 * time.Second // nobody waits on this Mac: just stay visible
	readWithPeers    = 10 * time.Second  // how often to look at the pool (304s are free)
	readAlone        = 30 * time.Second
	tickSpacing      = 2 * time.Second // coalesces bursts of local changes

	// hysteresis: estimates within 10% of the best are a tie, which the name breaks; and
	// a Mac republishes its estimate only once it has moved by more than 10%.
	hysteresis = 0.10
)

// Peer is one Mac of the pool, as its PADDOCK_HOST_ variable says.
type Peer struct {
	Host string `json:"host"`
	TS   int64  `json:"ts"`
	Estimate
	// Free is the jobs it could start now, per platform it serves: within its slots, memory
	// and disk, and only with the CPU for one more (cpuRoom). Why says, where Free is 0,
	// what stops it: full, cpu, disk, paused, offline (its VMs could not reach GitHub lately,
	// Controller.unreachable) or failing (they could not start a runner); Busy, for cpu, how much of the Mac's CPU
	// the owner's own work takes, in percent.
	Free      map[string]int    `json:"free,omitempty"`
	Why       map[string]string `json:"why,omitempty"`
	Busy      int               `json:"busy,omitempty"`
	Repos     []string          `json:"repos,omitempty"`  // repositories it serves (names, lowercase)
	Available bool              `json:"available"`        // if not, it serves only what is routed to it
	Laptop    bool              `json:"laptop,omitempty"` // it sleeps with its lid, so its silence is no news
	// Knows, of a Mac that is not available: the repositories it would serve if it were. It
	// may look after their fallback (steward) while no Mac serves them.
	Knows []string `json:"knows,omitempty"`
	// The GitHub fallback (fallback.go), for the repositories this Mac looks after: the jobs
	// waiting for a Mac and those sent to GitHub's runners, per "repo/platform"; and when
	// GitHub last refused a job, as a Unix time.
	Waiting  map[string]int `json:"waiting,omitempty"`
	Overflow []string       `json:"overflow,omitempty"`
	Refused  int64          `json:"refused,omitempty"`
}

func (p Peer) age(now time.Time) time.Duration { return now.Sub(time.Unix(p.TS, 0)) }
func (p Peer) serves(repo string) bool         { return slices.Contains(p.Repos, repo) }
func (p Peer) knows(repo string) bool          { return slices.Contains(p.Knows, repo) }

type Route struct {
	Repo string `json:"repo"`
	Host string `json:"host"`
}

// varSuffix maps a name to the characters a variable name may have (letters, digits, _).
func varSuffix(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		}
		return '_'
	}, s)
}

func hostVar(host string) string  { return hostVarPrefix + varSuffix(host) }
func routeVar(repo string) string { return routeVarPrefix + varSuffix(repo) }

// shortRepo is how the pool names a repository: its name, lowercase (one owner).
func shortRepo(full string) string { return strings.ToLower(full[strings.LastIndex(full, "/")+1:]) }

// leader is the Mac that should take the next job of repo on platform, of macs (this Mac
// and the live peers); "" if none has room. Of those with room: the Mac the repository is
// routed to, if that is one of them; otherwise the one with the best estimate (whether
// the Mac is a laptop or a desktop doesn't matter). Estimates within hysteresis of the
// best are a tie, broken by name, so that a 1% difference never moves the pool's jobs.
// The rule depends only on the shared state, so every Mac that reads it picks the same one.
func leader(macs []Peer, routes map[string]string, repo, platform string) string {
	var room, pref []Peer
	for _, m := range macs {
		if m.serves(repo) && m.Free[platform] > 0 {
			room = append(room, m)
			if m.Host == routes[repo] {
				pref = append(pref, m)
			}
		}
	}
	if len(pref) == 0 {
		pref = room
	}
	best := 0.0
	for _, m := range pref {
		best = max(best, m.Score())
	}
	pick := ""
	for _, m := range pref {
		if m.Score()*(1+hysteresis) >= best && (pick == "" || m.Host < pick) {
			pick = m.Host
		}
	}
	return pick
}

// sticky is the estimate to publish: the last one, until the Mac's has moved by more than
// hysteresis, so that noise in the load doesn't rewrite the variable or reorder the pool.
func sticky(published, now Estimate) Estimate {
	p, n := published.Score(), now.Score()
	if published.Speed > 0 && math.Abs(n-p) <= hysteresis*p {
		return published
	}
	return now
}

// coordView is this Mac's reading of the pool.
type coordView struct {
	mu        sync.Mutex
	peers     map[string]Peer      // the other Macs, as last read
	routes    map[string]string    // repository -> Mac
	quiet     map[string]time.Time // Macs that went silent without a goodbye, and when they were last heard
	me        Peer                 // this Mac, as last published
	published bool
	lastWrite time.Time
	available bool // this Mac takes jobs (availableNow), or only what is routed to it
	restored  bool // its variable was read back once, at start
	// The fallback's (fallback.go): where no Mac of the pool has room, per "repo/platform";
	// what this Mac publishes of it (Waiting, Overflow, Refused); and the App's permissions
	// it lacks, once checked.
	full     map[string]noRoom
	lastFull map[string]noRoom // when each last had no room, and why (for the job's notice)
	ran      map[string]bool   // the "repo/platform" some Mac has run since this one started
	waiting  map[string]int
	overflow []string
	refused  time.Time
	missing  []string
	checked  bool
	tick     sync.Mutex
	notify   chan struct{}
}

// noteQuiet compares the pool now read with the last: a Mac that stops says goodbye by deleting
// its variable, so one whose variable went after it had been silent a while (peerStale) just
// went dark. A laptop's silence is its lid. v.mu held.
func (v *coordView) noteQuiet(peers map[string]Peer, now time.Time) {
	for h, p := range v.peers {
		if _, here := peers[h]; !here && !p.Laptop && p.age(now) > peerStale {
			if v.quiet == nil {
				v.quiet = map[string]time.Time{}
			}
			v.quiet[h] = time.Unix(p.TS, 0)
		}
	}
	for h := range peers {
		delete(v.quiet, h)
	}
}

// Available reports whether this Mac takes jobs, or only those routed to it.
func (c *Controller) Available() bool {
	c.coord.mu.Lock()
	defer c.coord.mu.Unlock()
	return c.coord.available
}

// takes: this Mac serves repo (a full name): it is available, or repo is routed here.
func (c *Controller) takes(repo string) bool { return c.Available() || c.routedHere(repo) }

// routedHere: some repository is routed to this Mac.
func (c *Controller) routedHere(repo string) bool {
	c.coord.mu.Lock()
	defer c.coord.mu.Unlock()
	return c.coord.routes[shortRepo(repo)] == c.cfg.Host
}

// leads reports whether this Mac should offer GitHub room for new jobs of repo on
// platform: it is the leader, or nobody else has room. Called on every poll.
func (c *Controller) leads(repo, platform string) bool {
	repo = shortRepo(repo)
	free, _ := c.room(platform)
	now := time.Now()
	c.coord.mu.Lock()
	defer c.coord.mu.Unlock()
	me := c.coord.me
	me.Host, me.Repos, me.Free = c.cfg.Host, []string{repo}, map[string]int{platform: free}
	l := leader(c.livePeers(me, now), c.coord.routes, repo, platform)
	return l == "" || l == c.cfg.Host
}

// room is how many more jobs of platform this Mac could start now, and, where none, why
// (Peer.Why). It is the one answer: what the Mac tells GitHub (Supervisor.capacity), what it
// tells the pool (localState) and whether it leads (leads) all come from it, so they never
// disagree.
func (c *Controller) room(platform string) (free int, why string) {
	free = c.netFree(platform)
	switch {
	case c.paused.Load() > 0:
		why = "paused"
	case !c.diskOK():
		why = "disk"
	case !c.netOK(platform):
		why = "offline"
		if c.offlineNow()[platform].Why != "" {
			why = "failing"
		}
	case free == 0 && c.pool.OthersFill(platform):
		why = "other macOS VMs"
	case free == 0:
		why = "full" // or its first VM is yet to reach GitHub, and room for one more waits on it
	case !c.cpuRoom(platform):
		why = "cpu" // another Mac with the CPU takes the job first
	default:
		return free, ""
	}
	return 0, why
}

// livePeers is me and the peers heard from within peerStale; c.coord.mu held.
func (c *Controller) livePeers(me Peer, now time.Time) []Peer {
	macs := []Peer{me}
	for _, p := range c.coord.peers {
		if p.age(now) <= peerStale {
			macs = append(macs, p)
		}
	}
	return macs
}

// coordChanged wakes the coordination loop (local capacity or load changed).
func (c *Controller) coordChanged() {
	select {
	case c.coord.notify <- struct{}{}:
	default:
	}
}

func (c *Controller) coordLoop(ctx context.Context) {
	warned := false
	repo := ""
	for {
		repo = c.controlRepo()
		wait, err := readAlone, error(nil)
		if repo != "" {
			wait, err = c.coordTick(ctx, repo, time.Now())
		}
		if err != nil && ctx.Err() == nil {
			var h *HTTPError
			if errors.As(err, &h) && (h.Status == http.StatusForbidden || h.Status == http.StatusNotFound) {
				if !warned {
					c.log.Warn("pool coordination unavailable: control repository missing or the App lacks Variables (write)",
						"repo", repo, "err", err)
					warned = true
				}
				wait = 5 * time.Minute
			} else {
				c.log.Warn("pool coordination", "err", err)
			}
		}
		next := time.After(wait)
	waiting:
		for {
			select {
			case <-ctx.Done():
				c.leave(context.WithoutCancel(ctx), repo)
				return
			case <-next:
				break waiting
			case <-c.coord.notify:
				if !c.localChanged() {
					continue // nothing the pool needs to hear about: no request
				}
				select { // coalesce a burst of changes
				case <-ctx.Done():
				case <-time.After(tickSpacing):
				}
				break waiting
			}
		}
	}
}

// localState is this Mac as it would publish itself now; c.coord.mu not held.
func (c *Controller) localState(now time.Time) Peer {
	repos, platforms := c.servedSets()
	knows := slices.DeleteFunc(c.knownRepos(), func(r string) bool { return slices.Contains(repos, r) })
	c.coord.mu.Lock()
	prev := c.coord.me
	c.coord.mu.Unlock()
	// The CPU rule goes by the published estimate, which moves only by more than
	// hysteresis: the pool hears of it no more often than of the estimate itself.
	est := sticky(prev.Estimate, c.estimateNow())
	free, why := map[string]int{}, map[string]string{}
	for _, p := range platforms {
		n, w := c.room(p)
		if free[p] = n; w != "" {
			why[p] = w
		}
	}
	busy := 0
	if slices.Contains(slices.Collect(maps.Values(why)), "cpu") && c.cfg.cores > 0 {
		busy = min(100, int(math.Round(c.hostLoad().Other/float64(c.cfg.cores)*100)))
		if prev.Busy > 0 && abs(busy-prev.Busy) < 10 {
			busy = prev.Busy // as sticky as the estimate
		}
	}
	if len(why) == 0 {
		why = nil
	}
	c.coord.mu.Lock()
	defer c.coord.mu.Unlock()
	me := Peer{Host: c.cfg.Host, TS: now.Unix(), Estimate: est, Free: free, Why: why, Busy: busy, Repos: repos,
		Available: c.coord.available, Laptop: c.cfg.laptop, Overflow: c.coord.overflow}
	if !me.Available && len(knows) > 0 {
		me.Knows = knows
	}
	if len(c.coord.waiting) > 0 {
		me.Waiting = maps.Clone(c.coord.waiting)
	}
	if !c.coord.refused.IsZero() {
		me.Refused = c.coord.refused.Unix()
	}
	return me
}

func abs(n int) int { return max(n, -n) }

// differs: what the pool knows of this Mac (published) is out of date; c.coord.mu held.
func (c *Controller) differs(me Peer) bool {
	prev := c.coord.me
	if !c.coord.published {
		return c.publishes(me)
	}
	return !samePeer(me, prev)
}

// samePeer: what a and b say of their Mac is the same, but for the time they said it.
func samePeer(a, b Peer) bool {
	return a.Estimate == b.Estimate && maps.Equal(a.Free, b.Free) && maps.Equal(a.Why, b.Why) && a.Busy == b.Busy &&
		slices.Equal(a.Repos, b.Repos) && a.Available == b.Available && slices.Equal(a.Knows, b.Knows) &&
		maps.Equal(a.Waiting, b.Waiting) && slices.Equal(a.Overflow, b.Overflow) && a.Refused == b.Refused
}

// publishes: this Mac belongs in the pool's state. One that serves something does; so
// does one that is not available, so the pool can say where it is ("laptop not
// available") when no Mac has room.
func (c *Controller) publishes(me Peer) bool { return len(me.Repos) > 0 || !me.Available }

// localChanged: this Mac has something new to tell the pool.
func (c *Controller) localChanged() bool {
	me := c.localState(time.Now())
	c.coord.mu.Lock()
	defer c.coord.mu.Unlock()
	return c.differs(me) || (c.coord.published && !c.publishes(me))
}

// leave hands this Mac's share of the pool back at once: its variable goes.
func (c *Controller) leave(ctx context.Context, repo string) {
	c.coord.mu.Lock()
	published := c.coord.published
	c.coord.published = false
	c.coord.mu.Unlock()
	if published && repo != "" {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		_ = c.gh.DeleteVariable(ctx, repo, hostVar(c.cfg.Host))
	}
}

// servedSets: the repositories (lowercase names) and platforms this Mac takes new jobs for.
func (c *Controller) servedSets() (repos, platforms []string) {
	c.forEachSupervisor(func(s *Supervisor) {
		if s.draining.Load() {
			return
		}
		if r := shortRepo(s.repo); !slices.Contains(repos, r) {
			repos = append(repos, r)
		}
		if !slices.Contains(platforms, s.platform) {
			platforms = append(platforms, s.platform)
		}
	})
	sort.Strings(repos)
	sort.Strings(platforms)
	return repos, platforms
}

// coordTick reads the pool, publishes this Mac's state when it changed or its heartbeat
// is due, deletes expired Macs, and returns when to look again.
func (c *Controller) coordTick(ctx context.Context, repo string, now time.Time) (time.Duration, error) {
	c.coord.tick.Lock()
	defer c.coord.tick.Unlock()
	vars, err := c.gh.Variables(ctx, repo)
	if err != nil {
		return readWithPeers, err
	}
	peers, routes := map[string]Peer{}, map[string]string{}
	var mine *Peer
	for _, v := range vars {
		switch {
		case strings.HasPrefix(v.Name, hostVarPrefix):
			var p Peer
			if json.Unmarshal([]byte(v.Value), &p) != nil || !nameRe.MatchString(p.Host) || hostVar(p.Host) != v.Name {
				continue
			}
			if p.age(now) > peerExpire {
				c.log.Info("a Mac of the pool went quiet; its variable is removed", "host", p.Host, "age", p.age(now).Round(time.Second))
				if err := c.gh.DeleteVariable(ctx, repo, v.Name); err != nil {
					return readWithPeers, err
				}
				continue
			}
			if p.Host == c.cfg.Host {
				mine = &p
				continue
			}
			peers[p.Host] = p
		case strings.HasPrefix(v.Name, routeVarPrefix):
			var r Route
			if json.Unmarshal([]byte(v.Value), &r) == nil && nameRe.MatchString(r.Host) && routeVar(r.Repo) == v.Name {
				routes[strings.ToLower(r.Repo)] = r.Host
			}
		}
	}

	c.coord.mu.Lock()
	if !c.coord.restored && mine != nil && mine.Refused > 0 {
		c.coord.refused = time.Unix(mine.Refused, 0) // and the hold after GitHub refused a job
	}
	c.coord.restored = true
	c.coord.mu.Unlock()
	me := c.localState(now)

	c.coord.mu.Lock()
	changed := c.differs(me)
	routesChanged := !maps.Equal(routes, c.coord.routes)
	viewChanged := routesChanged || !samePeers(peers, c.coord.peers, now)
	c.coord.noteQuiet(peers, now)
	c.coord.peers, c.coord.routes = peers, routes
	// Others hold back for this Mac where it leads and they have room too: they must
	// know it is still there.
	live := c.livePeers(me, now)
	heartbeat := heartbeatQuiet
	for _, r := range me.Repos {
		for p := range me.Free {
			if leader(live, routes, r, p) == me.Host && leader(live[1:], routes, r, p) != "" {
				heartbeat = heartbeatLeading
			}
		}
	}
	c.trackRoom(live, now)
	serving := c.publishes(me)
	write := serving && (changed || now.Sub(c.coord.lastWrite) >= heartbeat)
	remove := !serving && c.coord.published
	anyLive := len(live) > 1
	c.coord.mu.Unlock()

	switch {
	case write:
		b, _ := json.Marshal(me)
		if err = c.gh.SetVariable(ctx, repo, hostVar(me.Host), string(b)); err == nil {
			c.coord.mu.Lock()
			c.coord.me, c.coord.published, c.coord.lastWrite = me, true, now
			c.coord.mu.Unlock()
		}
	case remove:
		if err = c.gh.DeleteVariable(ctx, repo, hostVar(me.Host)); err == nil {
			c.coord.mu.Lock()
			c.coord.me, c.coord.published = Peer{}, false
			c.coord.mu.Unlock()
		}
	}
	if routesChanged && !me.Available {
		c.Rediscover() // it serves what is routed to it
	}
	if viewChanged || changed {
		c.forEachSupervisor(func(s *Supervisor) { s.capacityChanged() })
		c.statusChanged()
	}
	if anyLive {
		return readWithPeers, err
	}
	return readAlone, err
}

// samePeers: the leaders can't have changed (same Macs, live alike, same state).
func samePeers(a, b map[string]Peer, now time.Time) bool {
	if len(a) != len(b) {
		return false
	}
	for k, p := range a {
		q, ok := b[k]
		if !ok || (p.age(now) <= peerStale) != (q.age(now) <= peerStale) || !samePeer(p, q) {
			return false
		}
	}
	return true
}

// ------------------------------------------------------------------ commands

// availablePath keeps what `paddock available on|off` last said, so that a restart or
// an update keeps it.
func availablePath(cfg *Config) string { return filepath.Join(cfg.StateDir, "available") }

// availableNow: this Mac takes jobs, as its owner last said, or else by default
// (Config.Available: a desktop does, a laptop doesn't).
func availableNow(cfg *Config) bool {
	switch b, _ := os.ReadFile(availablePath(cfg)); strings.TrimSpace(string(b)) {
	case "on":
		return true
	case "off":
		return false
	}
	return cfg.Available
}

// setAvailable is the control socket's `available on|off`: this Mac takes jobs, or only
// those of the repositories routed to it (running jobs finish first). The pool hears of
// it on the tick it starts.
func (c *Controller) setAvailable(ctx context.Context, on bool) error {
	word := map[bool]string{true: "on", false: "off"}[on]
	if err := writeFile(availablePath(c.cfg), []byte(word+"\n"), 0o644); err != nil {
		return err
	}
	c.coord.mu.Lock()
	c.coord.available = on
	c.coord.mu.Unlock()
	c.Rediscover() // start, or stop, serving what isn't routed here
	c.statusChanged()
	if repo := c.controlRepo(); repo != "" {
		_, err := c.coordTick(ctx, repo, time.Now())
		return err
	}
	return nil
}

// setRoute is the control socket's `route REPO here|HOST|auto`, written with the App's
// own rights. It returns what will happen, in words.
func (c *Controller) setRoute(ctx context.Context, repoArg, target string) (string, error) {
	control := c.controlRepo()
	if control == "" {
		return "", errors.New("no repository served yet: routes need one")
	}
	name, ok := c.knownRepo(shortRepo(repoArg))
	if !ok {
		return "", fmt.Errorf("%s isn't a repository Paddock serves (paddock status lists them)", repoArg)
	}
	v, err := c.gh.Variable(ctx, control, routeVar(name))
	if err != nil {
		return "", err
	}
	var old Route
	if v != nil && json.Unmarshal([]byte(v.Value), &old) == nil && !strings.EqualFold(old.Repo, name) {
		return "", fmt.Errorf("%s and %s can't both have a route: their names differ only in punctuation", name, old.Repo)
	}
	var msg string
	switch target {
	case "auto":
		if err := c.gh.DeleteVariable(ctx, control, routeVar(name)); err != nil {
			return "", err
		}
		msg = name + "'s CI goes to the Mac that would finish it soonest."
	default:
		host := target
		if host == "here" {
			host = c.cfg.Host
		}
		if !nameRe.MatchString(host) {
			return "", fmt.Errorf("%q isn't a Mac's name: use here, auto, or a name from paddock status", target)
		}
		b, _ := json.Marshal(Route{Repo: name, Host: host})
		if err := c.gh.SetVariable(ctx, control, routeVar(name), string(b)); err != nil {
			return "", err
		}
		c.coord.mu.Lock()
		p, known := c.coord.peers[host]
		c.coord.mu.Unlock()
		switch {
		case host == c.cfg.Host:
			msg = name + "'s CI comes to this Mac first; the rest of the pool takes what doesn't fit."
		case known && p.age(time.Now()) <= peerStale:
			msg = name + "'s CI goes to " + host + " first; the rest of the pool takes what doesn't fit."
		default:
			msg = host + " isn't in the pool right now: " + name + "'s CI goes automatically until it is."
		}
	}
	_, err = c.coordTick(ctx, control, time.Now())
	return msg, err
}
