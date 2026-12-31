package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestWallHolds(t *testing.T) {
	if err := wallHolds(wall); err != nil {
		t.Error(err)
	}
	if err := wallHolds("(version 1)(allow default)"); err == nil || !strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("a profile that lets everything through passes: %v", err)
	}
	if err := wallHolds("(version 1)(no such rule)"); err == nil {
		t.Error("a profile the sandbox refuses passes")
	}
	denied := func(args ...string) bool {
		out, _ := exec.Command(sandboxExec, append([]string{"-p", wall, "/usr/bin/nc", "-vz"}, args...)...).CombinedOutput()
		return bytes.Contains(out, []byte("Operation not permitted"))
	}
	if denied("-G", "1", "127.0.0.1", "53") {
		t.Error("a resolver on this Mac is out of reach")
	}
	if !denied("-u", "192.0.2.1", "5353") { // TEST-NET-1: reaches nothing
		t.Error("mDNS gets out")
	}
}

func TestSoftnetArgs(t *testing.T) {
	const dns = "--net-softnet-allow=out proto udp @host port 53,out proto tcp @host port 53"
	for allow, want := range map[string]string{"": dns, "10.0.0.0/8": dns + ",10.0.0.0/8"} {
		args, err := softnetArgs(allow)
		if err != nil || len(args) != 3 || args[0] != "--net-softnet" || args[1] != want {
			t.Fatalf("%q: %q %v", allow, args, err)
		}
		block := strings.Split(strings.TrimPrefix(args[2], "--net-softnet-block="), ",")
		own, _ := ownIPv4()
		for _, ip := range append(own, "127.0.0.1") {
			if !slices.Contains(block, "out "+ip+"/32") {
				t.Errorf("this Mac's %s is not blocked: %q", ip, block)
			}
		}
		if !slices.Contains(block, "out @host") || !slices.Contains(block, "out 224.0.0.0/4") {
			t.Errorf("the gateway or multicast is not blocked: %q", block)
		}
	}
}

// The guest is this Mac, with a gateway of the test's choosing: itself, or nowhere.
func TestSoftnetHolds(t *testing.T) {
	d := t.TempDir()
	tart := "#!/bin/sh\nshift 2\nPATH=" + d + ":$PATH exec \"$@\"\n"
	for gw, reaches := range map[string]bool{"127.0.0.1": true, "192.0.2.1": false} { // TEST-NET-1
		for out, tool := range map[string]string{"default via " + gw + " dev eth0 proto dhcp": "ip", "    gateway: " + gw: "route"} {
			for name, script := range map[string]string{"tart": tart, "ip": "#!/bin/sh\nexit 1\n", "route": "#!/bin/sh\nexit 1\n",
				tool: "#!/bin/sh\necho '" + out + "'\n"} {
				if err := os.WriteFile(filepath.Join(d, name), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := softnetHolds(context.Background(), &Config{BinDir: d}, "vm1"); (err != nil) != reaches {
				t.Errorf("gateway %s, from %s: %v", gw, tool, err)
			}
		}
	}
}

// netGuest is a guest as far as its network can tell: the frames it would send, by hand.
type netGuest struct {
	t      *testing.T
	out    io.Writer
	in     chan []byte
	ip, gw netip.Addr
	gwMAC  []byte
	port   uint16
}

var guestMAC = []byte{0x52, 0x54, 0, 0x12, 0x34, 0x56}

func newNetGuest(t *testing.T, conn io.ReadWriter, ip, gw string) *netGuest {
	g := &netGuest{t: t, out: conn, in: make(chan []byte, 1000), ip: netip.MustParseAddr(ip), gw: netip.MustParseAddr(gw), port: 40000}
	go func() {
		for {
			b := make([]byte, 4096)
			n, err := conn.Read(b)
			if err != nil {
				return
			}
			g.in <- b[:n]
		}
	}()
	for range 50 { // until the network is up, and knows the guest
		g.arp(1, make([]byte, 6), g.gw)
		if g.gwMAC != nil || g.next(200*time.Millisecond, func(f []byte) bool { return g.gwMAC != nil }) != nil {
			return g
		}
	}
	t.Fatal("the network does not answer")
	return nil
}

func (g *netGuest) send(to []byte, etherType uint16, payload ...[]byte) {
	f := binary.BigEndian.AppendUint16(append(bytes.Clone(to), guestMAC...), etherType)
	_, _ = g.out.Write(append(f, bytes.Join(payload, nil)...))
}

func (g *netGuest) arp(op byte, mac []byte, ip netip.Addr) {
	g.send([]byte{255, 255, 255, 255, 255, 255}, 0x0806, []byte{0, 1, 8, 0, 6, 4, 0, op}, guestMAC, g.ip.AsSlice(), mac, ip.AsSlice())
}

// next is the first frame within d that want accepts. It answers ARP meanwhile.
func (g *netGuest) next(d time.Duration, want func(f []byte) bool) []byte {
	for end := time.After(d); ; {
		select {
		case f := <-g.in:
			if len(f) >= 42 && f[12] == 8 && f[13] == 6 {
				if f[21] == 1 {
					g.arp(2, f[22:28], netip.AddrFrom4([4]byte(f[28:32])))
				} else {
					g.gwMAC = bytes.Clone(f[22:28])
				}
			}
			if want(f) {
				return f
			}
		case <-end:
			return nil
		}
	}
}

func checksum(b []byte) uint16 {
	var s uint32
	for i, c := range b {
		s += uint32(c) << (8 * (1 - i%2))
	}
	for s > 0xffff {
		s = s>>16 + s&0xffff
	}
	return ^uint16(s)
}

// tcp sends a segment from the guest's port to port of ip.
func (g *netGuest) tcp(from uint16, ip netip.Addr, port uint16, seq, ack uint32, flags byte, data string) {
	seg := binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(nil, from), port)
	seg = binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(seg, seq), ack)
	seg = append(append(seg, 5<<4, flags, 0xff, 0xff, 0, 0, 0, 0), data...)
	n := len(seg)
	binary.BigEndian.PutUint16(seg[16:], checksum(bytes.Join([][]byte{g.ip.AsSlice(), ip.AsSlice(), {0, 6, byte(n >> 8), byte(n)}, seg}, nil)))
	h := append([]byte{0x45, 0, byte((20 + n) >> 8), byte(20 + n), 0, 0, 0, 0, 64, 6, 0, 0}, append(g.ip.AsSlice(), ip.AsSlice()...)...)
	binary.BigEndian.PutUint16(h[10:], checksum(h))
	g.send(g.gwMAC, 0x0800, h, seg)
}

// connect is what opening port of ip comes to: "open", "refused", or "no answer".
func (g *netGuest) connect(ip string, port int) string {
	g.port++
	g.tcp(g.port, netip.MustParseAddr(ip), uint16(port), 1000, 0, 2, "")
	f := g.next(5*time.Second, func(f []byte) bool {
		return len(f) >= 54 && f[12] == 8 && f[13] == 0 && (f[23] == 1 && f[34] == 3 || // ICMP: unreachable
			f[23] == 6 && binary.BigEndian.Uint16(f[36:]) == g.port)
	})
	switch {
	case f == nil:
		return "no answer"
	case f[23] == 6 && f[47]&4 == 0: // not a reset
		return "open"
	}
	return "refused"
}

// thisMac listens on every address, and gives the port and one of this Mac's LAN addresses.
func thisMac(t *testing.T) (port int, lan string) {
	l, err := net.Listen("tcp4", ":0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			t.Errorf("the guest reached this Mac at %s", c.LocalAddr())
			_ = c.Close()
		}
	}()
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsGlobalUnicast() {
			return l.Addr().(*net.TCPAddr).Port, n.IP.String()
		}
	}
	t.Skip("this Mac has no network")
	return
}

// The Mac's own QEMU, with a job VM's network and wall, and the guest's end of it here.
func TestWindowsGuestCannotReachThisMac(t *testing.T) {
	const qemu = "/opt/homebrew/bin/qemu-system-aarch64"
	if !fileExists(qemu) {
		t.Skip("no QEMU")
	}
	port, lan := thisMac(t)
	l, err := net.Listen("tcp4", "127.0.0.1:0") // a free port for the controller's SSH
	if err != nil {
		t.Fatal(err)
	}
	ssh := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	d := shortDir(t)
	vm, qs := filepath.Join(d, "vm.sock"), filepath.Join(d, "qemu.sock")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: vm, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	bin, argv, err := walled(qemu, "-machine", "none", "-nodefaults", "-display", "none", "-netdev", qemuNet(ssh),
		"-netdev", "dgram,id=vm,local.type=unix,local.path="+qs+",remote.type=unix,remote.path="+vm,
		"-netdev", "hubport,id=h0,hubid=0,netdev=n0", "-netdev", "hubport,id=h1,hubid=0,netdev=vm")
	if err != nil {
		t.Fatal(err)
	}
	var said bytes.Buffer
	c := command(context.Background(), &said, bin, argv...)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = c.Process.Kill()
		if _ = c.Wait(); t.Failed() {
			t.Log(said.String())
		}
	}()
	g := newNetGuest(t, &toSock{conn, qs}, "10.0.2.15", "10.0.2.2")
	for _, ip := range []string{"10.0.2.2", lan} { // 10.0.2.2: QEMU's name for this Mac's loopback
		if got := g.connect(ip, port); got != "refused" {
			t.Errorf("%s: %s", ip, got)
		}
	}
	// IPv6: a router solicitation (RFC 4861), from fe80::1 to all routers, stays unanswered.
	src, dst := netip.MustParseAddr("fe80::1"), netip.MustParseAddr("ff02::2")
	rs := []byte{133, 0, 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(rs[2:], checksum(bytes.Join([][]byte{src.AsSlice(), dst.AsSlice(), {0, 8, 0, 58}, rs}, nil)))
	g.send([]byte{0x33, 0x33, 0, 0, 0, 2}, 0x86dd, []byte{0x60, 0, 0, 0, 0, 8, 58, 255}, src.AsSlice(), dst.AsSlice(), rs)
	if g.next(time.Second, func(f []byte) bool { return f[12] == 0x86 && f[13] == 0xdd }) != nil {
		t.Error("the guest is offered IPv6")
	}
	// The controller's SSH still gets in, and its replies out.
	in, err := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(ssh)))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	_, _ = in.Write([]byte("hello"))
	isSSH := func(f []byte) bool {
		return len(f) >= 54 && f[12] == 8 && f[13] == 0 && f[23] == 6 && binary.BigEndian.Uint16(f[36:]) == 22
	}
	syn := g.next(5*time.Second, isSSH)
	if syn == nil {
		t.Fatal("the controller's SSH does not reach the guest")
	}
	from, seq := binary.BigEndian.Uint16(syn[34:]), binary.BigEndian.Uint32(syn[38:])
	g.tcp(22, g.gw, from, 5000, seq+1, 0x12, "")
	if g.next(5*time.Second, func(f []byte) bool { return isSSH(f) && bytes.Contains(f[54:], []byte("hello")) }) == nil {
		t.Error("what the controller sends does not reach the guest")
	}
	g.tcp(22, g.gw, from, 5001, seq+1+5, 0x18, "SSH-2.0")
	_ = in.SetReadDeadline(time.Now().Add(5 * time.Second))
	b := make([]byte, 7)
	if _, err := io.ReadFull(in, b); err != nil || string(b) != "SSH-2.0" {
		t.Errorf("the guest's reply: %q %v", b, err)
	}
}

// toSock writes to the socket at path, and reads from anyone.
type toSock struct {
	*net.UnixConn
	path string
}

func (s *toSock) Write(b []byte) (int, error) {
	return s.WriteToUnix(b, &net.UnixAddr{Name: s.path, Net: "unixgram"})
}

// The installed gvproxy, started as for a VM behind a VPN, and the guest's end of it here.
func TestRelayGuestCannotReachThisMac(t *testing.T) {
	d := shortDir(t)
	cfg := &Config{BinDir: prefix + "/bin", StateDir: d}
	if !fileExists(gvproxyBin(cfg)) {
		t.Skip("no gvproxy")
	}
	port, lan := thisMac(t)
	t.Setenv("HOME", d)
	if err := os.MkdirAll(tartDir("vm1"), 0o755); err != nil {
		t.Fatal(err)
	}
	mac := net.HardwareAddr(guestMAC).String()
	if err := os.WriteFile(filepath.Join(tartDir("vm1"), "config.json"), []byte(`{"macAddress":"`+mac+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := startRelay(context.Background(), cfg, "vm1", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer r.stop()
	if got := newNetGuest(t, r.vm, relayDevice, relayGateway).connect(lan, port); got != "refused" {
		t.Errorf("%s: %s", lan, got)
	}
}
