package main

// Capacity metrics, so slot counts and VM sizes come from data:
//   - per job: the VM's peak memory on the host (what it really costs this Mac;
//     guest RAM is only backed once touched), the guest's own peak used memory
//     (what the job needs), boot time and duration -> metrics/jobs.jsonl
//   - per minute: host available memory, swap and load, VMs running
//     -> metrics/host.jsonl (what the rest of this Mac leaves us)
// `paddock capacity` turns both into a recommendation.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type JobMetric struct {
	TS           time.Time `json:"ts"`
	Host         string    `json:"host"`
	Repo         string    `json:"repo"`
	Job          string    `json:"job"`
	Platform     string    `json:"platform"`
	ConfiguredMB int       `json:"configured_mb"`
	HostPeakMB   int       `json:"host_peak_mb"`  // VM process RSS on this Mac
	GuestPeakMB  int       `json:"guest_peak_mb"` // used inside the guest (excl. cache)
	BootSec      float64   `json:"boot_s"`
	JobSec       float64   `json:"job_s"`
	Result       string    `json:"result"`
}

type HostMetric struct {
	TS          time.Time      `json:"ts"`
	AvailableMB int            `json:"available_mb"` // free + inactive + speculative + purgeable
	SwapUsedMB  int            `json:"swap_used_mb"`
	Load1       float64        `json:"load1"`
	VMs         map[string]int `json:"vms"`
}

var metricsMu sync.Mutex

func appendJSONL(path string, v any) {
	metricsMu.Lock()
	defer metricsMu.Unlock()
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	b, _ := json.Marshal(v)
	_, _ = f.Write(append(b, '\n'))
}

func metricsDir(cfg *Config) string { return filepath.Join(cfg.StateDir, "metrics") }

// rssMB of a process, or 0.
func rssMB(pid int) int {
	if pid <= 0 {
		return 0
	}
	out, err := exec.Command("/bin/ps", "-o", "rss=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0
	}
	kb, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	return kb / 1024
}

// guestUsedScript prints the guest's used memory in MB (page cache excluded, swap included:
// what the job needs).
var guestUsedScript = map[string]string{
	"linux": `awk '/^MemTotal:/{t=$2} /^MemAvailable:/{a=$2} /^SwapTotal:/{st=$2} /^SwapFree:/{sf=$2} END{print int((t-a+st-sf)/1024)}' /proc/meminfo`,
	// active + wired + compressor, as Activity Monitor's "Memory Used" roughly counts it
	"osx": `vm_stat | awk '/page size of/{ps=$8} /Pages active/{a=$3} /Pages wired/{w=$4} /occupied by compressor/{c=$5} END{print int((a+w+c)*ps/1048576)}'`,
	"win": `$o=Get-CimInstance Win32_OperatingSystem; [int](($o.TotalVisibleMemorySize-$o.FreePhysicalMemory)/1024)`,
}

// sampler records a VM's peaks while its job runs.
type sampler struct {
	hostPeak, guestPeak int
}

func (s *sampler) run(ctx context.Context, hostPID func() int, guest func(ctx context.Context) (int, error)) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for i := 0; ; i++ {
		if mb := rssMB(hostPID()); mb > s.hostPeak {
			s.hostPeak = mb
		}
		if i%2 == 0 && guest != nil { // guest probe every 10 s: it is a process in the VM
			gctx, cancel := context.WithTimeout(ctx, 8*time.Second)
			if mb, err := guest(gctx); err == nil && mb > s.guestPeak {
				s.guestPeak = mb
			}
			cancel()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func parseMB(b []byte) (int, error) { return strconv.Atoi(strings.TrimSpace(string(b))) }

// hostSampler appends a HostMetric every minute.
func (c *Controller) hostSampler(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		running, _ := c.pool.Snapshot()
		appendJSONL(filepath.Join(metricsDir(c.cfg), "host.jsonl"), HostMetric{
			TS: time.Now().UTC(), AvailableMB: hostAvailableMB(), SwapUsedMB: swapUsedMB(), Load1: load1(), VMs: running})
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func hostAvailableMB() int {
	out, err := exec.Command("/usr/bin/vm_stat").Output()
	if err != nil {
		return 0
	}
	pageSize, pages := 16384, 0
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		line := sc.Text()
		if strings.Contains(line, "page size of") {
			for _, f := range strings.Fields(line) {
				if n, err := strconv.Atoi(f); err == nil {
					pageSize = n
				}
			}
			continue
		}
		for _, k := range []string{"Pages free:", "Pages inactive:", "Pages speculative:", "Pages purgeable:"} {
			if strings.HasPrefix(line, k) {
				n, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(strings.TrimPrefix(line, k)), "."))
				pages += n
			}
		}
	}
	return pages * pageSize >> 20
}

func swapUsedMB() int {
	out, _ := exec.Command("/usr/sbin/sysctl", "-n", "vm.swapusage").Output()
	f := strings.Fields(string(out)) // total = X used = Y free = Z
	for i, w := range f {
		if w == "used" && i+2 < len(f) {
			v, _ := strconv.ParseFloat(strings.TrimSuffix(f[i+2], "M"), 64)
			return int(v)
		}
	}
	return 0
}

func load1() float64 {
	out, _ := exec.Command("/usr/sbin/sysctl", "-n", "vm.loadavg").Output()
	f := strings.Fields(strings.Trim(strings.TrimSpace(string(out)), "{}"))
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return v
}

// ------------------------------------------------------------------ report

func readJSONL[T any](path string, since time.Time, ts func(T) time.Time) []T {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []T
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var v T
		if json.Unmarshal(sc.Bytes(), &v) == nil && ts(v).After(since) {
			out = append(out, v)
		}
	}
	return out
}

func percentile(xs []int, p float64) int {
	if len(xs) == 0 {
		return 0
	}
	s := append([]int(nil), xs...)
	sort.Ints(s)
	return s[int(math.Ceil(p*float64(len(s))))-1]
}

// capacityReport summarises the last `days` of metrics and recommends, per
// platform, a VM size and how many fit this machine's memory budget.
func capacityReport(cfg *Config, days int) string {
	since := time.Now().AddDate(0, 0, -days)
	jobs := readJSONL(filepath.Join(metricsDir(cfg), "jobs.jsonl"), since, func(j JobMetric) time.Time { return j.TS })
	hosts := readJSONL(filepath.Join(metricsDir(cfg), "host.jsonl"), since, func(h HostMetric) time.Time { return h.TS })
	var b strings.Builder
	fmt.Fprintf(&b, "%s, last %d days: %d jobs, %d host samples. Budget %d GB guest RAM.\n\n",
		cfg.Host, days, len(jobs), len(hosts), cfg.MemoryBudgetGB)
	if len(hosts) > 0 {
		var avail, swap []int
		for _, h := range hosts {
			avail = append(avail, h.AvailableMB)
			swap = append(swap, h.SwapUsedMB)
		}
		fmt.Fprintf(&b, "Host available memory: median %.1f GB, worst 5%% %.1f GB, minimum %.1f GB; swap used max %.1f GB\n\n",
			gb(percentile(avail, .5)), gb(percentile(avail, .05)), gb(percentile(avail, 1.0/float64(len(avail)))), gb(percentile(swap, 1)))
	}
	fmt.Fprintf(&b, "%-8s %5s %22s %22s %9s %10s   %s\n", "platform", "jobs", "guest used p50/p95/max", "host cost p50/p95/max", "job p50", "configured", "recommendation")
	for _, name := range cfg.PlatformNames() {
		p := cfg.Platforms[name]
		var guest, host, dur []int
		for _, j := range jobs {
			if j.Platform == name {
				guest = append(guest, j.GuestPeakMB)
				host = append(host, j.HostPeakMB)
				dur = append(dur, int(j.JobSec))
			}
		}
		rec := "no data yet"
		if len(guest) >= 5 {
			// VM size: p95 of what jobs used, +30% and +1 GB for the guest OS's own
			// growth, rounded up to whole GB. Slots: the budget divided by what a VM
			// really costs this Mac at p95, never above the configured max.
			size := int(math.Ceil((float64(percentile(guest, .95))*1.3 + 1024) / 1024))
			cost := max(gb(percentile(host, .95)), 1)
			slots := int(float64(cfg.MemoryBudgetGB) / cost)
			rec = fmt.Sprintf("memory_gb %d, up to %d at once by memory (budget / p95 cost)", size, slots)
		} else if len(guest) > 0 {
			rec = fmt.Sprintf("need ≥5 jobs for a recommendation (have %d)", len(guest))
		}
		fmt.Fprintf(&b, "%-8s %5d %22s %22s %8ds %4d GB ×%d   %s\n", name, len(guest),
			triple(guest), triple(host), percentile(dur, .5), p.MemoryGB, p.Max, rec)
	}
	return b.String()
}

func gb(mb int) float64 { return float64(mb) / 1024 }

func triple(xs []int) string {
	if len(xs) == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f/%.1f/%.1f GB", gb(percentile(xs, .5)), gb(percentile(xs, .95)), gb(percentile(xs, 1)))
}

// trimJSONL drops records older than age (a minute sample a day is ~300 KB).
func trimJSONL(path string, age time.Duration) {
	keep := readJSONL(path, time.Now().Add(-age), func(m map[string]any) time.Time {
		t, _ := time.Parse(time.RFC3339Nano, fmt.Sprint(m["ts"]))
		return t
	})
	metricsMu.Lock()
	defer metricsMu.Unlock()
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return
	}
	for _, m := range keep {
		b, _ := json.Marshal(m)
		_, _ = f.Write(append(b, '\n'))
	}
	if f.Close() == nil {
		_ = os.Rename(tmp, path)
	}
}
