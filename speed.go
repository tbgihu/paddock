package main

// How fast a new job would run on this Mac now, so the pool can send each job to the
// Mac that would finish it soonest (coord.go). The estimate is an expected rate of
// progress for the next job:
//
//	score = per-core speed × cores the job would get
//	cores = (the Mac's cores, in performance-core units, less those the rest of the
//	         Mac is using) / (CI jobs already running here + 1)
//
// Every input is measured on this Mac, none is inferred from job history:
//   - per-core speed and the cores' worth: a short deterministic benchmark (benchmark),
//     run on one thread and on every core when the controller first starts, and again
//     weekly when the Mac is idle; kept in state/speed.json;
//   - what the rest of the Mac uses: all CPU time (iostat, from the kernel's per-CPU
//     tick counters) less that of this Mac's job VMs (their processes' CPU time, ps),
//     sampled every 10 s and smoothed over about a minute;
//   - the jobs running here, from the pool.
//
// Owner and CI alike are counted on the performance cores first, then the efficiency
// cores at their measured worth: macOS runs default-priority work on the performance
// cores when it can. Under critical memory pressure (kern.memorystatus_vm_pressure_level)
// a new VM would make the Mac swap, so it scores 0: it takes only jobs no other Mac can.

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// speedVersion changes whenever the benchmark does: results of another version are
// not comparable, so each Mac measures again.
const speedVersion = 1

// Speed is the benchmark's result: deflate throughput in MB/s.
type Speed struct {
	Version  int       `json:"version"`
	Chip     string    `json:"chip"`
	Cores    int       `json:"cores"`
	Single   float64   `json:"single"` // one thread
	All      float64   `json:"all"`    // a thread on every core, together
	Measured time.Time `json:"measured"`
}

func speedPath(cfg *Config) string { return filepath.Join(cfg.StateDir, "speed.json") }

// loadSpeed is this Mac's measured speed, or nil if it has none for this hardware and
// benchmark.
func loadSpeed(cfg *Config, h Hardware) *Speed {
	b, err := os.ReadFile(speedPath(cfg))
	if err != nil {
		return nil
	}
	var s Speed
	if json.Unmarshal(b, &s) != nil || s.Version != speedVersion || s.Chip != h.Chip || s.Cores != h.Cores || s.Single <= 0 {
		return nil
	}
	return &s
}

// measureSpeed runs the benchmark (about 6 s) and stores it. The best of three rounds
// is kept, so a brief burst of other work doesn't count against the Mac.
func measureSpeed(cfg *Config, h Hardware) (*Speed, error) {
	s := &Speed{Version: speedVersion, Chip: h.Chip, Cores: h.Cores, Measured: time.Now().UTC()}
	for range 3 {
		s.Single = max(s.Single, benchmark(1, benchRound))
		s.All = max(s.All, benchmark(h.Cores, benchRound))
	}
	b, _ := json.MarshalIndent(s, "", "  ")
	tmp := speedPath(cfg) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return nil, err
	}
	return s, os.Rename(tmp, speedPath(cfg))
}

var benchRound = time.Second // a variable: tests measure briefly

// benchData is the benchmark's input: 256 KB of text-like bytes, the same every time.
var benchData = sync.OnceValue(func() []byte {
	words := strings.Fields("func return if else for range package import struct type var const map " +
		"string int error nil true false test build make clang swift cargo npm node yarn")
	var b bytes.Buffer
	x := uint32(2463534242)
	for b.Len() < 256<<10 {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		b.WriteString(words[x%uint32(len(words))])
		b.WriteByte(" \n\t("[(x>>8)%4])
		if x%7 == 0 {
			b.WriteString(strconv.Itoa(int(x % 1000)))
		}
	}
	return b.Bytes()
})

// benchmark compresses benchData with deflate on n threads for d, and returns their
// combined throughput in MB/s. Deflate is integer, branchy and cache-bound work, like
// most of a build or a test run, and uses no special instructions.
func benchmark(n int, d time.Duration) float64 {
	data := benchData()
	var mu sync.Mutex
	var total int
	var wg sync.WaitGroup
	start := time.Now()
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w, _ := flate.NewWriter(nil, flate.DefaultCompression)
			done := 0
			for time.Since(start) < d {
				var out bytes.Buffer
				w.Reset(&out)
				_, _ = w.Write(data)
				_ = w.Close()
				done += len(data)
			}
			mu.Lock()
			total += done
			mu.Unlock()
		}()
	}
	wg.Wait()
	return float64(total) / time.Since(start).Seconds() / 1e6
}

// ------------------------------------------------------------------ load

// hostLoad is what the controller last measured of this Mac, in logical CPUs busy.
type hostLoad struct {
	Other    float64 `json:"other"`    // everything but Paddock's job VMs: the owner's own work
	Jobs     float64 `json:"jobs"`     // Paddock's job VMs
	Critical bool    `json:"critical"` // critical memory pressure
	ok       bool    // measured at least once
}

// loadWindow is how long each CPU sample spans; loadSmooth, the smoothing's time constant.
const loadWindow, loadSmooth = 10 * time.Second, time.Minute

// loadSampler measures the host's CPU use every loadWindow. iostat reads the kernel's
// CPU tick counters (host_statistics, the sum of host_processor_info's per-CPU ticks),
// which a Go program built without cgo can't call; ps gives the job VMs' own CPU time.
func (c *Controller) loadSampler(ctx context.Context) {
	alpha := 1 - math.Exp(-loadWindow.Seconds()/loadSmooth.Seconds())
	warned := false
	for ctx.Err() == nil {
		pids := c.jobPIDs()
		before := cpuTimes(pids)
		t0 := time.Now()
		out, err := exec.CommandContext(ctx, "/usr/sbin/iostat", "-n", "0", "-w", strconv.Itoa(int(loadWindow.Seconds())), "-c", "2").Output()
		if ctx.Err() != nil {
			return
		}
		busy, ok := parseIostat(out)
		if err != nil || !ok {
			if !warned {
				c.log.Warn("can't measure CPU load; scoring this Mac as if idle", "err", err)
				warned = true
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(loadWindow):
			}
			continue
		}
		jobs := cpuDelta(before, cpuTimes(pids)) / time.Since(t0).Seconds()
		host := busy * float64(c.cfg.cores)
		other := max(0, host-jobs)
		pressure, _ := syscall.SysctlUint32("kern.memorystatus_vm_pressure_level")
		c.load.mu.Lock()
		l := &c.load.now
		if !l.ok {
			l.Other, l.Jobs, l.ok = other, jobs, true
		} else {
			l.Other += alpha * (other - l.Other)
			l.Jobs += alpha * (jobs - l.Jobs)
		}
		l.Critical = pressure >= 4 // NOTE_MEMORYSTATUS_PRESSURE_CRITICAL
		idle := len(pids) == 0 && l.Other < 0.5
		c.load.mu.Unlock()
		c.measureSpeedIfDue(idle)
		c.coordChanged()
		c.forEachSupervisor(func(s *Supervisor) { s.capacityChanged() }) // cpuRoom may have changed
	}
}

type loadView struct {
	mu    sync.Mutex
	now   hostLoad
	speed *Speed
	pids  sync.Map // runner name -> func() int, its VM's host process
}

// speedAge: a measurement older than this is taken again, the next time the Mac is idle.
const speedAge = 7 * 24 * time.Hour

// measureSpeedIfDue runs the benchmark when this Mac has no measurement, or a week-old
// one and nothing to slow it down: no job running, the owner's work under half a core.
// It runs in the controller, at normal priority, so that it measures the performance
// cores (`maintain` runs at nice 15).
func (c *Controller) measureSpeedIfDue(idle bool) {
	c.load.mu.Lock()
	sp := c.load.speed
	c.load.mu.Unlock()
	if sp != nil && (!idle || time.Since(sp.Measured) < speedAge) {
		return
	}
	c.log.Info("measuring this Mac's speed")
	s, err := measureSpeed(c.cfg, hardware())
	if err != nil {
		c.log.Error("speed", "err", err)
		return
	}
	c.log.Info("speed measured", "single_mb_s", int(s.Single), "all_mb_s", int(s.All))
	c.load.mu.Lock()
	c.load.speed = s
	c.load.mu.Unlock()
}

func (c *Controller) hostLoad() hostLoad {
	c.load.mu.Lock()
	defer c.load.mu.Unlock()
	return c.load.now
}

func (c *Controller) jobPIDs() []int {
	var pids []int
	c.load.pids.Range(func(_, v any) bool {
		if pid := v.(func() int)(); pid > 0 {
			pids = append(pids, pid)
		}
		return true
	})
	return pids
}

// parseIostat reads `iostat -n 0 -c 2`: its last line is the interval just measured
// (the first is since boot). It returns the fraction of all CPU time that was busy.
func parseIostat(out []byte) (float64, bool) {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	f := strings.Fields(lines[len(lines)-1])
	if len(lines) < 2 || len(f) < 3 {
		return 0, false
	}
	id, err := strconv.Atoi(f[2])
	if err != nil || id < 0 || id > 100 {
		return 0, false
	}
	return float64(100-id) / 100, true
}

// cpuTimes is each process's CPU time so far, in seconds.
func cpuTimes(pids []int) map[int]float64 {
	m := map[int]float64{}
	if len(pids) == 0 {
		return m
	}
	ids := make([]string, len(pids))
	for i, p := range pids {
		ids[i] = strconv.Itoa(p)
	}
	out, _ := exec.Command("/bin/ps", "-o", "pid=,time=", "-p", strings.Join(ids, ",")).Output()
	return parsePS(out)
}

// parsePS reads `ps -o pid=,time=` lines; ps prints CPU time as [[dd-]hh:]mm:ss.ss.
func parsePS(out []byte) map[int]float64 {
	m := map[int]float64{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		pid, err := strconv.Atoi(f[0])
		if err != nil {
			continue
		}
		t, days := f[1], 0.0
		if d, rest, ok := strings.Cut(t, "-"); ok {
			days, _ = strconv.ParseFloat(d, 64)
			t = rest
		}
		secs := 0.0
		for _, part := range strings.Split(t, ":") {
			v, err := strconv.ParseFloat(part, 64)
			if err != nil {
				secs = -1
				break
			}
			secs = secs*60 + v
		}
		if secs >= 0 {
			m[pid] = days*86400 + secs
		}
	}
	return m
}

// cpuDelta is the CPU time spent between two readings by the processes in both; a
// process first seen in the second started within the window, and counts in full.
func cpuDelta(before, after map[int]float64) float64 {
	d := 0.0
	for pid, t := range after {
		d += max(0, t-before[pid])
	}
	return d
}

// ------------------------------------------------------------------ score

// Estimate is this Mac's expected rate of progress for its next job.
type Estimate struct {
	Speed float64 `json:"speed"` // one performance core, MB/s of the benchmark
	Cores float64 `json:"cores"` // performance-core equivalents the next job would get
}

func (e Estimate) Score() float64 { return e.Speed * e.Cores }

// estimate applies the model above. pCores are the performance cores among the Mac's
// cores; other is the CPUs the rest of the Mac uses; running, the jobs here now.
func estimate(sp *Speed, cores, pCores int, other float64, running int, critical bool) Estimate {
	if sp == nil || sp.Single <= 0 || cores <= 0 {
		return Estimate{}
	}
	worth := sp.All / sp.Single // the Mac's cores, in performance-core units
	eCores := cores - pCores
	eWorth := 1.0 // what one efficiency core is worth
	if eCores > 0 {
		eWorth = min(1, max(0, (worth-float64(pCores))/float64(eCores)))
	}
	other = min(other, float64(cores))
	used := min(other, float64(pCores)) + max(0, other-float64(pCores))*eWorth
	free := max(0, worth-used)
	e := Estimate{Speed: sp.Single, Cores: free / float64(running+1)}
	if critical {
		e.Cores = 0
	}
	return e
}

// minJobCores is the CPU one more job must get, in performance-core equivalents, for the
// Mac to take it: below that the Mac is full by CPU, and another job would only slow
// every running one and the owner's own work. It waits in GitHub's queue instead, for
// this Mac or another, or goes to GitHub's runners (fallback.go).
const minJobCores = 1.0

// cpuRoom: this Mac has the CPU for one more job of platform. One job may always run, so
// CI never stops; and while the load is not yet measured, the slot limits alone decide.
// While GitHub's runners can't take the platform's jobs (fallback.go), nothing else would
// run them: then the first job of each platform starts whatever the load, and only a
// second one of the same platform waits for the CPU.
func (c *Controller) cpuRoom(platform string) bool {
	running, _ := c.pool.Snapshot()
	return c.cpuRoomWith(c.cpuEstimate(), running, platform)
}

// cpuRoomWith is cpuRoom for an estimate and the jobs running per platform.
func (c *Controller) cpuRoomWith(e Estimate, running map[string]int, platform string) bool {
	n := 0
	for _, v := range running {
		n += v
	}
	c.load.mu.Lock()
	known := c.load.speed != nil && c.load.now.ok
	c.load.mu.Unlock()
	return n == 0 || !known || e.Cores >= minJobCores || (running[platform] == 0 && !c.githubTakes(platform))
}

// cpuEstimate is the estimate the CPU rule goes by: the one the pool knows, until this
// Mac's has moved by more than hysteresis (sticky). What the Mac tells GitHub and what it
// tells the pool so never disagree: a Mac the pool thinks has room always takes the job.
func (c *Controller) cpuEstimate() Estimate {
	c.coord.mu.Lock()
	published := c.coord.me.Estimate
	c.coord.mu.Unlock()
	return sticky(published, c.estimateNow())
}

// jobShare is the CPU a job that starts here now gets, in performance-core equivalents,
// and the jobs it shares it with: the cores left by the owner's work, shared by the jobs
// running (this one among them).
func (c *Controller) jobShare() (cores float64, others int) {
	c.load.mu.Lock()
	l, sp := c.load.now, c.load.speed
	c.load.mu.Unlock()
	running, _ := c.pool.Snapshot()
	n := 0
	for _, v := range running {
		n += v
	}
	return estimate(sp, c.cfg.cores, c.cfg.pCores, l.Other, max(0, n-1), l.Critical).Cores, max(0, n-1)
}

// estimateNow is the estimate for this Mac at this moment.
func (c *Controller) estimateNow() Estimate {
	c.load.mu.Lock()
	l, sp := c.load.now, c.load.speed
	c.load.mu.Unlock()
	running, _ := c.pool.Snapshot()
	n := 0
	for _, v := range running {
		n += v
	}
	return estimate(sp, c.cfg.cores, c.cfg.pCores, l.Other, n, l.Critical)
}
