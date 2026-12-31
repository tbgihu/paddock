package main

import (
	"encoding/binary"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
)

// Hardware is what Paddock sizes itself from, so a Mac needs no configuration.
type Hardware struct {
	Name   string // this Mac's local host name, lowercased: names its scale sets
	MemGB  int
	Cores  int    // logical CPUs (hw.ncpu), performance and efficiency cores together
	PCores int    // of which performance cores (hw.perflevel0.logicalcpu)
	Chip   string // machdep.cpu.brand_string: a measured speed belongs to one chip
	Laptop bool   // has a battery: serves only while its owner is at it
}

func detectHardware() Hardware {
	h := Hardware{Name: "mac", MemGB: 16, Cores: 8}
	if b, err := syscall.Sysctl("hw.memsize"); err == nil {
		raw := []byte(b + "\x00\x00\x00\x00\x00\x00\x00\x00")[:8] // Sysctl drops trailing NULs
		h.MemGB = int(binary.LittleEndian.Uint64(raw) >> 30)
	}
	if n, err := syscall.SysctlUint32("hw.ncpu"); err == nil {
		h.Cores = int(n)
	}
	h.PCores = h.Cores // one kind of core, unless the chip says otherwise
	if n, err := syscall.SysctlUint32("hw.perflevel0.logicalcpu"); err == nil && int(n) <= h.Cores {
		h.PCores = int(n)
	}
	h.Chip, _ = syscall.Sysctl("machdep.cpu.brand_string")
	if out, err := exec.Command("/usr/sbin/scutil", "--get", "LocalHostName").Output(); err == nil {
		if n := hostName(string(out)); n != "" {
			h.Name = n
		}
	}
	out, _ := exec.Command("/usr/bin/pmset", "-g", "batt").Output()
	h.Laptop = strings.Contains(string(out), "InternalBattery")
	return h
}

var nonName = regexp.MustCompile(`[^a-z0-9]+`)

// hostName makes a scale-set-safe name of a Mac's name: "Jane's Mac-mini 2" -> "jane-s-mac-mini-2".
func hostName(s string) string {
	n := strings.Trim(nonName.ReplaceAllString(strings.ToLower(strings.TrimSpace(s)), "-"), "-")
	if len(n) > 24 {
		n = strings.TrimRight(n[:24], "-")
	}
	return n
}

// sizeFor picks the limits for a Mac: half its memory for VMs on a desktop, three eighths
// on a laptop (whose owner works on it, and which is available only once they say so),
// and as many VMs per platform as that memory holds. macOS guests are at most 2 per Mac (Apple's licence), Windows 2, Ubuntu 8.
//
// CPU is not divided up: every VM but Windows gets all of the Mac's cores as vCPUs (Config.VCPUs),
// and the host's scheduler shares them among the VMs that are busy, behind the owner's
// own work (nice). A job alone has the whole Mac; two share it. Windows gets windowsVCPUs:
// it sees no hypervisor under QEMU and HVF, so it waits on a descheduled vCPU as on real
// hardware. Measured on a busy M4 Pro and M4 Max, 4 vCPUs came up in 19 to 60 s every
// time; all the cores took up to 691 s, or never in 20 min while burning 87 CPU minutes. Memory can't be shared
// that way (a VM's memory is fixed at boot), so memory is what limits how many run.
//
// An Ubuntu VM gets 8 GB, as GitHub's standard Linux runner for private repositories
// has (2 vCPUs, 8 GB): build tools start a worker per vCPU, and with all of a Mac's cores
// 4 GB runs out. A Mac whose budget would then hold fewer than 3 gives them 4 GB, so it
// still runs several small jobs at once. Every value can be overridden in config.json.
// windowsVCPUs is a Windows VM's vCPU count, for jobs and for the image's smoke test alike.
const windowsVCPUs = 4

func sizeFor(h Hardware, c *Config) {
	c.Host, c.cores, c.pCores, c.laptop = h.Name, h.Cores, h.Cores, h.Laptop
	if h.PCores > 0 && h.PCores < h.Cores {
		c.pCores = h.PCores
	}
	c.MemoryBudgetGB, c.Nice, c.Available = h.MemGB/2, 10, true
	if h.Laptop {
		c.MemoryBudgetGB, c.Nice, c.Available = h.MemGB*3/8, 15, false
	}
	linuxMem := 4
	if c.MemoryBudgetGB >= 3*8 {
		linuxMem = 8
	}
	fit := func(mem, cap int) int { return max(1, min(cap, c.MemoryBudgetGB/mem)) }
	for name, p := range c.Platforms {
		switch name {
		case "macos":
			p.MemoryGB, p.Max = 8, fit(8, 2)
		case "linux":
			p.MemoryGB, p.Max = linuxMem, fit(linuxMem, 8)
		case "windows":
			p.MemoryGB, p.Max, p.CPU = 8, fit(8, 2), min(windowsVCPUs, h.Cores)
		}
	}
}
