package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/actions/scaleset"
)

// Session is the part of the scale set message session the supervisor uses.
type Session interface {
	GetMessage(ctx context.Context, lastMessageID, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error)
	DeleteMessage(ctx context.Context, messageID int) error
	AcquireJobs(ctx context.Context, requestIDs []int64) ([]int64, error)
	Session() scaleset.RunnerScaleSetSession
	Close(ctx context.Context) error
}

// ScaleSetAPI is the part of scaleset.Client the supervisor uses.
type ScaleSetAPI interface {
	GetRunnerScaleSet(ctx context.Context, runnerGroupID int, name string) (*scaleset.RunnerScaleSet, error)
	CreateRunnerScaleSet(ctx context.Context, s *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error)
	UpdateRunnerScaleSet(ctx context.Context, id int, s *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error)
	DeleteRunnerScaleSet(ctx context.Context, id int) error
	GenerateJitRunnerConfig(ctx context.Context, s *scaleset.RunnerScaleSetJitRunnerSetting, setID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
	RemoveRunner(ctx context.Context, runnerID int64) error
}

// Supervisor keeps one runner scale set (one repository × one platform, pool or pin)
// served: it holds the scale set's long-poll session, and boots a throwaway VM per job.
type Supervisor struct {
	c        *Controller
	repo     string // owner/name
	platform string
	name     string // this machine's scale set, e.g. studio-linux, or studio-linux-pin
	label    string // its one label: the pool's, e.g. paddock-linux, or this Mac's, studio-linux
	pin      bool   // the pin set: it takes the jobs pinned to this Mac, leader or not
	api      ScaleSetAPI
	open     func(ctx context.Context, setID int) (Session, error)
	newVM    func(platform, name string, log *os.File) (VM, error)
	adopted  []*jobVM // the jobs it starts with (resume)
	log      *slog.Logger

	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	draining  atomic.Bool // no new jobs; removed once idle
	connected atomic.Bool // it holds a session

	mu         sync.Mutex
	setID      int
	desired    int
	runners    map[string]*Runner
	unreported map[string]*JobMetric // jobs whose VM is gone and whose result has not come
	advertised int                   // capacity the in-flight poll told GitHub
	repoll     chan struct{}         // capacity changed: re-poll now, not in ~50 s
	queued     []queuedJob           // jobs taken and not yet given a VM, oldest first
	offered    int                   // jobs GitHub offers this scale set and has not assigned
	offeredAt  time.Time             // since when there are any
}

// queuedJob is when a job was queued on GitHub, and when it came to this Mac.
type queuedJob struct {
	id           int64 // GitHub's request for a runner
	queued, came time.Time
}

type Runner struct {
	Name     string    `json:"name"`
	State    string    `json:"state"` // booting, idle, busy, finishing
	Since    time.Time `json:"since"`
	Job      string    `json:"job,omitempty"`
	id       int
	ranJob   bool // took its job (JobStarted)
	jobStart time.Time
	result   string
	cancel   context.CancelFunc
	started  chan struct{} // closed on JobStarted
	online   chan struct{} // closed as its runner's process starts in the VM (VM.Run's launched)
	launched time.Time     // when online closed
	queued   queuedJob     // the job this runner was started for, as far as it is known
}

func (s *Supervisor) Start(parent context.Context) {
	s.ctx, s.cancel = context.WithCancel(parent)
	s.done = make(chan struct{})
	s.runners = map[string]*Runner{}
	s.unreported = map[string]*JobMetric{}
	s.repoll = make(chan struct{}, 1)
	for _, v := range s.adopted {
		s.adopt(v)
	}
	go func() {
		defer close(s.done)
		s.loop()
	}()
}

// Stop ends the session and tears down this scale set's VMs. With remove, the
// scale set itself is deleted from GitHub too.
func (s *Supervisor) Stop(remove bool) {
	s.cancel()
	<-s.done
	if id := s.scaleSetID(); remove && id != 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.api.DeleteRunnerScaleSet(ctx, id); err != nil {
			s.log.Warn("delete scale set", "err", err)
		} else {
			s.log.Info("scale set deleted")
		}
	}
}

func (s *Supervisor) scaleSetID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setID
}

func (s *Supervisor) loop() {
	wake := s.c.pool.Subscribe()
	defer s.c.pool.Unsubscribe(wake)
	go func() {
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-wake:
				s.reconcile()
			}
		}
	}()
	backoff := sessionRetry
	for s.ctx.Err() == nil {
		held, err := s.serve()
		if s.ctx.Err() != nil {
			break
		}
		if held >= sessionHeld {
			backoff = sessionRetry // it worked a good while: this is a new trouble
		}
		s.log.Warn("session ended, retrying", "err", err, "in", backoff)
		select {
		case <-s.ctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 2*time.Minute)
	}
	s.drain()
}

// sessionRetry is the first wait before a scale set's session is opened again, doubling
// with each that fails, up to 2 minutes; sessionHeld, how long a session must have held
// for the next trouble to start again from sessionRetry. Variables: tests shorten them.
var sessionRetry, sessionHeld = time.Second, 5 * time.Minute

// errNoQueue: GitHub answered for a session without its message queue, as it has in an
// outage. actions/scaleset keeps such a session, and polling it fails with an empty URL.
var errNoQueue = errors.New("GitHub returned a session without its message queue (a GitHub outage); trying again")

// queueOK: sess has the message queue that polling needs.
func queueOK(sess Session) bool {
	q := sess.Session()
	return q.MessageQueueURL != "" && q.MessageQueueAccessToken != ""
}

// serve holds one session of the scale set until it ends; held is how long it worked,
// from its opening (0 if it never did).
func (s *Supervisor) serve() (held time.Duration, err error) {
	if err := s.ensureScaleSet(); err != nil {
		return 0, err
	}
	setID := s.scaleSetID()
	sess, err := s.open(s.ctx, setID)
	if err != nil {
		// A session left by a crashed controller blocks a new one until it expires.
		return 0, fmt.Errorf("open session: %w", err)
	}
	defer sess.Close(context.WithoutCancel(s.ctx))
	if !queueOK(sess) {
		return 0, errNoQueue
	}
	opened := time.Now()
	defer func() { held = time.Since(opened) }()
	s.log.Info("listening", "scale_set", setID)
	s.connected.Store(true)
	s.c.statusChanged()
	defer s.connected.Store(false)
	sc := &scaler{s: s, sess: sess}
	if st := sess.Session().Statistics; st != nil {
		if st.TotalAvailableJobs > 0 {
			// Offers made to a session that is gone (a crash) don't come again by
			// themselves, and GitHub's client has no call that lists them.
			s.log.Warn("GitHub offered jobs to this scale set before this session; they may wait until another is queued",
				"offered", st.TotalAvailableJobs, "assigned", st.TotalAssignedJobs)
		}
		if err := sc.Scale(s.ctx, &scaleset.RunnerScaleSetMessage{MessageID: -1, Statistics: st}); err != nil {
			return 0, err
		}
	}
	return 0, s.poll(sess, sc)
}

// poll is the long-poll loop. Unlike a plain loop it re-polls as soon as this
// machine's capacity changes (a VM finished, another machine of the pool filled
// up), so GitHub learns of a free slot at once rather than when the ~50 s poll
// ends. Abandoning a poll is safe: an undelivered message stays queued, and one
// delivered but not yet deleted is redelivered (Scale is idempotent).
func (s *Supervisor) poll(sess Session, sc *scaler) error {
	last := 0
	for s.ctx.Err() == nil {
		if !queueOK(sess) { // a refresh can leave the session without its queue too
			return errNoQueue
		}
		capacity := s.capacity()
		s.mu.Lock()
		s.advertised = capacity
		s.mu.Unlock()
		pollCtx, cancel := context.WithCancel(s.ctx)
		stop := make(chan struct{})
		go func() {
			select {
			case <-s.repoll:
				cancel()
			case <-stop:
			}
		}()
		msg, err := sess.GetMessage(pollCtx, last, capacity)
		close(stop)
		cancel()
		switch {
		case s.ctx.Err() != nil:
			return nil
		case err != nil && errors.Is(err, context.Canceled):
			continue // re-poll with the new capacity (a message that did arrive is never dropped)
		case err != nil:
			return fmt.Errorf("get message: %w", err)
		}
		if err := sc.Scale(s.ctx, msg); err != nil {
			return fmt.Errorf("scale: %w", err)
		}
		if msg != nil {
			last = msg.MessageID
			if err := sess.DeleteMessage(context.WithoutCancel(s.ctx), msg.MessageID); err != nil {
				return fmt.Errorf("delete message %d: %w", msg.MessageID, err)
			}
		}
	}
	return nil
}

func (s *Supervisor) ensureScaleSet() error {
	want := &scaleset.RunnerScaleSet{
		Name:          s.name,
		RunnerGroupID: 1, // a repository's only runner group
		// Every machine of a pool registers its own scale set with the pool's label;
		// GitHub spreads jobs across those with capacity (verified live: with equal
		// room it splits evenly, and a set reporting no room gets none). A scale set
		// given labels is matched by those alone, not by its name (verified live: a
		// job for studio-linux waited while studio's set named so had room), so the
		// jobs pinned to this Mac have a pin set of their own, labeled studio-linux.
		Labels: []scaleset.Label{{Name: s.label}},
		// The runner package is kept current by `maintain`; an ephemeral runner
		// must not spend its one job updating itself.
		RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
	}
	got, err := s.api.GetRunnerScaleSet(s.ctx, 1, s.name)
	if err != nil {
		return fmt.Errorf("get scale set: %w", err)
	}
	switch {
	case got == nil:
		got, err = s.api.CreateRunnerScaleSet(s.ctx, want)
		if err == nil {
			s.log.Info("scale set created", "id", got.ID)
		}
	case len(got.Labels) != 1 || got.Labels[0].Name != s.label || !got.RunnerSetting.DisableUpdate:
		got, err = s.api.UpdateRunnerScaleSet(s.ctx, got.ID, want)
	}
	if err != nil {
		return fmt.Errorf("create/update scale set: %w", err)
	}
	s.mu.Lock()
	s.setID = got.ID
	s.mu.Unlock()
	return nil
}

// capacity: what GitHub may assign to this scale set right now. Keeping it exact
// means GitHub never hands this machine a job it cannot start, so jobs it cannot
// take yet simply wait in GitHub's queue, or go to another machine of the pool. That is
// the jobs it runs and the room it has (Controller.room), none while it is low on disk. A
// platform whose VMs here could not reach GitHub lately has no room, even if no other
// Mac has, and one whose VMs have not reached GitHub since has room for one job at a
// time (netFree): GitHub takes back a job assigned here only after some 10 minutes, so a Mac that can't run it must
// take as few as it can.
// While another Mac of the pool leads for this repository and platform (coord.go: it
// would finish the job sooner, or the repository is routed there) and
// has room, this one's pool set takes nothing new. Its pin set has room all the same:
// the jobs pinned to this Mac match no other Mac's scale set, so no one else takes them.
func (s *Supervisor) capacity() int {
	s.mu.Lock()
	n := s.active()
	s.mu.Unlock()
	if s.draining.Load() || (!s.pin && !s.c.leads(s.repo, s.platform)) {
		return n
	}
	free, _ := s.c.room(s.platform)
	return n + free
}

func (s *Supervisor) busy() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.runners {
		if r.State == "busy" || r.State == "finishing" {
			n++
		}
	}
	return n
}

// capacityChanged makes the poll loop tell GitHub the new capacity right away, and
// this Mac republish its free slots for the rest of the pool.
func (s *Supervisor) capacityChanged() {
	s.c.coordChanged()
	s.mu.Lock()
	adv := s.advertised
	s.mu.Unlock()
	if s.capacity() != adv {
		select {
		case s.repoll <- struct{}{}:
		default:
		}
	}
}

func (s *Supervisor) active() int {
	n := 0
	for _, r := range s.runners {
		if r.State != "finishing" {
			n++
		}
	}
	return n
}

type scaler struct {
	s    *Supervisor
	sess Session
}

func (sc *scaler) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	s := sc.s
	if msg != nil {
		if len(msg.JobAvailableMessages) > 0 {
			if err := s.guard(ctx, msg.JobAvailableMessages); err != nil {
				return err
			}
			ids := make([]int64, 0, len(msg.JobAvailableMessages))
			for _, j := range msg.JobAvailableMessages {
				ids = append(ids, j.RunnerRequestID)
				s.log.Info("job available", "job", j.JobDisplayName, "workflow", j.JobWorkflowRef, "event", j.EventName)
			}
			got, err := sc.sess.AcquireJobs(ctx, ids)
			if err != nil {
				return fmt.Errorf("acquire jobs: %w", err)
			}
			for _, j := range msg.JobAvailableMessages {
				if slices.Contains(got, j.RunnerRequestID) {
					s.came(j.JobMessageBase)
				}
			}
		}
		for _, j := range msg.JobAssignedMessages {
			s.log.Info("job assigned", "job", j.JobDisplayName, "workflow", j.JobWorkflowRef, "event", j.EventName)
			s.came(j.JobMessageBase)
		}
		for _, j := range msg.JobStartedMessages {
			s.markStarted(j.RunnerName, j.JobDisplayName)
		}
		for _, j := range msg.JobCompletedMessages {
			if j.RunnerName == "" { // canceled, or no runner took it in time and GitHub queues it again
				s.log.Info("job ended without a runner", "job", j.JobDisplayName, "result", j.Result)
			}
			s.markCompleted(j.RunnerName, j.Result)
		}
		if msg.Statistics != nil {
			s.mu.Lock()
			s.desired, s.offered = msg.Statistics.TotalAssignedJobs, msg.Statistics.TotalAvailableJobs
			if s.offered == 0 {
				s.offeredAt = time.Time{}
			} else if s.offeredAt.IsZero() {
				s.offeredAt = time.Now()
			}
			s.mu.Unlock()
		}
	}
	s.reconcile()
	return nil
}

// came notes a job that is this scale set's now, for the notice of the runner started for
// it. A message can be redelivered, and a job offered and then assigned.
func (s *Supervisor) came(j scaleset.JobMessageBase) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slices.ContainsFunc(s.queued, func(q queuedJob) bool { return q.id == j.RunnerRequestID }) {
		return
	}
	s.queued = append(s.queued, queuedJob{j.RunnerRequestID, j.QueueTime, time.Now()})
	s.queued = s.queued[max(0, len(s.queued)-64):] // a runner per job takes them; never many
}

// guard checks jobs offered to this scale set, right before taking them: they belong to its
// repository, which is still served (stillPrivate).
func (s *Supervisor) guard(ctx context.Context, jobs []*scaleset.JobAvailable) error {
	for _, j := range jobs {
		if !strings.EqualFold(j.OwnerName+"/"+j.RepositoryName, s.repo) {
			return fmt.Errorf("job for %s/%s offered to %s", j.OwnerName, j.RepositoryName, s.repo)
		}
	}
	return s.stillPrivate(ctx)
}

var errNotEligible = errors.New("repository no longer eligible")

// stillPrivate asks GitHub whether the repository is still one of the owner's private ones.
// One made public a minute ago must not get to run anyone's pull request on this Mac.
func (s *Supervisor) stillPrivate(ctx context.Context) error {
	r, err := s.c.gh.Repo(ctx, s.repo)
	if err != nil && !IsNotFound(err) {
		return fmt.Errorf("visibility check: %w", err)
	}
	if err != nil || !r.Eligible(s.c.cfg.Owner) {
		s.log.Error("repository is no longer private; refusing jobs and removing its runners")
		s.c.Rediscover()
		return errNotEligible
	}
	return nil
}

// checkRetry is the first wait before a visibility check that got no answer is tried again,
// doubling. A variable: tests shorten it.
var checkRetry = time.Second

// mayRegister is stillPrivate right before a runner registers, the last moment it can be
// kept from a job. GitHub assigns most jobs without offering them first, so guard sees few.
// Without an answer, after a few tries, there is no runner.
func (s *Supervisor) mayRegister(ctx context.Context) error {
	for try, wait := 1, checkRetry; ; try, wait = try+1, wait*2 {
		err := s.stillPrivate(ctx)
		if err == nil || errors.Is(err, errNotEligible) || try == 5 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

func (s *Supervisor) markStarted(name, job string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.runners[name]; r != nil && !r.ranJob { // messages can be redelivered, even once the job ended
		r.State, r.Since, r.Job, r.ranJob, r.jobStart = "busy", time.Now(), job, true, time.Now()
		close(r.started)
		s.log.Info("job started", "runner", name, "job", job)
	}
	s.c.statusChanged()
}

func (s *Supervisor) markCompleted(name, result string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.unreported[name]; m != nil {
		delete(s.unreported, name)
		m.Result = result
		appendJSONL(filepath.Join(metricsDir(s.c.cfg), "jobs.jsonl"), m)
	}
	r := s.runners[name]
	if r == nil {
		return
	}
	s.log.Info("job completed", "runner", name, "result", result)
	r.result = result
	r.State, r.Since = "finishing", time.Now()
	// The ephemeral runner exits by itself; make sure the VM goes even if it hangs. GitHub
	// has the job's result already, so ending the VM now can fail nothing, however slow.
	cancel := r.cancel
	time.AfterFunc(2*time.Minute, cancel)
	s.c.statusChanged()
}

// reconcile starts a VM for every assigned job that has none, as capacity allows,
// and tears down idle runners GitHub no longer needs (a canceled job). While the
// platform's VMs can't reach GitHub (netFree), a job assigned here waits for the next try.
func (s *Supervisor) reconcile() {
	if s.ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	active := s.active()
	for ; active < s.desired; active++ {
		if !s.c.diskOK() || s.c.netFree(s.platform) == 0 || !s.c.pool.TryAcquire(s.platform) {
			break
		}
		s.startRunner()
	}
	if active >= s.desired {
		s.queued = nil // each job has its runner: what is left was canceled, or GitHub took it back
	}
	if excess := active - s.desired; excess > 0 {
		var idle []*Runner
		for _, r := range s.runners {
			if r.State == "booting" || r.State == "idle" {
				idle = append(idle, r)
			}
		}
		sort.Slice(idle, func(i, j int) bool { return idle[i].Since.After(idle[j].Since) })
		for _, r := range idle[:min(excess, len(idle))] {
			s.log.Info("not needed anymore", "runner", r.Name)
			r.State = "finishing"
			if r.id == 0 { // not registered yet, so no job can have come
				r.cancel()
			} else {
				go s.discard(r, r.id)
			}
		}
	}
	s.mu.Unlock()
	s.capacityChanged()
	s.c.statusChanged()
}

// discard ends a registered runner no job needs. GitHub may have given it one all the same:
// its JobStarted can come as late as the poll's end. So GitHub removes the runner first, which
// it refuses while a job runs on it; one it did not remove stays, until its job or idle_timeout
// ends.
func (s *Supervisor) discard(r *Runner, id int) {
	if err := s.api.RemoveRunner(s.ctx, int64(id)); err != nil && !isNotFound(err) {
		s.log.Info("kept: GitHub did not remove it", "runner", r.Name, "err", err)
		return
	}
	r.cancel()
}

func randomSuffix() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// startRunner runs with s.mu held and a pool slot acquired for it.
func (s *Supervisor) startRunner() {
	ctx, cancel := context.WithCancel(s.ctx)
	r := &Runner{Name: jobPrefix + s.platform + "-" + randomSuffix(), State: "booting", Since: time.Now(),
		cancel: cancel, started: make(chan struct{}), online: make(chan struct{})}
	// GitHub gives the scale set's jobs to its runners in no order Paddock learns of before
	// the job starts; first come, first served is near enough for the job's notice.
	if len(s.queued) > 0 {
		r.queued, s.queued = s.queued[0], s.queued[1:]
	}
	s.launch(ctx, r, s.runOne)
}

// launch has run see r to its end, and then gives its place back. s.mu is held.
func (s *Supervisor) launch(ctx context.Context, r *Runner, run func(ctx context.Context, r *Runner) error) {
	s.runners[r.Name] = r
	go func() {
		defer s.c.pool.Release(s.platform) // wakes every supervisor waiting for a slot
		defer func() {
			s.mu.Lock()
			delete(s.runners, r.Name)
			// Its job is done. GitHub's count is without it once JobCompleted came
			// (finishing); while that is still in flight, leave the job out here:
			// don't boot a replacement VM for a job that no longer exists.
			if r.State == "busy" && s.desired > 0 {
				s.desired--
			}
			s.mu.Unlock()
			if s.draining.Load() {
				s.c.Rediscover() // removed once its last job is done
			}
			s.c.statusChanged()
		}()
		defer r.cancel()
		if err := run(ctx, r); err != nil && ctx.Err() == nil {
			s.log.Error("runner failed", "runner", r.Name, "err", err)
		}
	}()
}

func (s *Supervisor) runOne(ctx context.Context, r *Runner) error {
	logPath := filepath.Join(s.c.cfg.LogDir, "jobs", r.Name+".log")
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o640)
	if err != nil {
		return err
	}
	defer f.Close()
	fmt.Fprintf(f, "paddock: %s for %s (%s via %s)\n", r.Name, s.repo, s.label, s.name)
	start := time.Now()
	vm, err := s.newVM(s.platform, r.Name, f)
	if err != nil {
		return err
	}
	defer vm.Destroy()
	go s.watch(ctx, r, vm, f, vmStall, stallCheck, listenCheck, idleCheck, connectWait)
	// A VM that fails before its runner's process starts, not ended by Paddock, fails for a
	// reason the next one shares: its platform takes no jobs here for a while (cannotStart).
	cannotStart := func(err error) {
		if ctx.Err() != nil {
			return
		}
		o := s.c.cannotStart(s.platform, r.Name, start, err)
		fmt.Fprintf(f, "paddock: this VM could not start its runner. No %s jobs come to %s until %s; then one tries "+
			"again. This job waits for that try: to run it elsewhere sooner, cancel its run and rerun it.\n",
			platformTitle(s.platform), s.c.cfg.Host, o.Until.Format("15:04"))
	}
	if err := vm.Boot(ctx); err != nil {
		err = fmt.Errorf("boot: %w", err)
		fmt.Fprintf(f, "paddock: %v\n", err)
		cannotStart(err)
		return err
	}
	s.c.load.pids.Store(r.Name, vm.HostPID) // its CPU time is CI's, not the owner's
	defer s.c.load.pids.Delete(r.Name)
	booted := time.Now()
	defer s.record(r, vm, booted.Sub(start))
	if err := s.mayRegister(ctx); err != nil {
		fmt.Fprintf(f, "paddock: no runner for this job: %v\n", err)
		return err
	}
	jit, err := s.api.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{
		Name: r.Name, WorkFolder: "_work"}, s.scaleSetID())
	if err != nil {
		return fmt.Errorf("jit config: %w", err)
	}
	id := jit.Runner.ID
	s.mu.Lock()
	r.id = id
	s.mu.Unlock()
	s.c.trackRunner(s.repo, r.Name, id, true)
	defer s.unregister(r, id)
	s.mu.Lock()
	if r.State == "booting" {
		r.State = "idle"
	}
	s.mu.Unlock()
	s.log.Info("runner online", "runner", r.Name, "boot", time.Since(start).Round(100*time.Millisecond))
	s.c.statusChanged()

	notice := s.notice(r, booted.Sub(start))
	fmt.Fprint(f, notice)
	var once sync.Once
	err = vm.Run(ctx, jit.EncodedJITConfig, notice, func() {
		once.Do(func() {
			s.mu.Lock()
			if r.launched.IsZero() {
				r.launched = time.Now()
			}
			s.mu.Unlock()
			close(r.online)
		})
	})
	fmt.Fprintf(f, "paddock: runner exited after %s: %v\n", time.Since(start).Round(time.Second), err)
	s.mu.Lock()
	launched := !r.launched.IsZero()
	s.mu.Unlock()
	if err != nil && !launched {
		cannotStart(err)
	}
	return err
}

// record keeps the metrics of the job that ran on r, if one did.
func (s *Supervisor) record(r *Runner, vm VM, boot time.Duration) {
	hostMB, guestMB := vm.Peaks()
	s.mu.Lock()
	m := JobMetric{TS: time.Now().UTC(), Host: s.c.cfg.Host, Repo: s.repo, Job: r.Job, Platform: s.platform,
		ConfiguredMB: s.c.cfg.Platforms[s.platform].MemoryGB * 1024, HostPeakMB: hostMB,
		GuestPeakMB: guestMB, BootSec: boot.Seconds(), Result: r.result}
	ran := r.ranJob
	if ran {
		m.JobSec = time.Since(r.jobStart).Seconds()
	}
	if ran && m.Result == "" {
		// The runner exits as its job ends, and GitHub's JobCompleted often comes a
		// moment later: markCompleted records the job then, or this after resultWait.
		s.unreported[r.Name] = &m
		time.AfterFunc(resultWait, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if m := s.unreported[r.Name]; m != nil {
				delete(s.unreported, r.Name)
				appendJSONL(filepath.Join(metricsDir(s.c.cfg), "jobs.jsonl"), m)
			}
		})
		ran = false
	}
	s.mu.Unlock()
	if ran { // idle runners torn down say nothing about job needs
		appendJSONL(filepath.Join(metricsDir(s.c.cfg), "jobs.jsonl"), m)
	}
}

// unregister removes r from GitHub. An ephemeral runner does that itself after its job; one that
// never got a job, or never finished it, has to be removed.
func (s *Supervisor) unregister(r *Runner, id int) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.api.RemoveRunner(ctx, int64(id)); err != nil && !isNotFound(err) {
		s.log.Debug("remove runner", "runner", r.Name, "err", err)
	}
	s.c.trackRunner(s.repo, r.Name, id, false)
}

// notice is what the job's log and summary say of where and how it runs (Paddock's
// ACTIONS_RUNNER_HOOK_JOB_STARTED hook prints it): which Mac, how long the job waited and
// why, and its share of the CPU. Plain lines that read well as Markdown too.
func (s *Supervisor) notice(r *Runner, boot time.Duration) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Paddock: this job runs on %s, in a fresh %s VM of its own.\n", s.c.cfg.Host, platformTitle(s.platform))
	if q := r.queued; !q.queued.IsZero() {
		waited, forRoom := time.Since(q.queued), q.came.Sub(q.queued)
		if forRoom >= time.Minute {
			why := ""
			if w := s.c.waitedFor(s.repo, s.platform, q.queued); w != "" {
				why = " (" + w + ")"
			}
			fmt.Fprintf(&b, "- Queued %s before it started: %s waiting for a Mac with room%s, %s booting its VM.\n",
				round(waited), round(forRoom), why, round(boot))
		} else {
			fmt.Fprintf(&b, "- Queued %s before it started, %s of it booting its VM.\n", round(waited), round(boot))
		}
	}
	if cores, others := s.c.jobShare(); cores > 0 {
		shared := ""
		if others > 0 {
			shared = ", shared with " + count(others, "job", "jobs")
		}
		fmt.Fprintf(&b, "- CPU at its start: about %.1f of %s's %d cores (in performance-core equivalents)%s; other work on the Mac uses %.1f.\n",
			cores, s.c.cfg.Host, s.c.cfg.cores, shared, s.c.hostLoad().Other)
	}
	return b.String()
}

func round(d time.Duration) time.Duration { return d.Round(time.Second) }

// resultWait is how long a job's metrics wait for its result once its VM is gone.
const resultWait = 2 * time.Minute

// listenLine is what the runner prints once it is connected and waiting for its job.
const listenLine = "Listening for Jobs"

// listenCheck is how often the job's log is read for listenLine, until it is there. A
// variable: tests shorten it.
var listenCheck = 2 * time.Second

// watch guards one runner from its VM's boot to the end of its job (stall.go):
//   - until the runner listens for its job, the VM is working (booting, unpacking and
//     starting the runner), and must keep making progress: one that neither writes its
//     disk nor adds to the job's log for vmStall is stuck, and goes, and so is one that
//     can tell it has sat idle for vmStall all told (watchIdle);
//   - once its process is started (unpacked, VM.Run's launched), the runner must reach
//     GitHub within connectWait, counted while the Mac has a core to spare (watchConnect):
//     one that doesn't goes, and its platform has no room here for a while
//     (Controller.unreachable), so the jobs after it go to Macs whose VMs can reach
//     GitHub. The job already assigned here waits for this Mac's next try, a rerun, or
//     until GitHub takes it back and queues it again, some 10 minutes after assigning it;
//   - listening, it waits idle_timeout for a job: GitHub may give the job to another
//     runner, or the job may be canceled;
//   - its job then runs until GitHub ends it (cancellation, its timeout-minutes, or the
//     5 days GitHub allows at most), which job_timeout only backs up. A step may rightly
//     run silent for hours, so nothing in the VM is read as progress once the job runs.
func (s *Supervisor) watch(ctx context.Context, r *Runner, vm VM, log *os.File, stall, every, listen, idleEvery, connect time.Duration) {
	starting, stop := context.WithCancel(ctx)
	defer stop()
	stuck, idle, listening, unreached := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		select {
		case <-starting.Done():
			return
		case <-r.online:
		}
		watchConnect(starting, listen, connect, s.c.starved, func() { close(unreached) })
	}()
	go watchStall(starting, every, stall, func() string { return vm.Progress() + filesProgress(log.Name()) },
		func() { close(stuck) })
	if a, ok := vm.(VMActivity); ok {
		go watchIdle(starting, idleEvery, stall, a.Activity, func() { close(idle) })
	}
	go func() {
		t := time.NewTicker(listen)
		defer t.Stop()
		for {
			if b, _ := os.ReadFile(log.Name()); bytes.Contains(b, []byte(listenLine)) {
				close(listening)
				return
			}
			select {
			case <-starting.Done():
				return
			case <-t.C:
			}
		}
	}()
	select {
	case <-ctx.Done():
		return
	case <-stuck:
		err := errStuck("the VM", stall)
		s.log.Error("runner stuck", "runner", r.Name, "err", err)
		fmt.Fprintf(log, "paddock: %v\n", err)
		r.cancel()
		return
	case <-idle:
		err := errIdle("the VM", stall)
		s.log.Error("runner stuck", "runner", r.Name, "err", err)
		fmt.Fprintf(log, "paddock: %v\n", err)
		r.cancel()
		return
	case <-unreached:
		s.mu.Lock()
		launched := r.launched
		s.mu.Unlock()
		o := s.c.unreachable(s.platform, r.Name, launched)
		s.log.Error("runner cannot reach GitHub", "runner", r.Name, "after", connect)
		fmt.Fprintf(log, "paddock: the runner did not reach GitHub within %s: it could not get there from this VM%s. "+
			"No %s jobs come to %s until %s; then one tries again. This job waits for that try: "+
			"to run it elsewhere sooner, cancel its run and rerun it.\n",
			connect, tunnelNote(o.VPN), platformTitle(s.platform), s.c.cfg.Host, o.Until.Format("15:04"))
		if d, ok := vm.(runnerDiag); ok {
			d.RunnerSaid()
		}
		r.cancel()
		return
	case <-r.started:
		s.c.reachable(s.platform)
	case <-listening:
		s.c.reachable(s.platform)
		stop()
		select {
		case <-ctx.Done():
			return
		case <-r.started:
		case <-time.After(s.c.cfg.IdleTimeout.Duration):
			s.log.Info("no job came", "runner", r.Name)
			r.cancel()
			return
		}
	}
	stop()
	select {
	case <-ctx.Done():
	case <-time.After(s.c.cfg.JobTimeout.Duration):
		s.log.Warn("job outlived GitHub's own limit", "runner", r.Name, "after", s.c.cfg.JobTimeout)
		r.cancel()
	}
}

func isNotFound(err error) bool { return errors.Is(err, scaleset.NotFoundError) }

// drain runs when the supervisor stops: every VM of this scale set goes.
func (s *Supervisor) drain() {
	s.mu.Lock()
	for _, r := range s.runners {
		r.cancel()
	}
	s.mu.Unlock()
	for {
		s.mu.Lock()
		n := len(s.runners)
		s.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (s *Supervisor) snapshot() SetStatus {
	capacity := s.capacity()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := SetStatus{Repo: s.repo, Label: s.label, Name: s.name, ScaleSetID: s.setID, Assigned: s.desired, Connected: s.connected.Load()}
	if s.offered > 0 && capacity > s.active() { // with no room here, waiting is as it should be
		st.Offered, st.OfferedAt = s.offered, s.offeredAt
	}
	for _, r := range s.runners {
		st.Runners = append(st.Runners, *r)
	}
	sort.Slice(st.Runners, func(i, j int) bool { return st.Runners[i].Name < st.Runners[j].Name })
	return st
}
