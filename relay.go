package main

// The VPN-safe network. While a VPN's tunnel carries this Mac's route to GitHub, a Tart
// VM is not put behind Softnet: a vmnet bridge's traffic is forwarded by the kernel, and
// most VPNs drop that (a filter on every interface but the tunnel, or a source address
// the tunnel did not assign). Each such VM gets its own gvproxy (containers/
// gvisor-tap-vsock) instead, a user-mode network stack on the other end of the datagram
// socket Tart hands Virtualization.framework (`tart run --net-fd`): every connection of
// the guest becomes a socket of gvproxy, a process of the `paddock` user, which reaches
// GitHub the way this Mac's own apps do, under any VPN that lets them, and is held to the
// same rules as the Windows VMs' QEMU: no services of this Mac (wall), no local network
// (the pf anchor). The guest's name lookups go to gvproxy, which answers them through
// macOS's resolver, less the names only a local network or the VPN knows (blockedZones).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A gvproxy's own network, the same for each VM (each is alone on its own).
const (
	relaySubnet  = "192.168.127.0/24"
	relayGateway = "192.168.127.1" // gvproxy: DHCP, DNS, the route out
	relayDevice  = "192.168.127.2" // the guest
	relayHost    = "192.168.127.254"
	// gvproxy maps relayHost to this Mac's loopback unless told otherwise: map it to
	// TEST-NET-1 (RFC 5737), which reaches nothing. wall blocks loopback anyway.
	relayHostTarget = "192.0.2.1"
	// maxSockPath: a Unix socket's path is at most 104 bytes on macOS, a NUL included.
	maxSockPath = 103
	// relayWait bounds how long gvproxy may take to listen on its socket.
	relayWait = 30 * time.Second
)

// tartNet is how a Tart VM reaches the network.
type tartNet int

const (
	netShared  tartNet = iota // Virtualization.framework's own NAT (softnet off)
	netSoftnet                // Softnet: vmnet, filtered to the internet only
	netRelay                  // the VPN-safe network: a gvproxy of its own
)

// tartNetFor picks a VM's network at its boot: the VPN-safe one while tunnel (the
// interface GitHub's route takes, githubTunnel) is a VPN's, else as configured. A VM
// keeps the network it booted with: one whose VPN comes up mid-job is the connect
// limit's to catch (connectWait).
func tartNetFor(cfg *Config, tunnel string) tartNet {
	switch {
	case tunnel != "":
		return netRelay
	case cfg.Softnet:
		return netSoftnet
	}
	return netShared
}

func gvproxyBin(cfg *Config) string { return filepath.Join(cfg.BinDir, "gvproxy") }

// relayRoot holds one directory per VM with a VPN-safe network: its gvproxy's
// configuration and both ends' sockets. A directory is there for as long as its gvproxy
// may run, so one left by a crash names a gvproxy to end (reapRelays).
func relayRoot(cfg *Config) string { return filepath.Join(cfg.StateDir, "net") }

// relay is one VM's gvproxy.
type relay struct {
	cmd  *exec.Cmd
	vm   *os.File // the VM's end, for tart as fd 3; closed here once tart has it
	dir  string
	gone chan struct{} // closed once gvproxy has exited
}

// startRelay starts the VPN-safe network of the Tart VM name: its gvproxy, and the
// socket tart takes as --net-fd=3 (relay.vm), already bound to gvproxy.
func startRelay(ctx context.Context, cfg *Config, name string, log io.Writer) (*relay, error) {
	reapRelays(cfg, func(n string) bool { return n == name }) // a crashed run's, of this name
	dir := filepath.Join(relayRoot(cfg), name)
	gvSock, vmSock := filepath.Join(dir, "gv.sock"), filepath.Join(dir, "vm.sock")
	if len(gvSock) > maxSockPath {
		return nil, fmt.Errorf("socket path %s is longer than macOS allows", gvSock)
	}
	mac, err := tartMAC(name)
	if err != nil {
		return nil, err
	}
	scutil, _ := exec.CommandContext(ctx, "/usr/sbin/scutil", "--dns").Output()
	conf, err := gvproxyConfig(gvSock, mac, blockedZones(scutil))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	yaml := filepath.Join(dir, "gvproxy.yaml")
	if err := os.WriteFile(yaml, conf, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	bin, argv, err := walled(gvproxyBin(cfg), "-config", yaml)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	bin, argv = niced(cfg, bin, argv...)
	// Not tied to ctx: it goes with its VM (relay.stop).
	r := &relay{cmd: command(context.WithoutCancel(ctx), log, bin, argv...), dir: dir, gone: make(chan struct{})}
	if err := r.cmd.Start(); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("gvproxy: %w", err)
	}
	go func() { _ = r.cmd.Wait(); close(r.gone) }()
	r.vm, err = dialRelay(ctx, vmSock, gvSock, r.gone)
	if err != nil {
		r.stop()
		return nil, fmt.Errorf("gvproxy: %w", err)
	}
	return r, nil
}

// dialRelay makes the VM's end of the network: a datagram socket bound to local and
// connected to gvproxy's, remote, as Tart's --net-fd requires (a connected datagram Unix
// socket: Network/NetworkFD.swift). gvproxy takes the sender of the first datagram it
// gets for its peer (transport.AcceptVfkit), so it must come from a bound address; vfkit's
// "VFKT", which gvproxy reads and drops, is that datagram, sent here so that gvproxy has
// its peer before the guest sends a frame. It waits until gvproxy listens, for at most
// relayWait, or until gone is closed (gvproxy exited) or ctx ends.
func dialRelay(ctx context.Context, local, remote string, gone <-chan struct{}) (*os.File, error) {
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_DGRAM, 0)
	if err != nil {
		return nil, err
	}
	syscall.CloseOnExec(fd)
	f := os.NewFile(uintptr(fd), local)
	fail := func(err error) (*os.File, error) { _ = f.Close(); return nil, err }
	_ = os.Remove(local)
	if err := syscall.Bind(fd, &syscall.SockaddrUnix{Name: local}); err != nil {
		return fail(fmt.Errorf("bind %s: %w", local, err))
	}
	// The buffers Tart gives Softnet's socket, for the same frames.
	for _, opt := range []int{syscall.SO_SNDBUF, syscall.SO_RCVBUF} {
		if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, opt, 1<<20); err != nil {
			return fail(err)
		}
	}
	deadline := time.Now().Add(relayWait)
	for {
		err := syscall.Connect(fd, &syscall.SockaddrUnix{Name: remote})
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.ENOENT) && !errors.Is(err, syscall.ECONNREFUSED) {
			return fail(fmt.Errorf("connect %s: %w", remote, err))
		}
		if time.Now().After(deadline) {
			return fail(fmt.Errorf("not listening on %s after %s", remote, relayWait))
		}
		select {
		case <-gone:
			return fail(errors.New("exited before it listened (see the VM's log)"))
		case <-ctx.Done():
			return fail(context.Cause(ctx))
		case <-time.After(50 * time.Millisecond):
		}
	}
	if _, err := syscall.Write(fd, []byte("VFKT")); err != nil {
		return fail(fmt.Errorf("handshake: %w", err))
	}
	return f, nil
}

// handedOff closes this process's copy of the VM's end, once tart has its own.
func (r *relay) handedOff() {
	if r != nil && r.vm != nil {
		_ = r.vm.Close()
		r.vm = nil
	}
}

// stop ends gvproxy and removes its directory. Safe on a nil relay.
func (r *relay) stop() {
	if r == nil {
		return
	}
	r.handedOff()
	if r.cmd.Process != nil {
		_ = r.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-r.gone:
		case <-time.After(10 * time.Second):
			_ = r.cmd.Process.Kill()
			<-r.gone
		}
	}
	_ = os.RemoveAll(r.dir)
}

// reapRelays ends the gvproxy of each VM whose name match accepts, left by a crash or a
// power cut, and removes its directory: no VM is on its other end any more.
func reapRelays(cfg *Config, match func(name string) bool) {
	root := relayRoot(cfg)
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if !e.IsDir() || !match(e.Name()) {
			continue
		}
		dir := filepath.Join(root, e.Name())
		_ = exec.Command("/usr/bin/pkill", "-KILL", "-U", strconv.Itoa(os.Getuid()), "-f",
			"gvproxy -config "+regexp.QuoteMeta(filepath.Join(dir, "gvproxy.yaml"))+"$").Run()
		_ = os.RemoveAll(dir)
	}
}

// tartMAC is the MAC address of the Tart VM name, from its configuration: gvproxy leases
// relayDevice to it.
func tartMAC(name string) (string, error) {
	b, err := os.ReadFile(filepath.Join(tartDir(name), "config.json"))
	if err != nil {
		return "", err
	}
	var c struct {
		MAC string `json:"macAddress"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return "", fmt.Errorf("%s's configuration: %w", name, err)
	}
	hw, err := net.ParseMAC(c.MAC)
	if err != nil || len(hw) != 6 {
		return "", fmt.Errorf("%s has no MAC address in its configuration", name)
	}
	return hw.String(), nil
}

// gvproxyConfig is a VM's gvproxy configuration: its socket, the guest's lease, and an
// empty zone, which gvproxy answers with NXDOMAIN (services/dns: addLocalAnswers), for
// each of zones. With a configuration file, gvproxy adds none of its defaults (no port
// forward, no zone, no lease, no search domain) and serves no API unless one is named.
// It is JSON, which is YAML too: gvproxy reads it with yaml.v3.
func gvproxyConfig(gvSock, mac string, zones []string) ([]byte, error) {
	type zone struct {
		Name      string `json:"name"`
		Protected bool   `json:"protected"`
	}
	type stack struct {
		MTU       int               `json:"mtu"`
		Subnet    string            `json:"subnet"`
		GatewayIP string            `json:"gatewayIP"`
		DeviceIP  string            `json:"deviceIP"`
		HostIP    string            `json:"hostIP"`
		NAT       map[string]string `json:"nat"`
		DNS       []zone            `json:"dns,omitempty"`
		Leases    map[string]string `json:"dhcpStaticLeases"`
	}
	var c struct {
		Stack      stack `json:"stack"`
		Interfaces struct {
			Vfkit string `json:"vfkit"`
		} `json:"interfaces"`
	}
	hw, err := net.ParseMAC(mac)
	if err != nil || len(hw) != 6 {
		return nil, fmt.Errorf("bad MAC address %q", mac)
	}
	mac = hw.String() // as gvproxy's DHCP server writes the client's: lower case
	c.Stack = stack{MTU: 1500, Subnet: relaySubnet, GatewayIP: relayGateway, DeviceIP: relayDevice,
		HostIP: relayHost, NAT: map[string]string{relayHost: relayHostTarget},
		Leases: map[string]string{relayDevice: mac}}
	for _, z := range zones {
		c.Stack.DNS = append(c.Stack.DNS, zone{Name: z + ".", Protected: true})
	}
	c.Interfaces.Vfkit = "unixgram://" + gvSock
	return json.Marshal(c) // compact: YAML allows no tabs, and needs no indentation here
}

// localZones are names only a local network knows: mDNS, the home network's, and the
// reverse zones of private, link-local and CGNAT addresses.
var localZones = func() []string {
	z := []string{"local", "home.arpa", "internal", "lan", "10.in-addr.arpa", "168.192.in-addr.arpa",
		"254.169.in-addr.arpa"}
	for i := 16; i <= 31; i++ {
		z = append(z, strconv.Itoa(i)+".172.in-addr.arpa")
	}
	for i := 64; i <= 127; i++ {
		z = append(z, strconv.Itoa(i)+".100.in-addr.arpa")
	}
	return z
}()

// keepZones are names a job needs, whoever resolves them: GitHub's, and the storage its
// artifacts and caches use. A zone at, above or under one of them is never blocked: not
// even a VPN's that takes all of .com.
var keepZones = []string{"github.com", "githubusercontent.com", "ghcr.io", "githubassets.com",
	"blob.core.windows.net"}

var zoneNameRe = regexp.MustCompile(`^[a-z0-9_]([a-z0-9_-]*[a-z0-9_])?(\.[a-z0-9_]([a-z0-9_-]*[a-z0-9_])?)*$`)

// blockedZones are the names a guest on the VPN-safe network may not look up: those only
// a local network or a VPN knows. They are localZones, each domain macOS sends to a
// resolver of its own (scutil --dns: "domain", the split DNS of a VPN, Tailscale's
// MagicDNS, mDNS), and the search domains of a resolver on a tunnel (a full tunnel's
// company domain), less keepZones. The pf anchor keeps the guest off private addresses
// anyway: this keeps it from learning a company's names, and off those on public ones.
// A zone blocks the names under it, not the zone's own name.
func blockedZones(scutil []byte) []string {
	var out []string
	add := func(z string) {
		z = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(z)), ".")
		if !zoneNameRe.MatchString(z) {
			return
		}
		for _, k := range keepZones {
			if z == k || strings.HasSuffix(k, "."+z) || strings.HasSuffix(z, "."+k) {
				return
			}
		}
		if !slices.Contains(out, z) {
			out = append(out, z)
		}
	}
	for _, z := range localZones {
		add(z)
	}
	for _, block := range strings.Split(string(scutil), "resolver #") {
		var search []string
		tunnel := false
		for _, l := range strings.Split(block, "\n") {
			k, v, ok := strings.Cut(l, ":")
			if !ok {
				continue
			}
			k, v = strings.TrimSpace(k), strings.TrimSpace(v)
			switch {
			case k == "domain":
				add(v)
			case strings.HasPrefix(k, "search domain"):
				search = append(search, v)
			case k == "if_index":
				if i, j := strings.IndexByte(v, '('), strings.IndexByte(v, ')'); i >= 0 && j > i {
					tunnel = tunnelOf([]byte("interface: "+v[i+1:j])) != ""
				}
			}
		}
		if tunnel {
			for _, s := range search {
				add(s)
			}
		}
	}
	return out
}
