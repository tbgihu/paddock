package main

import (
	"sync"
	"syscall"
	"time"
)

// FreeDiskGB is the free space on the volume holding path.
func FreeDiskGB(path string) int {
	var s syscall.Statfs_t
	if syscall.Statfs(path, &s) != nil {
		return -1
	}
	return int(s.Bavail * uint64(s.Bsize) >> 30)
}

var freeDisk = FreeDiskGB // a variable: tests fill the disk

// Pool is the machine's capacity, shared by every scale set: at most Max VMs per
// platform, and at most the memory budget of guest RAM across all of them.
// Releasing a slot wakes every subscriber so a queued job anywhere starts at once.
type Pool struct {
	mu        sync.Mutex
	budgetGB  int
	usedGB    int
	running   map[string]int
	platforms map[string]*Platform
	subs      map[chan struct{}]struct{}
	others    int       // macOS VMs Paddock did not start (othervms.go)
	limited   time.Time // until then macOS has no room for one more, as it said itself
}

func NewPool(budgetGB int, platforms map[string]*Platform) *Pool {
	return &Pool{budgetGB: budgetGB, running: map[string]int{}, platforms: platforms,
		subs: map[chan struct{}]struct{}{}}
}

func (p *Pool) TryAcquire(platform string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	pl := p.platforms[platform]
	if pl == nil || p.running[platform] >= p.most(pl) || p.usedGB+pl.MemoryGB > p.budgetGB {
		return false
	}
	p.running[platform]++
	p.usedGB += pl.MemoryGB
	return true
}

// Take takes platform's place for a VM that runs already.
func (p *Pool) Take(platform string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.running[platform]++
	p.usedGB += p.platforms[platform].MemoryGB
}

// most is how many VMs of pl may run now: its Max, less, for macOS, what other programs' VMs
// leave of the two that macOS allows. p.mu held.
func (p *Pool) most(pl *Platform) int {
	if pl.RunnerOS != "osx" || p.others == 0 && !time.Now().Before(p.limited) {
		return pl.Max
	}
	if time.Now().Before(p.limited) {
		return 0
	}
	return min(pl.Max, max(0, macVMLimit-p.others))
}

// SetOthers notes how many macOS VMs other programs run, and says whether that is news.
func (p *Pool) SetOthers(n int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	changed := p.others != n
	p.others = n
	return changed
}

// Limited: macOS refused one more macOS VM, so there is no room for any until then.
func (p *Pool) Limited(until time.Time) {
	p.mu.Lock()
	p.limited = until
	p.mu.Unlock()
}

// OthersFill reports whether platform is full for the VMs of other programs: it would have
// room without them.
func (p *Pool) OthersFill(platform string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	pl := p.platforms[platform]
	return pl != nil && p.running[platform] >= p.most(pl) && p.running[platform] < pl.Max
}

func (p *Pool) Release(platform string) {
	p.mu.Lock()
	p.running[platform]--
	p.usedGB -= p.platforms[platform].MemoryGB
	p.mu.Unlock()
	p.Wake()
}

// Wake wakes every subscriber: room may have come for a job waiting for it.
func (p *Pool) Wake() {
	p.mu.Lock()
	subs := make([]chan struct{}, 0, len(p.subs))
	for c := range p.subs {
		subs = append(subs, c)
	}
	p.mu.Unlock()
	for _, c := range subs {
		select { // coalesce: one pending wake-up is enough
		case c <- struct{}{}:
		default:
		}
	}
}

// Free is how many more VMs of this platform could start right now.
func (p *Pool) Free(platform string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	pl := p.platforms[platform]
	if pl == nil {
		return 0
	}
	byCount := p.most(pl) - p.running[platform]
	byMem := (p.budgetGB - p.usedGB) / pl.MemoryGB
	return max(0, min(byCount, byMem))
}

func (p *Pool) Subscribe() chan struct{} {
	c := make(chan struct{}, 1)
	p.mu.Lock()
	p.subs[c] = struct{}{}
	p.mu.Unlock()
	return c
}

func (p *Pool) Unsubscribe(c chan struct{}) {
	p.mu.Lock()
	delete(p.subs, c)
	p.mu.Unlock()
}

func (p *Pool) Snapshot() (map[string]int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := make(map[string]int, len(p.running))
	for k, v := range p.running {
		r[k] = v
	}
	return r, p.usedGB
}
