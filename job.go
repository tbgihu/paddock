package main

// Each job's VM belongs to a process of its own, `paddock job NAME`, not to the controller: it
// boots the VM, runs the runner in it, and deletes it. A controller that crashes, or is killed,
// leaves these processes running, and the next one adopts them (adoptJobs), so the job goes on.
//
// A job's folder, state/jobs/NAME, holds
//   - job.json: what the process is to run (jobSpec), written by the controller before it starts;
//   - state.json: how far it is (jobState), written by the process;
//   - lock: locked for as long as the process lives. The controller locks the file and the
//     process inherits it, so there is no moment without the lock, and it can't outlast a crash
//     or a power cut.
//
// The runner's credentials go through the process's standard input, never to disk. Until they
// have, no job can be on the VM, and a process whose controller goes ends itself. From then on
// only the runner's end, or SIGTERM, ends it. An orderly stop of the service sends that to all.
//
// jobVM is the controller's end of such a process, and a VM like any other to the Supervisor.

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// jobVersion is the format of job.json and state.json. A job of another format is not adopted,
// only waited for: its place on the Mac stays taken until it ends.
const jobVersion = 1

type jobSpec struct {
	Version  int       `json:"version"`
	Name     string    `json:"name"`
	Repo     string    `json:"repo"`
	Platform string    `json:"platform"`
	Pin      bool      `json:"pin,omitempty"`
	Log      string    `json:"log"`
	Started  time.Time `json:"started"`
	Config   *Config   `json:"config"` // the controller's, as it was; it names the App's key, and doesn't hold it
}

// The phases of a job's process, in order.
const (
	jobBooting = iota
	jobBooted  // the VM is up, and waits for its runner's credentials
	jobGiven   // it has them: from here on a job may be on the VM
	jobRunning // the runner's process started
	jobEnded
)

type jobState struct {
	Version  int       `json:"version"`
	PID      int       `json:"pid"`
	Phase    int       `json:"phase"`
	HostPID  int       `json:"host_pid,omitempty"` // the process behind the VM
	Booted   time.Time `json:"booted,omitzero"`
	Launched time.Time `json:"launched,omitzero"`
	Ended    time.Time `json:"ended,omitzero"`
	Error    string    `json:"error,omitempty"`
	Full     bool      `json:"full,omitempty"` // the error is errVMLimit
	HostMB   int       `json:"host_peak_mb,omitempty"`
	GuestMB  int       `json:"guest_peak_mb,omitempty"`
}

// jobInput is what the controller hands the process once the VM is up.
type jobInput struct {
	JIT    string `json:"jit"`
	Notice string `json:"notice"`
}

func jobsRoot(cfg *Config) string { return filepath.Join(cfg.StateDir, "jobs") }

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func writeJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ------------------------------------------------------------------ the job's process

// newMachine makes the job's VM in its process. A variable: tests fake it.
var newMachine = func(cfg *Config, platform, name string, log io.Writer) (machine, error) {
	return newDriver(cfg, platform, name, log)
}

// jobMain is `paddock job NAME`, started by the controller only: standard input brings the
// runner's credentials, 3 is the lock, held until this process ends, and 4 tells the
// controller, if it still listens, that state.json changed.
func jobMain(dir string) error {
	dir = filepath.Clean(dir)
	syscall.CloseOnExec(3) // the VM's own processes must not hold the lock
	syscall.CloseOnExec(4)
	changed := os.NewFile(4, "changed")
	spec := jobSpec{Config: defaultConfig()}
	if err := readJSON(filepath.Join(dir, "job.json"), &spec); err != nil {
		return err
	}
	log, err := os.OpenFile(spec.Log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o640)
	if err != nil {
		return err
	}
	st := jobState{Version: jobVersion, PID: os.Getpid()}
	say := func(phase int) {
		st.Phase = phase
		if err := writeJSON(filepath.Join(dir, "state.json"), st); err != nil {
			fmt.Fprintf(log, "paddock: %v\n", err)
		}
		_, _ = changed.Write([]byte{'\n'}) // nobody listens after a crash: that is no matter
	}
	say(jobBooting)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	err = runJob(ctx, spec, log, &st, say)
	st.Ended = time.Now()
	if err != nil {
		st.Error, st.Full = err.Error(), errors.Is(err, errVMLimit)
	}
	say(jobEnded)
	return nil
}

func runJob(ctx context.Context, spec jobSpec, log *os.File, st *jobState, say func(phase int)) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	given := make(chan jobInput, 1)
	go func() { // to the end of the input, or of its controller
		var in jobInput
		line, err := bufio.NewReader(os.Stdin).ReadBytes('\n')
		if err != nil || json.Unmarshal(line, &in) != nil {
			cancel(errors.New("the controller went before this VM had a runner"))
			return
		}
		given <- in
	}()
	vm, err := newMachine(spec.Config, spec.Platform, spec.Name, log)
	if err != nil {
		return err
	}
	defer vm.Destroy()
	if err := vm.Boot(ctx); err != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return err
	}
	st.HostPID, st.Booted = vm.HostPID(), time.Now()
	say(jobBooted)
	var in jobInput
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case in = <-given:
	}
	say(jobGiven)
	smp := &sampler{}
	sctx, stop := context.WithCancel(ctx)
	sampled := make(chan struct{})
	go func() { defer close(sampled); smp.run(sctx, vm.HostPID, vm.GuestUsedMB) }()
	err = vm.Run(ctx, in.JIT, in.Notice, func() {
		st.Launched = time.Now()
		say(jobRunning)
	})
	stop()
	<-sampled
	st.HostMB, st.GuestMB = smp.hostPeak, smp.guestPeak
	return err
}

// ------------------------------------------------------------------ the controller's end

type jobVM struct {
	cfg     *Config
	spec    jobSpec
	dir     string
	log     io.Writer
	input   io.WriteCloser // nil once adopted
	cmd     *exec.Cmd      // nil once adopted
	changed chan struct{}
	gone    chan struct{} // closed once the process has ended
}

func newJobVM(cfg *Config, spec jobSpec, log *os.File) *jobVM {
	spec.Version, spec.Config, spec.Log = jobVersion, cfg, log.Name()
	return &jobVM{cfg: cfg, spec: spec, dir: filepath.Join(jobsRoot(cfg), spec.Name), log: log,
		changed: make(chan struct{}, 1), gone: make(chan struct{})}
}

func (v *jobVM) state() (st jobState) {
	_ = readJSON(filepath.Join(v.dir, "state.json"), &st)
	return st
}

// start starts the job's process.
func (v *jobVM) start() error {
	if err := os.MkdirAll(v.dir, 0o700); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(v.dir, "job.json"), v.spec); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(v.dir, "lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close() // the process has it too
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, "job", v.dir)
	cmd.Stdout, cmd.Stderr = v.log, v.log
	cmd.ExtraFiles = []*os.File{lock, w}
	// Of a process group of its own: launchd ends what is left of the controller's.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	in, err := cmd.StdinPipe()
	if err == nil {
		err = cmd.Start()
	}
	_ = w.Close()
	if err != nil {
		_ = r.Close()
		return err
	}
	v.input, v.cmd = in, cmd
	go func() {
		defer r.Close()
		for b := make([]byte, 64); ; {
			if _, err := r.Read(b); err != nil {
				return
			}
			v.wake()
		}
	}()
	go func() { _ = cmd.Wait(); close(v.gone) }()
	return nil
}

func (v *jobVM) wake() {
	select {
	case v.changed <- struct{}{}:
	default:
	}
}

// reach waits until the process is at phase or past it.
func (v *jobVM) reach(ctx context.Context, phase int) (jobState, error) {
	for {
		ended := false
		select {
		case <-v.gone:
			ended = true
		default:
		}
		st := v.state()
		if st.Version > 0 && st.Version != jobVersion { // only its end is known
			select {
			case <-ctx.Done():
				return st, context.Cause(ctx)
			case <-v.gone:
				return st, nil
			}
		}
		if st.Phase == jobEnded && st.Error != "" {
			if st.Full {
				return st, errVMLimit
			}
			return st, errors.New(st.Error)
		}
		if st.Phase >= phase {
			return st, nil
		}
		if ended {
			return st, errors.New("the process that ran this job's VM ended without a word: see the job's log")
		}
		var poll <-chan time.Time
		if v.cmd == nil {
			poll = time.After(time.Second) // an adopted one can't tell
		}
		select {
		case <-ctx.Done():
			return st, context.Cause(ctx)
		case <-v.gone:
		case <-v.changed:
		case <-poll:
		}
	}
}

func (v *jobVM) Boot(ctx context.Context) error {
	if err := v.start(); err != nil {
		return err
	}
	_, err := v.reach(ctx, jobBooted)
	return err
}

// Run hands the process its runner's credentials, unless an earlier controller did, and waits
// for the runner's end.
func (v *jobVM) Run(ctx context.Context, jit, notice string, launched func()) error {
	if v.input != nil {
		b, err := json.Marshal(jobInput{jit, notice})
		if err != nil {
			return err
		}
		if _, err := v.input.Write(append(b, '\n')); err != nil {
			return fmt.Errorf("handing over the runner's credentials: %w", err)
		}
	}
	st, err := v.reach(ctx, jobRunning)
	if !st.Launched.IsZero() {
		launched()
	}
	if err != nil {
		return err
	}
	_, err = v.reach(ctx, jobEnded)
	return err
}

// jobStop is how long a job's process may take to end its VM. The rest is the controller's.
const jobStop = time.Minute

func (v *jobVM) Destroy() {
	if v.input != nil {
		defer v.input.Close()
	}
	if v.cmd == nil && v.state().PID == 0 { // never started
		removeJob(v.cfg, v.spec.Name)
		return
	}
	signalJob := func(sig syscall.Signal) {
		select {
		case <-v.gone: // its number may be another's by now
		default:
			if v.cmd != nil {
				_ = v.cmd.Process.Signal(sig)
			} else {
				_ = syscall.Kill(v.state().PID, sig)
			}
		}
	}
	signalJob(syscall.SIGTERM)
	select {
	case <-v.gone:
	case <-time.After(jobStop):
		signalJob(syscall.SIGKILL)
		<-v.gone
	}
	removeJob(v.cfg, v.spec.Name)
}

func (v *jobVM) HostPID() int { return v.state().HostPID }

func (v *jobVM) Peaks() (hostMB, guestMB int) {
	st := v.state()
	return st.HostMB, st.GuestMB
}

func (v *jobVM) Progress() string {
	d, err := newDriver(v.cfg, v.spec.Platform, v.spec.Name, v.log)
	if err != nil {
		return ""
	}
	return d.Progress()
}

// Activity: only QEMU's process tells (watchIdle).
func (v *jobVM) Activity() (float64, bool, bool) {
	if p := v.cfg.Platforms[v.spec.Platform]; p != nil && p.Driver == "qemu" {
		if pid := qemuPID(v.spec.Name); pid > 0 {
			return processActivity(pid)
		}
	}
	return 0, false, false
}

func (v *jobVM) RunnerSaid() {
	if d, err := newDriver(v.cfg, v.spec.Platform, v.spec.Name, v.log); err == nil {
		if d, ok := d.(runnerDiag); ok {
			d.RunnerSaid()
		}
	}
}

// ------------------------------------------------------------------ after a crash

// liveJob is the job in dir, if its process lives, with gone closed once it doesn't.
func liveJob(cfg *Config, dir string) *jobVM {
	lock, err := os.Open(filepath.Join(dir, "lock"))
	if err != nil {
		return nil
	}
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) == nil {
		_ = lock.Close()
		return nil
	}
	v := &jobVM{cfg: cfg, dir: dir, changed: make(chan struct{}, 1), gone: make(chan struct{})}
	_ = readJSON(filepath.Join(dir, "job.json"), &v.spec)
	v.spec.Name = filepath.Base(dir)
	go func() {
		defer lock.Close()
		for syscall.Flock(int(lock.Fd()), syscall.LOCK_SH) == syscall.EINTR {
		}
		close(v.gone)
	}()
	return v
}

// endJobs ends every job process there is.
func endJobs(cfg *Config) {
	dirs, _ := filepath.Glob(filepath.Join(jobsRoot(cfg), "*"))
	var wg sync.WaitGroup
	for _, dir := range dirs {
		if v := liveJob(cfg, dir); v != nil {
			wg.Go(v.Destroy)
		}
	}
	wg.Wait()
}

// adoptable: a runner has its credentials there, so a job may be on it.
func (v *jobVM) adoptable() bool {
	st := v.state()
	return st.Version != jobVersion || st.Phase == jobGiven || st.Phase == jobRunning
}

// adoptJobs takes over the jobs whose processes outlived the last controller, and removes what
// the others left: a VM without a job is not worth keeping.
func (c *Controller) adoptJobs() (adopted []*jobVM) {
	dirs, _ := filepath.Glob(filepath.Join(jobsRoot(c.cfg), "*"))
	var end []*jobVM
	for _, dir := range dirs {
		v := liveJob(c.cfg, dir)
		switch {
		case v == nil:
			c.recordEnded(dir)
			removeJob(c.cfg, filepath.Base(dir))
		case v.adoptable() && c.cfg.Platforms[v.spec.Platform] != nil:
			adopted = append(adopted, v)
		default:
			c.log.Info("ending a VM that had no job yet", "vm", v.spec.Name)
			end = append(end, v)
		}
	}
	var wg sync.WaitGroup
	for _, v := range end {
		wg.Go(v.Destroy)
	}
	wg.Wait()
	return adopted
}

// resume gives each adopted job back to its scale set's Supervisor, before any other starts. If
// the set isn't to be served any more, discover treats it as ever: a job finishes first.
func (c *Controller) resume(ctx context.Context, adopted []*jobVM) {
	c.mu.Lock()
	var start []*Supervisor
	for _, v := range adopted {
		k := setKey{v.spec.Repo, v.spec.Platform, v.spec.Pin}
		s := c.sups[k]
		if s == nil {
			var err error
			_, name, _ := strings.Cut(k.repo, "/")
			if s, err = c.newSupervisor(Repo{Name: name, FullName: k.repo}, k.platform, k.pin); err != nil {
				c.log.Error("a job can't be adopted", "runner", v.spec.Name, "err", err)
				go v.Destroy()
				continue
			}
			c.sups[k] = s
			start = append(start, s)
		}
		c.pool.Take(v.spec.Platform)
		s.adopted = append(s.adopted, v)
	}
	c.mu.Unlock()
	for _, s := range start {
		s.Start(ctx)
	}
}

// adopt sees a job that an earlier controller started to its end. Start calls it.
func (s *Supervisor) adopt(v *jobVM) {
	st := v.state()
	ctx, cancel := context.WithCancel(s.ctx)
	r := &Runner{Name: v.spec.Name, State: "idle", Since: st.Booted, cancel: cancel, launched: st.Launched,
		started: make(chan struct{}), online: make(chan struct{})}
	var t trackedRunner
	_ = readJSON(filepath.Join(s.c.cfg.StateDir, "runners", r.Name+".json"), &t)
	r.id = t.ID
	job, _ := jobInLog(v.spec.Log)
	if st.Version != jobVersion {
		job = cmp.Or(job, "a job of another version of Paddock")
	}
	if job != "" {
		r.State, r.Since, r.Job, r.ranJob, r.jobStart = "busy", st.Launched, job, true, st.Launched
		close(r.started)
	}
	s.log.Info("adopted a job that went on without the controller", "runner", r.Name, "state", r.State, "job", job)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.desired++ // until GitHub says how many there are
	s.launch(ctx, r, func(ctx context.Context, r *Runner) error { return s.runAdopted(ctx, r, v) })
}

func (s *Supervisor) runAdopted(ctx context.Context, r *Runner, v *jobVM) error {
	f, err := os.OpenFile(v.spec.Log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o640)
	if err != nil {
		v.Destroy()
		return err
	}
	defer f.Close()
	fmt.Fprintln(f, "paddock: the controller started again; this job went on meanwhile")
	v.log = f
	defer v.Destroy()
	s.c.load.pids.Store(r.Name, v.HostPID)
	defer s.c.load.pids.Delete(r.Name)
	defer s.unregister(r, r.id)
	defer func() {
		if _, result := jobInLog(v.spec.Log); result != "" {
			s.mu.Lock()
			r.result = cmp.Or(r.result, result)
			s.mu.Unlock()
		}
		s.record(r, v, v.state().Booted.Sub(v.spec.Started))
	}()
	go s.watch(ctx, r, v, f, vmStall, stallCheck, listenCheck, idleCheck, connectWait)
	go func() { // GitHub's word that the job started may have gone to the last controller
		for t := time.NewTicker(listenCheck); ; {
			if job, _ := jobInLog(v.spec.Log); job != "" {
				t.Stop()
				s.markStarted(r.Name, job)
				return
			}
			select {
			case <-r.started:
				t.Stop()
				return
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
		}
	}()
	var once sync.Once
	return v.Run(ctx, "", "", func() { once.Do(func() { close(r.online) }) })
}

// runnerJob and runnerResult are what the runner prints as its job starts and ends:
// "2026-12-30 09:00:00Z: Running job: build", "...: Job build completed with result: Succeeded".
var (
	runnerJob    = regexp.MustCompile(`(?m)^\d{4}-\d\d-\d\d \d\d:\d\d:\d\dZ: Running job: (.+?)\r?$`)
	runnerResult = regexp.MustCompile(`(?m)^(\d{4}-\d\d-\d\d \d\d:\d\d:\d\dZ): Job .+ completed with result: (\w+)\r?$`)
)

// jobInLog is the job that the runner whose log is at path says it took, "" for none, and its
// result once it has one.
func jobInLog(path string) (job, result string) {
	b, _ := os.ReadFile(path)
	if m := runnerJob.FindSubmatch(b); m != nil {
		job = string(m[1])
	}
	if m := runnerResult.FindSubmatch(b); m != nil {
		result = strings.ToLower(string(m[2]))
	}
	return job, result
}

// recordEnded keeps the metrics of a job that ended while no controller ran.
func (c *Controller) recordEnded(dir string) {
	var spec jobSpec
	var st jobState
	if readJSON(filepath.Join(dir, "job.json"), &spec) != nil || readJSON(filepath.Join(dir, "state.json"), &st) != nil ||
		spec.Version != jobVersion || st.Version != jobVersion || st.Phase != jobEnded || c.cfg.Platforms[spec.Platform] == nil {
		return
	}
	job, result := jobInLog(spec.Log)
	if job == "" {
		return
	}
	c.log.Info("a job ended while the controller was away", "runner", spec.Name, "job", job, "result", result)
	appendJSONL(filepath.Join(metricsDir(c.cfg), "jobs.jsonl"), JobMetric{TS: st.Ended.UTC(), Host: c.cfg.Host, Repo: spec.Repo,
		Job: job, Platform: spec.Platform, ConfiguredMB: c.cfg.Platforms[spec.Platform].MemoryGB * 1024, HostPeakMB: st.HostMB,
		GuestPeakMB: st.GuestMB, BootSec: st.Booted.Sub(spec.Started).Seconds(), JobSec: st.Ended.Sub(st.Launched).Seconds(), Result: result})
}

// removeJob removes all there is of the job VM name, once no process owns it.
func removeJob(cfg *Config, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if fileExists(tartDir(name)) {
		tartHalt(cfg, name, nil)
		_, _ = tart(ctx, cfg, "delete", name)
	}
	reapRelays(cfg, func(n string) bool { return n == name })
	if pid := qemuPID(name); pid > 0 {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	_ = os.RemoveAll(filepath.Join(cfg.StateDir, "vms", name))
	_ = os.RemoveAll(filepath.Join(jobsRoot(cfg), name))
}

// qemuPIDs is this user's QEMU processes of job VMs, by name.
func qemuPIDs() map[string]int {
	out, _ := exec.Command("/usr/bin/pgrep", "-U", strconv.Itoa(os.Getuid()), "-fl", "qemu-system-aarch64 -name "+jobPrefix).Output()
	pids := map[string]int{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if i := slices.Index(f, "-name"); i > 0 && i+1 < len(f) && strings.HasSuffix(f[i-1], "/qemu-system-aarch64") {
			if pid, err := strconv.Atoi(f[0]); err == nil {
				pids[f[i+1]] = pid
			}
		}
	}
	return pids
}

func qemuPID(name string) int { return qemuPIDs()[name] }
