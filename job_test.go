package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

// jobTestMain is this test program run as something else: `job DIR`, a job's process with a fake
// VM, or `crash STATE PHASE`, a controller that starts one, takes it to PHASE, says so, and waits
// to be killed.
func jobTestMain() {
	if len(os.Args) < 3 {
		return
	}
	switch os.Args[1] {
	case "job":
		newMachine = func(_ *Config, _, name string, log io.Writer) (machine, error) {
			return &stubVM{dir: filepath.Dir(filepath.Dir(os.Args[2])), name: name, log: log}, nil
		}
		if err := jobMain(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	case "crash":
		crashingController(os.Args[2], os.Args[3])
	}
}

// stubVM does as files in the state folder say: it boots once "boot" is there, its runner takes
// a job at "take", and ends at "finish". "vm-NAME" stands for the VM itself.
type stubVM struct {
	dir, name string
	log       io.Writer
}

func (v *stubVM) wait(ctx context.Context, file string) error {
	for !fileExists(filepath.Join(v.dir, file)) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	return nil
}
func (v *stubVM) Boot(ctx context.Context) error {
	_ = os.WriteFile(filepath.Join(v.dir, "vm-"+v.name), nil, 0o600)
	if fileExists(filepath.Join(v.dir, "full")) {
		return fmt.Errorf("tart run: %w", errVMLimit)
	}
	return v.wait(ctx, "boot")
}
func (v *stubVM) Run(ctx context.Context, jit, notice string, launched func()) error {
	_ = os.WriteFile(filepath.Join(v.dir, "jit"), []byte(jit+" "+notice), 0o600)
	launched()
	fmt.Fprintln(v.log, "2026-12-30 09:00:00Z: "+listenLine)
	if err := v.wait(ctx, "take"); err != nil {
		return err
	}
	fmt.Fprintln(v.log, "2026-12-30 09:00:01Z: Running job: build it")
	if err := v.wait(ctx, "finish"); err != nil {
		return err
	}
	fmt.Fprintln(v.log, "2026-12-30 09:00:09Z: Job build it completed with result: Succeeded")
	return nil
}
func (v *stubVM) Destroy() {
	if fileExists(filepath.Join(v.dir, "slow")) {
		time.Sleep(time.Second)
	}
	_ = os.Remove(filepath.Join(v.dir, "vm-"+v.name))
}
func (v *stubVM) HostPID() int                             { return os.Getpid() }
func (v *stubVM) GuestUsedMB(context.Context) (int, error) { return 700, nil }
func (v *stubVM) Progress() string                         { return "" }

const crashJob = jobPrefix + "macos-c4a54e"

func crashingController(state, phase string) {
	cfg := defaultConfigFor(Hardware{Name: "studio", MemGB: 48, Cores: 12, PCores: 8, Chip: "Apple M4 Pro"})
	cfg.StateDir = state
	log, _ := os.OpenFile(filepath.Join(state, "job.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	v := newJobVM(cfg, jobSpec{Name: crashJob, Repo: "me/app", Platform: "macos", Started: time.Now()}, log)
	(&Controller{cfg: cfg}).trackRunner("me/app", crashJob, 77, true)
	if err := v.start(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	ctx := context.Background()
	if phase == "booting" {
		_, _ = v.reach(ctx, jobBooting)
	} else if _, err := v.reach(ctx, jobBooted); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	if phase == "booting" || phase == "booted" {
		for v.state().PID == 0 {
			time.Sleep(time.Millisecond)
		}
		fmt.Println("there")
		select {}
	}
	_ = v.Run(ctx, "secret-jit", "a notice", func() {
		for job, _ := jobInLog(log.Name()); phase == "busy" && job == ""; job, _ = jobInLog(log.Name()) {
			time.Sleep(time.Millisecond)
		}
		fmt.Println("there")
		select {}
	})
}

// crashAt has a controller take a job to phase in the harness's state folder, and kills it -9.
func crashAt(t *testing.T, h *harness, phase string, files ...string) {
	t.Helper()
	state := h.c.cfg.StateDir
	for _, f := range files {
		_ = os.WriteFile(filepath.Join(state, f), nil, 0o600)
	}
	self, _ := os.Executable()
	cmd := exec.Command(self, "crash", state, phase)
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(out).ReadString('\n')
	_ = cmd.Process.Signal(syscall.SIGKILL)
	_ = cmd.Wait()
	if line != "there\n" {
		t.Fatalf("the controller never got to %s: %q", phase, line)
	}
	t.Cleanup(func() { endJobs(h.c.cfg) })
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never: " + what)
		}
	}
}

// assignedSession is a session whose scale set has one job, as GitHub still says after a crash.
type assignedSession struct{ *fakeSession }

func (a assignedSession) Session() scaleset.RunnerScaleSetSession {
	q := a.fakeSession.Session()
	q.Statistics.TotalAssignedJobs = 1
	return q
}

// adopt has the harness's controller take over what is in its state folder, as it starts.
func (h *harness) adopt(t *testing.T) *Supervisor {
	t.Helper()
	adopted := h.c.adoptJobs()
	h.c.cleanup(t.Context(), adopted)
	if len(adopted) == 0 {
		return nil
	}
	if len(adopted) != 1 || adopted[0].spec.Name != crashJob {
		t.Fatalf("adopted %d jobs", len(adopted))
	}
	h.s.Stop(false) // the harness's own set: the job's comes in its place
	s := &Supervisor{c: h.c, repo: "me/app", platform: "macos", name: h.s.name, label: h.s.label, api: h.api,
		log: slog.New(slog.DiscardHandler), newVM: h.s.newVM,
		open: func(context.Context, int) (Session, error) { return assignedSession{h.sess}, nil }}
	h.c.mu.Lock()
	h.c.sups = map[setKey]*Supervisor{}
	h.c.mu.Unlock()
	h.c.pool.Take("macos")
	s.adopted = adopted
	s.Start(t.Context())
	t.Cleanup(func() { s.Stop(false) })
	return s
}

func (h *harness) vmThere() bool { return fileExists(filepath.Join(h.c.cfg.StateDir, "vm-"+crashJob)) }

func jobRunner(s *Supervisor) (r Runner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if x := s.runners[crashJob]; x != nil {
		r = Runner{Name: x.Name, State: x.State, Job: x.Job}
	}
	return r
}

// Killed before the VM had a runner, a controller leaves nothing: no job can be on it.
func TestCrashBeforeARunner(t *testing.T) {
	for phase, files := range map[string][]string{"booting": nil, "booted": {"boot"}} {
		t.Run(phase, func(t *testing.T) {
			h := newHarness(t, 1)
			crashAt(t, h, phase, files...)
			if s := h.adopt(t); s != nil {
				t.Fatal("adopted a VM without a job")
			}
			if h.vmThere() || fileExists(filepath.Join(jobsRoot(h.c.cfg), crashJob)) ||
				fileExists(filepath.Join(h.c.cfg.StateDir, "runners", crashJob+".json")) {
				t.Error("something is left of it")
			}
			if run, _ := h.c.pool.Snapshot(); run["macos"] != 0 {
				t.Error("its place is still taken")
			}
		})
	}
}

// Without any controller to clean up, such a VM still goes by itself.
func TestJobEndsWithoutAController(t *testing.T) {
	h := newHarness(t, 1)
	crashAt(t, h, "booted", "boot")
	eventually(t, "the VM goes", func() bool { return !h.vmThere() })
}

// Killed once the runner waits for its job, or runs it: the next controller takes the job over,
// counts it, sees it start and end, and keeps its metrics.
func TestCrashWithARunner(t *testing.T) {
	short := listenCheck
	listenCheck = 20 * time.Millisecond
	defer func() { listenCheck = short }()
	for phase, files := range map[string][]string{"idle": {"boot"}, "busy": {"boot", "take"}} {
		t.Run(phase, func(t *testing.T) {
			h := newHarness(t, 1)
			state := h.c.cfg.StateDir
			crashAt(t, h, phase, files...)
			spec, _ := os.ReadFile(filepath.Join(jobsRoot(h.c.cfg), crashJob, "job.json"))
			st, _ := os.ReadFile(filepath.Join(jobsRoot(h.c.cfg), crashJob, "state.json"))
			if strings.Contains(string(spec)+string(st), "secret-jit") {
				t.Error("the runner's credentials are on disk")
			}
			s := h.adopt(t)
			if s == nil {
				t.Fatal("not adopted")
			}
			if run, gb := h.c.pool.Snapshot(); run["macos"] != 1 || gb != h.c.cfg.Platforms["macos"].MemoryGB || h.c.pool.TryAcquire("macos") {
				t.Errorf("its place isn't taken: %v, %d GB", run, gb)
			}
			if r := jobRunner(s); r.State != phase || phase == "busy" && r.Job != "build it" {
				t.Errorf("adopted as %+v", r)
			}
			if !fileExists(filepath.Join(state, "runners", crashJob+".json")) {
				t.Error("its runner was removed from GitHub")
			}
			_ = os.WriteFile(filepath.Join(state, "take"), nil, 0o600)
			eventually(t, "busy", func() bool { r := jobRunner(s); return r.State == "busy" && r.Job == "build it" })
			_ = os.WriteFile(filepath.Join(state, "finish"), nil, 0o600)
			eventually(t, "the runner goes", func() bool { return jobRunner(s).Name == "" })
			if h.vmThere() || fileExists(filepath.Join(jobsRoot(h.c.cfg), crashJob)) || fileExists(filepath.Join(state, "runners", crashJob+".json")) {
				t.Error("something is left of it")
			}
			eventually(t, "its place is free", func() bool { run, _ := h.c.pool.Snapshot(); return run["macos"] == 0 })
			m := jobMetrics(h)
			if len(m) != 1 || m[0].Result != "succeeded" || m[0].Job != "build it" || m[0].GuestPeakMB != 700 || m[0].Repo != "me/app" {
				t.Errorf("metrics %+v", m)
			}
		})
	}
}

func jobMetrics(h *harness) []JobMetric {
	return readJSONL(filepath.Join(metricsDir(h.c.cfg), "jobs.jsonl"), time.Time{}, func(j JobMetric) time.Time { return j.TS })
}

// Killed while a job finishes, or long before: it ends without a controller, and the next one
// keeps its metrics and cleans up after it.
func TestCrashWhileFinishing(t *testing.T) {
	h := newHarness(t, 1)
	crashAt(t, h, "busy", "boot", "take", "slow")
	_ = os.WriteFile(filepath.Join(h.c.cfg.StateDir, "finish"), nil, 0o600)
	eventually(t, "the VM goes", func() bool { return !h.vmThere() })
	v := liveJob(h.c.cfg, filepath.Join(jobsRoot(h.c.cfg), crashJob))
	if v != nil {
		<-v.gone
	}
	if s := h.adopt(t); s != nil {
		t.Fatal("adopted a job that ended")
	}
	if m := jobMetrics(h); len(m) != 1 || m[0].Result != "succeeded" || m[0].HostPeakMB == 0 {
		t.Errorf("metrics %+v", m)
	}
	if fileExists(filepath.Join(h.c.cfg.StateDir, "runners", crashJob+".json")) {
		t.Error("its runner is still tracked")
	}
}

// An orderly stop ends adopted jobs too, and so does a job process that dies under them.
func TestAdoptedJobIsEnded(t *testing.T) {
	h := newHarness(t, 1)
	crashAt(t, h, "busy", "boot", "take")
	s := h.adopt(t)
	s.Stop(false)
	if h.vmThere() || fileExists(filepath.Join(jobsRoot(h.c.cfg), crashJob)) {
		t.Error("something is left of it")
	}

	h = newHarness(t, 1)
	crashAt(t, h, "busy", "boot", "take")
	s = h.adopt(t)
	_ = syscall.Kill(s.adopted[0].state().PID, syscall.SIGKILL)
	eventually(t, "the runner goes", func() bool { return jobRunner(s).Name == "" })
}

// A job of another version of Paddock holds its place until it ends, and nothing touches it.
func TestJobOfAnotherVersion(t *testing.T) {
	h := newHarness(t, 1)
	crashAt(t, h, "busy", "boot", "take")
	path := filepath.Join(jobsRoot(h.c.cfg), crashJob, "state.json")
	var st map[string]any
	_ = readJSON(path, &st)
	st["version"], st["phase"] = 99, 0
	b, _ := json.Marshal(st)
	_ = os.WriteFile(path, b, 0o600)
	s := h.adopt(t)
	if s == nil || jobRunner(s).State != "busy" || !h.vmThere() {
		t.Fatal("not held")
	}
	_ = os.WriteFile(filepath.Join(h.c.cfg.StateDir, "finish"), nil, 0o600)
	eventually(t, "the runner goes", func() bool { return jobRunner(s).Name == "" })
}

// The whole path through a live controller, and what a process's failure says.
func TestJobVM(t *testing.T) {
	h := newHarness(t, 1)
	state := h.c.cfg.StateDir
	run := func() error {
		log, _ := os.OpenFile(filepath.Join(state, "job.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		defer log.Close()
		v := newJobVM(h.c.cfg, jobSpec{Name: crashJob, Repo: "me/app", Platform: "macos", Started: time.Now()}, log)
		defer v.Destroy()
		if err := v.Boot(t.Context()); err != nil {
			return err
		}
		launched := false
		err := v.Run(t.Context(), "secret-jit", "a notice", func() { launched = true })
		if host, guest := v.Peaks(); !launched || host == 0 || guest != 700 {
			t.Errorf("launched %v, peaks %d %d", launched, host, guest)
		}
		return err
	}
	for _, f := range []string{"boot", "take", "finish"} {
		_ = os.WriteFile(filepath.Join(state, f), nil, 0o600)
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(state, "jit")); string(b) != "secret-jit a notice" {
		t.Errorf("the runner got %q", b)
	}
	_ = os.WriteFile(filepath.Join(state, "full"), nil, 0o600)
	if err := run(); err != errVMLimit {
		t.Errorf("a full Mac: %v", err)
	}
	if h.vmThere() || fileExists(filepath.Join(jobsRoot(h.c.cfg), crashJob)) {
		t.Error("something is left of it")
	}
}
