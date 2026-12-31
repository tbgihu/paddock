package main

// The macOS VMs on this Mac that Paddock did not start: another program's (Tart run by its
// owner, UTM, VirtualBuddy). macOS runs two macOS VMs at a time and refuses a third, whoever
// started them, so each of theirs is one less for jobs. Linux and Windows guests don't count.
//
// No command tells which guest a VM runs, but its host process does. Virtualization.framework
// runs every VM in a process of its own, and the one of a macOS guest opens FairPlay's client
// in the kernel (it gives the guest its identity) within some 12 s of its start; the one of a
// Linux guest never does. The I/O registry names the process behind each client, to anyone.
// A VM too young to be seen, or missed, is caught where it matters: Tart says that macOS
// refused the VM (errVMLimit), and the platform is full for a while, not failing.

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// macVMLimit is how many macOS VMs macOS runs at a time, for the whole Mac.
const macVMLimit = 2

// errVMLimit: macOS refused one more macOS VM.
var errVMLimit = errors.New("macOS runs two macOS VMs at a time, and this Mac has two already")

// limitPause is how long macOS jobs have no room here after errVMLimit, until one tries again.
const limitPause = time.Minute

// otherMacVMs counts the macOS VMs of other users than this one. A variable: tests fake it.
var otherMacVMs = func() int {
	clients, err := exec.Command("/usr/sbin/ioreg", "-r", "-c", "com_apple_driver_FairPlayIOKitUserClient", "-d", "1", "-l", "-w0").Output()
	if err != nil || !strings.Contains(string(clients), "IOUserClientCreator") {
		return 0
	}
	procs, err := exec.Command("/bin/ps", "-axww", "-o", "pid=,uid=,comm=").Output()
	if err != nil {
		return 0
	}
	return countMacVMs(string(clients), string(procs), os.Getuid())
}

var clientPID = regexp.MustCompile(`"IOUserClientCreator" = "pid (\d+),`)

// countMacVMs is how many VM processes in procs (`ps -o pid=,uid=,comm=`), of other users than
// me, are behind one of clients (`ioreg -l`).
func countMacVMs(clients, procs string, me int) int {
	opened := map[string]bool{}
	for _, m := range clientPID.FindAllStringSubmatch(clients, -1) {
		opened[m[1]] = true
	}
	n := 0
	for _, line := range strings.Split(procs, "\n") {
		f := strings.Fields(line)
		if len(f) >= 3 && opened[f[0]] && f[1] != strconv.Itoa(me) &&
			strings.HasSuffix(line, "/com.apple.Virtualization.VirtualMachine") {
			n++
		}
	}
	return n
}

// saidSince reports whether log, if it is a file, holds text past its first from bytes.
func saidSince(log io.Writer, from int64, text string) bool {
	f, ok := log.(*os.File)
	if !ok {
		return false
	}
	r, err := os.Open(f.Name())
	if err != nil {
		return false
	}
	defer r.Close()
	b, _ := io.ReadAll(io.NewSectionReader(r, from, 64<<10))
	return strings.Contains(string(b), text)
}

func fileSize(log io.Writer) int64 {
	if f, ok := log.(*os.File); ok {
		if info, err := f.Stat(); err == nil {
			return info.Size()
		}
	}
	return 0
}
