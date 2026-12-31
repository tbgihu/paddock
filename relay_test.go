package main

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestTartNetFor(t *testing.T) {
	for _, tc := range []struct {
		softnet bool
		tunnel  string
		want    tartNet
	}{
		{true, "", netSoftnet},
		{false, "", netShared},
		{true, "utun4", netRelay},
		{false, "ipsec0", netRelay}, // no VPN lets a vmnet bridge through: softnet or not
	} {
		if got := tartNetFor(&Config{Softnet: tc.softnet}, tc.tunnel); got != tc.want {
			t.Errorf("softnet %v, tunnel %q: %v, want %v", tc.softnet, tc.tunnel, got, tc.want)
		}
	}
}

// scutilDNS is `scutil --dns` on a Mac with a full-tunnel VPN (utun4: its company search
// domain, a split domain), Tailscale's MagicDNS, and the home network's resolver.
const scutilDNS = `DNS configuration

resolver #1
  search domain[0] : corp.example
  search domain[1] : Eng.Corp.Example.
  nameserver[0] : 10.0.0.53
  if_index : 23 (utun4)
  flags    : Request A records
  reach    : 0x00000003 (Reachable,Transient Connection)

resolver #2
  domain   : local
  options  : mdns
  timeout  : 5

resolver #3
  domain   : intranet.example.org
  nameserver[0] : 10.0.0.53
  if_index : 23 (utun4)
  flags    : Supplemental, Request A records

resolver #4
  domain   : tail1234.ts.net
  nameserver[0] : 100.100.100.100
  if_index : 25 (utun6)

resolver #5
  domain   : github.com
  nameserver[0] : 10.0.0.53

resolver #6
  domain   : actions.githubusercontent.com
resolver #7
  domain   : com
resolver #8
  domain   : bad name;rm
resolver #9
  domain   : corp

DNS configuration (for scoped queries)

resolver #1
  search domain[0] : lan
  search domain[1] : home.example.net
  nameserver[0] : 192.168.1.1
  if_index : 7 (en0)
  flags    : Scoped, Request A records
`

func TestBlockedZones(t *testing.T) {
	got := blockedZones([]byte(scutilDNS))
	for _, z := range []string{"local", "home.arpa", "internal", "lan", "10.in-addr.arpa", "16.172.in-addr.arpa",
		"31.172.in-addr.arpa", "64.100.in-addr.arpa", "127.100.in-addr.arpa", "168.192.in-addr.arpa",
		"254.169.in-addr.arpa", "corp.example", "eng.corp.example", "intranet.example.org", "tail1234.ts.net", "corp"} {
		if !slices.Contains(got, z) {
			t.Errorf("%s is not blocked: %v", z, got)
		}
	}
	for _, z := range []string{"github.com", "actions.githubusercontent.com", "com", "bad name;rm", "home.example.net",
		"15.172.in-addr.arpa", "128.100.in-addr.arpa"} {
		if slices.Contains(got, z) {
			t.Errorf("%s is blocked: %v", z, got)
		}
	}
	if n := len(got); n != len(slices.Compact(slices.Sorted(slices.Values(got)))) {
		t.Errorf("duplicates: %v", got)
	}
	if b := blockedZones(nil); len(b) != len(localZones) {
		t.Errorf("no scutil: %v", b)
	}
}

func TestGvproxyConfig(t *testing.T) {
	b, err := gvproxyConfig("/tmp/n/gv.sock", "52:54:00:AB:cd:01", []string{"local", "corp.example"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(string(b), "\t\n") {
		t.Error("not one compact line")
	}
	var c struct {
		Listen   []string `json:"listen"`
		Services string   `json:"services"`
		Forwards []any    `json:"forwards"`
		Stack    struct {
			Subnet, GatewayIP, DeviceIP, HostIP string
			NAT                                 map[string]string `json:"nat"`
			DNS                                 []struct {
				Name      string
				Records   []any
				Protected bool
			} `json:"dns"`
			Leases   map[string]string `json:"dhcpStaticLeases"`
			Forwards map[string]string `json:"forwards"`
			Search   []string          `json:"dnsSearchDomains"`
		} `json:"stack"`
		Interfaces struct{ Vfkit string } `json:"interfaces"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	s := c.Stack
	if c.Interfaces.Vfkit != "unixgram:///tmp/n/gv.sock" || s.Subnet != relaySubnet || s.GatewayIP != relayGateway {
		t.Errorf("socket or addresses: %s", b)
	}
	if s.Leases[relayDevice] != "52:54:00:ab:cd:01" || len(s.Leases) != 1 {
		t.Errorf("lease: %v", s.Leases)
	}
	if s.NAT[s.HostIP] != "192.0.2.1" || len(s.NAT) != 1 {
		t.Errorf("hostIP must lead to TEST-NET, not loopback: %v", s.NAT)
	}
	if len(c.Listen) != 0 || c.Services != "" || len(c.Forwards) != 0 || len(s.Forwards) != 0 || len(s.Search) != 0 {
		t.Errorf("an API, a forward or a search domain: %s", b)
	}
	if len(s.DNS) != 2 || s.DNS[0].Name != "local." || s.DNS[1].Name != "corp.example." ||
		len(s.DNS[1].Records) != 0 || !s.DNS[1].Protected {
		t.Errorf("zones: %+v", s.DNS)
	}
	if _, err := gvproxyConfig("/tmp/n/gv.sock", "nope", nil); err == nil {
		t.Error("a bad MAC address")
	}
}

func TestTartMAC(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TART_HOME", "")
	dir := filepath.Join(home, ".tart", "vms", "vm1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"version":1,"macAddress":"7E:A1:00:00:00:02"}`), 0o644)
	if mac, err := tartMAC("vm1"); err != nil || mac != "7e:a1:00:00:00:02" {
		t.Errorf("%q %v", mac, err)
	}
	_ = os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"version":1}`), 0o644)
	if _, err := tartMAC("vm1"); err == nil {
		t.Error("no MAC address")
	}
}

// shortDir is a temporary directory with a short path: a Unix socket's is at most 103
// bytes, and the test's own temporary directory is deep.
func shortDir(t *testing.T) string {
	d, err := os.MkdirTemp("/tmp", "pdk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

// TestDialRelay plays gvproxy: it listens late, as gvproxy may, and must get vfkit's
// handshake from the VM's bound socket, then exchange frames with whoever holds it.
func TestDialRelay(t *testing.T) {
	d := shortDir(t)
	gv, vm := filepath.Join(d, "gv.sock"), filepath.Join(d, "vm.sock")
	got := make(chan *os.File, 1)
	go func() {
		f, err := dialRelay(context.Background(), vm, gv, make(chan struct{}))
		if err != nil {
			t.Error(err)
		}
		got <- f
	}()
	time.Sleep(200 * time.Millisecond) // the VM's end waits for gvproxy
	l, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: gv, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_ = l.SetDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 2048)
	n, from, err := l.ReadFromUnix(buf)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf[:n]) != "VFKT" || from == nil || from.Name != vm {
		t.Fatalf("handshake %q from %v", buf[:n], from)
	}
	f := <-got
	if f == nil {
		t.FailNow()
	}
	defer f.Close()
	if fd := int(f.Fd()); func() bool {
		flags, _ := fcntl(fd)
		return flags&syscall.FD_CLOEXEC == 0
	}() {
		t.Error("the VM's end must not leak into every child: only tart's ExtraFiles")
	}
	frame := []byte("an ethernet frame")
	if _, err := l.WriteToUnix(frame, from); err != nil {
		t.Fatal(err)
	}
	if n, err := f.Read(buf); err != nil || string(buf[:n]) != string(frame) {
		t.Errorf("frame to the VM: %q %v", buf[:n], err)
	}
	if _, err := f.Write([]byte("reply")); err != nil {
		t.Fatal(err)
	}
	if n, _, err := l.ReadFromUnix(buf); err != nil || string(buf[:n]) != "reply" {
		t.Errorf("frame from the VM: %q %v", buf[:n], err)
	}
}

func fcntl(fd int) (int, error) {
	r, _, e := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
	if e != 0 {
		return 0, e
	}
	return int(r), nil
}

func TestDialRelayGvproxyGone(t *testing.T) {
	d := shortDir(t)
	gone := make(chan struct{})
	close(gone)
	start := time.Now()
	if _, err := dialRelay(context.Background(), filepath.Join(d, "vm.sock"), filepath.Join(d, "gv.sock"), gone); err == nil ||
		!strings.Contains(err.Error(), "exited") || time.Since(start) > 5*time.Second {
		t.Errorf("%v after %s", err, time.Since(start))
	}
}

// TestReapRelays: a crash leaves gvproxy processes and their directories; cleanup ends
// the job VMs' and removes theirs, and leaves others (maintain's) alone.
func TestReapRelays(t *testing.T) {
	d := shortDir(t)
	cfg := &Config{StateDir: d, BinDir: d}
	bin := filepath.Join(d, "gvproxy")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nwhile :; do sleep 1; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := func(name string) *exec.Cmd {
		dir := filepath.Join(relayRoot(cfg), name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		c := exec.Command(bin, "-config", filepath.Join(dir, "gvproxy.yaml"))
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Process.Kill(); _, _ = c.Process.Wait() })
		return c
	}
	job, base := start(jobPrefix+"linux-abc"), start("paddock-base-ubuntu-next")
	time.Sleep(100 * time.Millisecond)
	exited := make(chan error, 1)
	go func() { _, err := job.Process.Wait(); exited <- err }()
	reapRelays(cfg, func(n string) bool { return strings.HasPrefix(n, jobPrefix) })
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Error("the job VM's gvproxy is still running")
	}
	if _, err := os.Stat(filepath.Join(relayRoot(cfg), jobPrefix+"linux-abc")); !os.IsNotExist(err) {
		t.Error("its directory is still there")
	}
	if err := base.Process.Signal(syscall.Signal(0)); err != nil {
		t.Error("another VM's gvproxy was ended")
	}
	if _, err := os.Stat(filepath.Join(relayRoot(cfg), "paddock-base-ubuntu-next")); err != nil {
		t.Error("another VM's directory was removed")
	}
}
