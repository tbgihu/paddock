package main

// The GitHub fallback: while no Mac of the pool can start a repository's jobs of a
// platform, and they have waited, its next jobs go to GitHub's own runners instead.
//
// A workflow chooses its runner per job with a repository variable that Paddock keeps:
//
//	runs-on: ${{ vars.PADDOCK_LINUX || 'paddock-linux' }}
//
// GitHub evaluates it when the job becomes ready to run, the latest moment anything can
// decide, and a job queued for one label never moves to another. Absent, the variable
// sends the jobs to the Macs; set to a GitHub-hosted label (config's github_runners),
// to GitHub. Paddock records what it set in PADDOCK_SENT, in the same repository: any
// other value is the owner's own, and left alone.
//
// One Mac per repository, its steward (the live Mac with the first name of those that
// serve it), writes the repository's variables, so they have one writer. Every Mac works
// the steward out from the pool's shared state (coord.go), the same way. While no live Mac
// serves the repository, a live one that is not available looks after it instead, without
// taking its jobs; and the last Mac of all, as it shuts down, sends the next jobs to GitHub
// (handOver). The steward:
//   - sends a platform's jobs to GitHub once no Mac has had room for it (slots, memory,
//     disk and the CPU rule) for overflowAfter, and a job has waited as long; and back to
//     the Macs once one has had room for returnAfter;
//   - watches the jobs it sent: one that GitHub failed without ever giving it a runner,
//     in a run where no reviewer rejected a deployment, was refused, for the account's
//     spending limit, budget or quota most likely (the API gives no reason). Paddock reads
//     no billing: it takes the refusal as the answer, sends everything back to the Macs
//     for refusedFor, and once the run ends, reruns the refused jobs alone, which then run
//     on the Macs. Meanwhile, with nowhere else for a job to go, every Mac starts the
//     first job of each platform whatever the load (cpuRoom);
//   - says so: a commit status on each run with jobs waiting, sent to GitHub, or rerun,
//     which it settles before it stops looking at the run.
//
// It reads a repository's runs only while it matters: no Mac has room (or serves it), jobs
// went to GitHub within the last watchAfter, a rerun is due, or a status is pending. Every
// read is conditional (a 304 costs no rate limit); a pool with room makes no request for
// any of this.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	fallbackEvery = 30 * time.Second // how often the steward looks, while it matters
	overflowAfter = 2 * time.Minute  // no Mac had room, and a job waited, this long: to GitHub
	returnAfter   = time.Minute      // a Mac had room this long: back to the Macs
	refusedFor    = 6 * time.Hour    // after GitHub refused a job, the Macs take every job
	watchAfter    = time.Hour        // runs are checked for refused jobs this long after
)

// fallbackPermissions are what the fallback needs of the App beyond the rest of Paddock:
// Actions (write) to rerun refused jobs, Commit statuses (write) to say why jobs wait.
var fallbackPermissions = []string{"actions", "statuses"}

func platformVar(platform string) string { return "PADDOCK_" + varSuffix(platform) }

// runsOn is what a workflow writes to run a job of platform on the Macs, or on GitHub's
// runners while the Macs are full.
func runsOn(cfg *Config, platform string) string {
	return "${{ vars." + platformVar(platform) + " || '" + cfg.Label(platform) + "' }}"
}

// noRoom is a repository's platform for which no live Mac has room: since when, and why.
type noRoom struct {
	since time.Time
	why   string
}

// steward is the Mac of macs (the live ones) that looks after repo's fallback: of those
// that serve it, or, where none does, of those not available that know it, the first by
// name.
func steward(macs []Peer, repo string) string {
	for _, may := range []func(Peer, string) bool{Peer.serves, Peer.knows} {
		s := ""
		for _, m := range macs {
			if may(m, repo) && (s == "" || m.Host < s) {
				s = m.Host
			}
		}
		if s != "" {
			return s
		}
	}
	return ""
}

// platformsOf are the platforms some Mac of macs runs for repo.
func platformsOf(macs []Peer, repo string) []string {
	var ps []string
	for _, m := range macs {
		if m.serves(repo) {
			for p := range m.Free {
				if !slices.Contains(ps, p) {
					ps = append(ps, p)
				}
			}
		}
	}
	sort.Strings(ps)
	return ps
}

// platformsFor are the platforms whose jobs of repo a steward looks after: those a live Mac
// runs, those one ran since this Mac's start (its only Mac may be gone), and, while no Mac
// serves repo, those this Mac is set up for; c.coord.mu held.
func (c *Controller) platformsFor(live []Peer, repo string) []string {
	ps := platformsOf(live, repo)
	names := append(c.cfg.PlatformNames(), sortedKeys(c.cfg.GitHubRunners)...)
	for _, p := range names {
		_, mine := c.cfg.Platforms[p]
		unserved := !slices.ContainsFunc(live, func(m Peer) bool { return m.serves(repo) })
		if !slices.Contains(ps, p) && (c.coord.ran[repo+"/"+p] || (mine && unserved)) {
			ps = append(ps, p)
		}
	}
	sort.Strings(ps)
	return ps
}

// whyNoRoom says, Mac by Mac, why none of macs can start a job of repo on platform.
func whyNoRoom(macs []Peer, repo, platform string) string {
	var why []string
	for _, m := range macs {
		_, runs := m.Free[platform]
		switch {
		case m.serves(repo) && runs:
			switch m.Why[platform] {
			case "cpu":
				if m.Busy >= 10 {
					why = append(why, fmt.Sprintf("%s busy (other work uses %d%% of its CPU)", m.Host, m.Busy))
				} else {
					why = append(why, m.Host+" busy (its jobs use its CPU)")
				}
			case "disk":
				why = append(why, m.Host+" low on disk")
			case "other macOS VMs":
				why = append(why, m.Host+" runs other macOS VMs")
			case "paused":
				why = append(why, m.Host+" updating")
			case "offline":
				why = append(why, m.Host+"'s VMs can't reach GitHub")
			case "failing":
				why = append(why, m.Host+"'s VMs fail to start")
			default:
				why = append(why, m.Host+" full")
			}
		case !m.Available && !m.serves(repo):
			why = append(why, m.Host+" not available")
		}
	}
	if len(why) == 0 {
		return "no Mac runs " + platformTitle(platform) + " jobs now"
	}
	sort.Strings(why)
	return strings.Join(why, ", ")
}

// trackRoom notes, for each repository this Mac serves or knows (Peer.Knows), the platforms
// no live Mac has room for; c.coord.mu held. live[0] is this Mac.
func (c *Controller) trackRoom(live []Peer, now time.Time) {
	if c.coord.ran == nil {
		c.coord.ran = map[string]bool{}
	}
	full := map[string]noRoom{}
	for _, repo := range slices.Concat(live[0].Repos, live[0].Knows) {
		for _, p := range platformsOf(live, repo) {
			c.coord.ran[repo+"/"+p] = true
		}
		for _, p := range c.platformsFor(live, repo) {
			if leader(live, nil, repo, p) != "" {
				continue // some Mac has room
			}
			k := repo + "/" + p
			nr := noRoom{since: now, why: whyNoRoom(live, repo, p)}
			if old, ok := c.coord.full[k]; ok {
				nr.since = old.since
			}
			full[k] = nr
			if c.coord.lastFull == nil {
				c.coord.lastFull = map[string]noRoom{}
			}
			c.coord.lastFull[k] = noRoom{since: now, why: nr.why}
		}
	}
	c.coord.full = full
}

// githubTakes: jobs of platform may go to GitHub's runners now. Not without a label for
// them, nor before the App is known to have the permissions to rerun what GitHub refuses,
// nor for refusedFor after GitHub refused a job, as any Mac of the pool saw it.
func (c *Controller) githubTakes(platform string) bool {
	if c.cfg.GitHubRunners[platform] == "" {
		return false
	}
	c.coord.mu.Lock()
	defer c.coord.mu.Unlock()
	return c.coord.checked && len(c.coord.missing) == 0 && time.Since(c.refusedLocked()) > refusedFor
}

// refusedLocked is when GitHub last refused a job, as any Mac says; c.coord.mu held.
func (c *Controller) refusedLocked() time.Time {
	t := c.coord.refused
	for _, p := range c.coord.peers {
		if r := time.Unix(p.Refused, 0); p.Refused > 0 && r.After(t) {
			t = r
		}
	}
	return t
}

// sentVar records, in each repository, which of its PADDOCK_ platform variables Paddock
// wrote, and with what: {"macos":"macos-26"}. Only those are Paddock's to change or delete,
// whatever github_runners says today; any other value is the owner's own.
const sentVar = "PADDOCK_SENT"

func sentRecord(vars []variable) map[string]string {
	rec := map[string]string{}
	for _, v := range vars {
		if v.Name == sentVar {
			_ = json.Unmarshal([]byte(v.Value), &rec)
		}
	}
	return rec
}

// setSentRecord writes a repository's record, or deletes it once it is empty.
func (c *Controller) setSentRecord(ctx context.Context, repo string, rec map[string]string) error {
	if len(rec) == 0 {
		return c.gh.DeleteVariable(ctx, repo, sentVar)
	}
	b, _ := json.Marshal(rec)
	return c.gh.SetVariable(ctx, repo, sentVar, string(b))
}

// fallback is the steward's own memory; only the fallback loop uses it.
type fallback struct {
	read    map[string]bool       // repository -> its variables read since this Mac became its steward
	room    map[string]time.Time  // "repo/platform" -> since when some Mac has had room
	sent    map[string]window     // "repo/platform" -> when its jobs last went to GitHub
	refused map[int64]int64       // job GitHub refused -> its run: rerun once the run ends
	runs    map[int64]*watchedRun // the runs looked at, by ID
	warned  map[string]bool       // what has been logged once
}

// watchedRun is a run the steward looks at: its repository, the run as last read, the
// commit status last set for it ("state description"), and how many of its refused jobs
// were rerun.
type watchedRun struct {
	repo   string
	run    WorkflowRun
	status string
	rerun  int
}

// window is a stretch of time; to is zero while it lasts.
type window struct{ from, to time.Time }

// covers: t falls within w, or within a minute after it (a job made ready as the variable
// changed may still have read the old value).
func (w window) covers(t time.Time) bool {
	return !w.from.IsZero() && !t.Before(w.from) && (w.to.IsZero() || !t.After(w.to.Add(time.Minute)))
}

func newFallback() *fallback {
	return &fallback{read: map[string]bool{}, room: map[string]time.Time{}, sent: map[string]window{},
		refused: map[int64]int64{}, runs: map[int64]*watchedRun{}, warned: map[string]bool{}}
}

func (c *Controller) fallbackLoop(ctx context.Context) {
	fb := newFallback()
	t := time.NewTicker(fallbackEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		c.fallbackTick(ctx, fb, time.Now())
	}
}

// servedRepos are the repositories (owner/name) this Mac takes new jobs for.
func (c *Controller) servedRepos() []string {
	var repos []string
	c.forEachSupervisor(func(s *Supervisor) {
		if !s.draining.Load() && !slices.Contains(repos, s.repo) {
			repos = append(repos, s.repo)
		}
	})
	sort.Strings(repos)
	return repos
}

// tendedRepos are the repositories (owner/name) this Mac may be the steward of: those it
// serves, and those it only knows, as me says.
func (c *Controller) tendedRepos(me Peer) []string {
	repos := c.servedRepos()
	for _, r := range me.Knows {
		if name, ok := c.knownRepo(r); ok {
			repos = append(repos, c.cfg.Owner+"/"+name)
		}
	}
	return repos
}

// handOverWait bounds handOver: the Mac is shutting down, and launchd gives the service
// ExitTimeOut (daemons) for this and for its VMs.
const handOverWait = 15 * time.Second

// handOver: this Mac's service stops, for good as far as it can tell (the Mac shuts down or
// restarts, or its owner stopped the service). For each repository no other live Mac would
// look after, the next jobs go to GitHub's runners at once: no one is left to send them
// there later. Back again, the Mac takes them back as after any other time without room.
// An update or a repair pauses the service first, and is soon back: then nothing is sent.
func (c *Controller) handOver() {
	if c.paused.Load() > 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), handOverWait)
	defer cancel()
	now := time.Now()
	me := c.localState(now)
	var repos []string
	platforms := map[string][]string{}
	tended := c.tendedRepos(me)
	c.coord.mu.Lock()
	live := c.livePeers(me, now)
	for _, r := range tended {
		if steward(live[1:], shortRepo(r)) == "" {
			repos = append(repos, r)
			platforms[r] = c.platformsFor(live, shortRepo(r))
		}
	}
	c.coord.mu.Unlock()
	c.mu.Lock() // the ones pushed to last come first, should the time run out
	pushed := func(r string) string { return c.workflows[r].pushedAt }
	sort.SliceStable(repos, func(i, j int) bool { return pushed(repos[i]) > pushed(repos[j]) })
	c.mu.Unlock()
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for _, repo := range repos {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			vars, err := c.gh.Variables(ctx, repo)
			if err == nil {
				err = c.sendToGitHub(ctx, repo, vars, sentRecord(vars), platforms[repo]...)
			}
			if err != nil {
				c.log.Warn("this Mac stops, and new jobs could not be sent to GitHub's runners: they wait for a Mac",
					"repo", shortRepo(repo), "err", err)
			}
		}()
	}
	wg.Wait()
}

// sendToGitHub sends the next jobs of repo on platforms to GitHub's runners: all but a
// platform GitHub takes no jobs of (githubTakes) and one whose variable is set already,
// by Paddock or by the owner. rec is repo's record as read with vars, and is kept.
func (c *Controller) sendToGitHub(ctx context.Context, repo string, vars []variable, rec map[string]string, platforms ...string) error {
	var send []string
	for _, p := range platforms {
		if c.githubTakes(p) && !slices.ContainsFunc(vars, func(v variable) bool { return v.Name == platformVar(p) }) {
			rec[p] = c.cfg.GitHubRunners[p]
			send = append(send, p)
		}
	}
	if len(send) == 0 {
		return nil
	}
	// Recorded first: a variable Paddock set is never taken for the owner's.
	if err := c.setSentRecord(ctx, repo, rec); err != nil {
		return err
	}
	for _, p := range send {
		if err := c.gh.SetVariable(ctx, repo, platformVar(p), rec[p]); err != nil {
			return err
		}
		c.log.Info("new jobs go to GitHub's runners", "repo", shortRepo(repo), "platform", p, "runner", rec[p])
	}
	return nil
}

// fallbackTick looks after the repositories this Mac is the steward of.
func (c *Controller) fallbackTick(ctx context.Context, fb *fallback, now time.Time) {
	me := c.localState(now)
	repos := c.tendedRepos(me)
	platformsOfRepo := map[string][]string{}
	c.coord.mu.Lock()
	live := c.livePeers(me, now)
	for _, r := range repos {
		platformsOfRepo[r] = c.platformsFor(live, shortRepo(r))
	}
	full := maps.Clone(c.coord.full)
	sentBefore := slices.Clone(c.coord.overflow)
	for _, p := range c.coord.peers { // a steward that went away may have left jobs on GitHub
		sentBefore = append(sentBefore, p.Overflow...)
	}
	c.coord.mu.Unlock()

	waiting, sent := map[string]int{}, []string{}
	for _, repo := range repos {
		short := shortRepo(repo)
		if steward(live, short) != me.Host {
			delete(fb.read, repo)
			continue
		}
		platforms := platformsOfRepo[repo]
		need := !fb.read[repo]
		for _, w := range fb.runs { // a refused job to rerun, or a status to settle
			need = need || (w.repo == repo && (strings.HasPrefix(w.status, "pending ") || fb.dueIn(w.run.ID) > 0))
		}
		for _, p := range platforms {
			k := short + "/" + p
			_, none := full[k]
			need = need || none || slices.Contains(sentBefore, k) || now.Sub(fb.sent[k].to) < watchAfter
		}
		if !need {
			continue
		}
		if err := c.fallbackRepo(ctx, fb, repo, platforms, full, now, waiting, &sent); err != nil && ctx.Err() == nil {
			c.fallbackError(fb, "fallback: "+short, err)
			for _, k := range sentBefore { // unchanged, as far as anyone knows
				if strings.HasPrefix(k, short+"/") && !slices.Contains(sent, k) {
					sent = append(sent, k)
				}
			}
		}
	}
	sort.Strings(sent)
	if len(waiting) == 0 {
		waiting = nil
	}
	if len(sent) == 0 {
		sent = nil
	}
	c.coord.mu.Lock()
	changed := !maps.Equal(waiting, c.coord.waiting) || !slices.Equal(sent, c.coord.overflow)
	c.coord.waiting, c.coord.overflow = waiting, sent
	c.coord.mu.Unlock()
	if changed {
		c.coordChanged()
		c.statusChanged()
	}
}

// dueIn is how many refused jobs of run wait to rerun.
func (fb *fallback) dueIn(run int64) int {
	n := 0
	for _, r := range fb.refused {
		if r == run {
			n++
		}
	}
	return n
}

// fallbackError logs err once until it changes: a missing permission must not fill the log.
func (c *Controller) fallbackError(fb *fallback, what string, err error) {
	if k := what + err.Error(); !fb.warned[k] {
		fb.warned[k] = true
		c.log.Warn(what, "err", err)
	}
}

// refusedJob: GitHub failed the job without ever giving it a runner.
func refusedJob(j Job) bool {
	return j.Status == "completed" && j.Conclusion == "failure" && j.RunnerID == 0 && len(j.Steps) == 0
}

// fallbackRepo is fallbackTick for one repository.
func (c *Controller) fallbackRepo(ctx context.Context, fb *fallback, repo string, platforms []string,
	full map[string]noRoom, now time.Time, waiting map[string]int, sent *[]string) error {
	short := shortRepo(repo)
	vars, err := c.gh.Variables(ctx, repo)
	if err != nil {
		return err
	}
	fb.read[repo] = true

	// Where each platform's jobs go now, as far as Paddock set it.
	rec := sentRecord(vars)
	to := map[string]string{} // platform -> the GitHub label Paddock sent its jobs to
	for p, l := range rec {
		if i := slices.IndexFunc(vars, func(v variable) bool { return v.Name == platformVar(p) }); i >= 0 && vars[i].Value == l {
			to[p] = l
			if k := short + "/" + p; fb.sent[k].from.IsZero() || !fb.sent[k].to.IsZero() { // set by another steward
				fb.sent[k] = window{from: vars[i].UpdatedAt}
			}
		}
	}
	if len(to) < len(rec) { // the owner changed or deleted a variable: no longer Paddock's
		if err := c.setSentRecord(ctx, repo, to); err != nil {
			return err
		}
		rec = maps.Clone(to)
	}
	for p := range to { // sent by another steward, for a platform no Mac has run since this one's start
		if !slices.Contains(platforms, p) {
			platforms = append(platforms, p)
			full[short+"/"+p] = noRoom{since: now, why: "no Mac runs " + platformTitle(p) + " jobs now"}
		}
	}
	recent := len(to) > 0 // jobs went to GitHub within watchAfter
	for _, p := range platforms {
		recent = recent || now.Sub(fb.sent[short+"/"+p].to) < watchAfter
	}

	// The runs that matter: active ones; lately failed ones while jobs went to GitHub;
	// those with refused jobs to rerun or a pending status to settle.
	runs, err := c.gh.Runs(ctx, repo)
	if err != nil {
		return err
	}
	byRun := map[int64][]Job{}
	for _, r := range runs {
		w := fb.runs[r.ID]
		pending := w != nil && strings.HasPrefix(w.status, "pending ")
		failed := r.Conclusion == "failure" && now.Sub(r.UpdatedAt) < watchAfter
		if r.Status == "completed" && !pending && fb.dueIn(r.ID) == 0 && !(recent && failed) {
			continue
		}
		js, err := c.gh.Jobs(ctx, repo, r.ID)
		if err != nil {
			return err
		}
		if w == nil {
			w = &watchedRun{repo: repo}
			// A run this process has not seen may carry a pending status that the previous
			// steward set (a restart, or another Mac took over): adopt it, so it is settled.
			switch st, err := c.gh.CommitStatus(ctx, repo, r.HeadSHA, statusContext(r)); {
			case err == nil && st != nil && st.State == "pending":
				w.status = "pending " + st.Description
			case err == nil:
			case isForbidden(err):
				c.fallbackError(fb, "commit status: the App lacks Commit statuses (read)", err)
			default:
				return err // not remembered, so the next tick asks again
			}
			fb.runs[r.ID] = w
		}
		w.run, byRun[r.ID] = r, js
	}
	for id, w := range fb.runs { // runs no longer looked at: settle their status, then forget them
		if _, ok := byRun[id]; w.repo != repo || ok {
			continue
		}
		if strings.HasPrefix(w.status, "pending ") {
			if err := c.setStatus(ctx, fb, w, "success", "No job waits for a Mac now"); err != nil {
				return err
			}
		}
		c.gh.Forget(runPath(repo, id))
		delete(fb.runs, id)
		for j, r := range fb.refused {
			if r == id {
				delete(fb.refused, j)
			}
		}
	}

	// Jobs sent to GitHub, those it refused, and those waiting for a Mac.
	hosted := func(j Job, p string) bool {
		return fb.sent[short+"/"+p].covers(j.CreatedAt) && slices.ContainsFunc(j.Labels, func(l string) bool {
			return l != "" && (l == c.cfg.GitHubRunners[p] || l == rec[p])
		})
	}
	sentIn, waitingIn := map[int64]int{}, map[int64]int{}
	why := map[int64]string{}
	oldest := map[string]time.Time{} // platform -> when its longest-waiting job was queued
	for run, js := range byRun {
		var refused []Job
		for _, j := range js {
			for _, p := range platforms {
				k := short + "/" + p
				switch {
				case hosted(j, p):
					sentIn[run]++
					if _, known := fb.refused[j.ID]; refusedJob(j) && !known {
						refused = append(refused, j)
					}
				case slices.Contains(j.Labels, c.cfg.Label(p)) && j.Status == "queued":
					if nr, none := full[k]; none {
						waiting[k]++
						waitingIn[run]++
						why[run] = nr.why
					}
					if o := oldest[p]; o.IsZero() || j.CreatedAt.Before(o) {
						oldest[p] = j.CreatedAt
					}
				}
			}
		}
		if len(refused) == 0 {
			continue
		}
		// A deployment a reviewer rejected fails without a runner as well: not GitHub's refusal.
		if rejected, err := c.gh.Rejected(ctx, repo, run); err != nil || rejected {
			if err != nil {
				return err
			}
			continue
		}
		for _, j := range refused {
			fb.refused[j.ID] = run
		}
		c.coord.mu.Lock()
		c.coord.refused = now
		c.coord.mu.Unlock()
		c.log.Warn("GitHub refused jobs sent to its runners (a spending limit, budget or quota, most likely): "+
			"every job goes to the Macs for a while, and these run again on them", "repo", short, "run", fb.runs[run].run.HTMLURL,
			"jobs", len(refused), "for", refusedFor)
		c.forEachSupervisor(func(s *Supervisor) { s.capacityChanged() }) // the CPU rule eases
	}

	// Where each platform's next jobs go.
	for _, p := range platforms {
		k := short + "/" + p
		_, none := full[k]
		if none {
			delete(fb.room, k)
		} else if fb.room[k].IsZero() {
			fb.room[k] = now
		}
		_, isSent := to[p]
		switch {
		case isSent && (!c.githubTakes(p) || (!none && now.Sub(fb.room[k]) >= returnAfter)):
			if err := c.gh.DeleteVariable(ctx, repo, platformVar(p)); err != nil {
				return err
			}
			delete(rec, p)
			if err := c.setSentRecord(ctx, repo, rec); err != nil {
				return err
			}
			delete(to, p)
			fb.sent[k] = window{from: fb.sent[k].from, to: now}
			c.log.Info("jobs go to the Macs again", "repo", short, "platform", p)
		case !isSent && none && c.githubTakes(p) && now.Sub(full[k].since) >= overflowAfter &&
			!oldest[p].IsZero() && now.Sub(oldest[p]) >= overflowAfter && !slices.ContainsFunc(vars, func(v variable) bool {
			return v.Name == platformVar(p) // the owner's own
		}):
			c.log.Info("no Mac has had room for minutes", "repo", short, "platform", p, "why", full[k].why)
			if err := c.sendToGitHub(ctx, repo, vars, rec, p); err != nil {
				return err
			}
			to[p] = rec[p]
			fb.sent[k] = window{from: now}
		}
	}
	for p := range to {
		*sent = append(*sent, short+"/"+p)
	}

	// Once a run has ended, the jobs GitHub refused run again, alone: their runs-on reads
	// the variables as they are now, which send them to the Macs. All at once when they
	// are the run's only failures; otherwise one at a time, a run taking one rerun at once.
	for run, js := range byRun {
		w := fb.runs[run]
		if w.run.Status != "completed" || fb.dueIn(run) == 0 {
			continue
		}
		var due []int64
		others := false
		for _, j := range js {
			if _, ok := fb.refused[j.ID]; ok {
				due = append(due, j.ID)
			} else if j.Conclusion == "failure" {
				others = true
			}
		}
		if len(due) == 0 { // rerun since, by someone
			for j, r := range fb.refused {
				if r == run {
					delete(fb.refused, j)
				}
			}
			continue
		}
		err := error(nil)
		if others {
			due = due[:1]
			err = c.gh.RerunJob(ctx, repo, due[0])
		} else {
			err = c.gh.RerunFailed(ctx, repo, run)
		}
		if err != nil {
			c.fallbackError(fb, "rerun "+w.run.HTMLURL, err)
			continue
		}
		for _, j := range due {
			delete(fb.refused, j)
		}
		w.rerun += len(due)
		c.log.Info("rerunning on the Macs the jobs GitHub refused", "repo", short, "run", w.run.HTMLURL, "jobs", len(due))
	}

	// Each run says what became of its jobs.
	for run := range byRun {
		w := fb.runs[run]
		state, desc := "", ""
		switch due := fb.dueIn(run); {
		case due > 0:
			state, desc = "pending", fmt.Sprintf("GitHub refused %s (a spending limit or quota?): rerun on the Macs once this run ends", count(due, "job", "jobs"))
		case waitingIn[run] > 0:
			state, desc = "pending", fmt.Sprintf("%s waiting for a Mac: %s", count(waitingIn[run], "job", "jobs"), why[run])
		case w.rerun > 0:
			state, desc = "success", fmt.Sprintf("GitHub refused %s: rerun on the Macs", count(w.rerun, "job", "jobs"))
		case sentIn[run] > 0:
			state, desc = "success", fmt.Sprintf("%s sent to GitHub's runners: no Mac had room", count(sentIn[run], "job", "jobs"))
		case strings.HasPrefix(w.status, "pending "):
			state, desc = "success", "No job waits for a Mac now"
		default:
			continue
		}
		if err := c.setStatus(ctx, fb, w, state, desc); err != nil {
			return err
		}
	}
	return nil
}

// setStatus sets a run's commit status, unless it says that already.
func (c *Controller) setStatus(ctx context.Context, fb *fallback, w *watchedRun, state, desc string) error {
	if w.status == state+" "+desc {
		return nil
	}
	err := c.gh.SetCommitStatus(ctx, w.repo, w.run.HeadSHA, state, statusContext(w.run), desc, w.run.HTMLURL)
	switch {
	case isForbidden(err):
		c.fallbackError(fb, "commit status: the App lacks Commit statuses (write)", err)
		return nil
	case err != nil:
		return err
	}
	w.status = state + " " + desc
	return nil
}

// statusContext names the commit status Paddock sets for a run.
func statusContext(r WorkflowRun) string { return "paddock (" + r.Name + ")" }

func isForbidden(err error) bool {
	var h *HTTPError
	return errors.As(err, &h) && h.Status == http.StatusForbidden
}

// count is n of a thing, in words: "1 job", "2 jobs".
func count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// ------------------------------------------------------------------ the App's permissions

// PermissionsCheck is what the fallback's permissions lack: on the App itself (its owner
// adds them in its settings) and on its installation (accepted there).
type PermissionsCheck struct {
	App          []string `json:"app,omitempty"`
	Installation []string `json:"installation,omitempty"`
	AppURL       string   `json:"app_url"`
	InstallURL   string   `json:"installation_url"`
}

// checkPermissions asks GitHub what the App has been granted. Until the installation
// has the fallback's permissions, no job goes to GitHub: one it refused couldn't rerun.
func (c *Controller) checkPermissions(ctx context.Context) (*PermissionsCheck, error) {
	g, err := c.gh.Grants(ctx)
	if err != nil {
		return nil, err
	}
	pc := &PermissionsCheck{AppURL: g.AppURL, InstallURL: g.InstallURL}
	for _, p := range fallbackPermissions {
		if g.App[p] != "write" {
			pc.App = append(pc.App, p)
		}
		if g.Installation[p] != "write" {
			pc.Installation = append(pc.Installation, p)
		}
	}
	c.coord.mu.Lock()
	changed := !c.coord.checked || !slices.Equal(c.coord.missing, pc.Installation)
	c.coord.missing, c.coord.checked = pc.Installation, true
	c.coord.mu.Unlock()
	if changed {
		if len(pc.Installation) > 0 {
			c.log.Warn("no job goes to GitHub's runners: the App lacks permissions; `paddock setup` says how to grant them",
				"missing", strings.Join(pc.Installation, ", "))
		}
		c.forEachSupervisor(func(s *Supervisor) { s.capacityChanged() })
		c.statusChanged()
	}
	return pc, nil
}

// waitedFor says why a job of repo on platform, queued at since, waited: what kept every
// Mac from it, if the pool had no room for it after it was queued.
func (c *Controller) waitedFor(repo, platform string, since time.Time) string {
	c.coord.mu.Lock()
	defer c.coord.mu.Unlock()
	if nr, ok := c.coord.lastFull[shortRepo(repo)+"/"+platform]; ok && nr.since.After(since) {
		return nr.why
	}
	return ""
}
