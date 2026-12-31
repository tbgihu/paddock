package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// What ioreg and ps print, with a macOS guest of another user, one of ours, a Linux guest of
// another user (no FairPlay client) and macOS's own fairplayd.
const (
	fairPlayClients = `+-o com_apple_driver_FairPlayIOKitUserClient  <class com_apple_driver_FairPlayIOKitUserClient, id 0x1000011ba, !registered, !matched, active, busy 0, retain 5>
    {
      "IOUserClientCreator" = "pid 410, fairplayd"
    }

+-o com_apple_driver_FairPlayIOKitUserClient  <class com_apple_driver_FairPlayIOKitUserClient, id 0x10000a1ba, !registered, !matched, active, busy 0, retain 5>
    {
      "IOUserClientCreator" = "pid 53295, com.apple.Virtua"
    }

+-o com_apple_driver_FairPlayIOKitUserClient  <class com_apple_driver_FairPlayIOKitUserClient, id 0x10000a1bb, !registered, !matched, active, busy 0, retain 5>
    {
      "IOUserClientCreator" = "pid 6001, com.apple.Virtua"
    }
`
	vmProcess = "/System/Library/Frameworks/Virtualization.framework/Versions/A/XPCServices/com.apple.Virtualization.VirtualMachine.xpc/Contents/MacOS/com.apple.Virtualization.VirtualMachine"
)

func TestCountMacVMs(t *testing.T) {
	procs := fmt.Sprintf("  410     0 /usr/sbin/fairplayd\n53295   499 %s\n 6001   501 %s\n 6002   501 %s\n", vmProcess, vmProcess, vmProcess)
	if n := countMacVMs(fairPlayClients, procs, 499); n != 1 {
		t.Errorf("as the service: %d, want 1 (6001)", n)
	}
	if n := countMacVMs(fairPlayClients, procs, 0); n != 2 {
		t.Errorf("as a user without VMs: %d, want 2", n)
	}
	if n := countMacVMs("", procs, 499); n != 0 {
		t.Errorf("no clients: %d", n)
	}
}

// vmLimitMac is a controller with room for two macOS and two Ubuntu VMs.
func vmLimitMac(t *testing.T) *Controller {
	cfg := defaultConfig()
	cfg.StateDir, cfg.MinFreeDiskGB = t.TempDir(), 0
	cfg.Platforms = map[string]*Platform{"macos": {Max: 2, MemoryGB: 4, RunnerOS: "osx"}, "linux": {Max: 2, MemoryGB: 4, RunnerOS: "linux"}}
	c := &Controller{cfg: cfg, log: slog.New(slog.DiscardHandler), dirty: make(chan struct{}, 1), pool: NewPool(32, cfg.Platforms)}
	c.offline.proven = map[string]bool{"macos": true, "linux": true}
	return c
}

func TestOtherMacVMsTakeRoom(t *testing.T) {
	old := otherMacVMs
	t.Cleanup(func() { otherMacVMs = old })
	c := vmLimitMac(t)
	for _, x := range []struct {
		others, free int
		why          string
	}{{0, 2, ""}, {1, 1, ""}, {2, 0, "other macOS VMs"}, {3, 0, "other macOS VMs"}, {0, 2, ""}} {
		otherMacVMs = func() int { return x.others }
		c.countOthers()
		if free, why := c.room("macos"); free != x.free || why != x.why {
			t.Errorf("%d others: room %d (%q), want %d (%q)", x.others, free, why, x.free, x.why)
		}
		if free, _ := c.room("linux"); free != 2 {
			t.Errorf("%d others: %d Ubuntu VMs, want 2", x.others, free)
		}
	}
	otherMacVMs = func() int { return 1 }
	c.countOthers()
	if !c.pool.TryAcquire("macos") || c.pool.TryAcquire("macos") {
		t.Error("beside one other macOS VM there is room for exactly one")
	}
	if _, why := c.room("macos"); why != "other macOS VMs" {
		t.Errorf("why %q", why)
	}
}

// Tart's own refusal is a full Mac, not a platform that fails.
func TestVMLimitIsFull(t *testing.T) {
	c := vmLimitMac(t)
	o := c.cannotStart("macos", "r", time.Now(), fmt.Errorf("boot: tart run: %w", errVMLimit))
	if d := time.Until(o.Until); d <= 0 || d > limitPause {
		t.Errorf("tries again in %v", d)
	}
	if len(c.offline.m) != 0 {
		t.Errorf("marked as failing: %v", c.offline.m)
	}
	if free, why := c.room("macos"); free != 0 || why != "other macOS VMs" {
		t.Errorf("room %d (%q)", free, why)
	}
	c.pool.Limited(time.Now())
	if free, _ := c.room("macos"); free != 2 {
		t.Errorf("room %d once the pause is over", free)
	}
}

func TestTartSaysTheLimit(t *testing.T) {
	oldKeys := unlockKeychain
	unlockKeychain = func() error { return nil }
	t.Cleanup(func() { unlockKeychain = oldKeys })
	cfg := defaultConfig()
	cfg.BinDir, cfg.Nice = t.TempDir(), 0
	cfg.Softnet = false
	script := "#!/bin/bash\n[ \"$1\" = run ] && { echo 'The number of VMs exceeds the system limit' >&2; }\nexit 1\n"
	if err := os.WriteFile(filepath.Join(cfg.BinDir, "tart"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(t.TempDir(), "job.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := tartBoot(t.Context(), cfg, "vm", f); !errors.Is(err, errVMLimit) {
		t.Errorf("got %v", err)
	}
}
