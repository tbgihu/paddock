package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os/exec"
	"strings"
	"time"
)

const sandboxExec = "/usr/bin/sandbox-exec"

// wall is the sandbox profile of a process that makes a guest's connections its own
// (QEMU, gvproxy). To the sandbox, "localhost" is every address this Mac has, its LAN and
// VPN ones included: the guest reaches none, but for name lookups, which a resolver on
// this Mac may answer. Nor may it send mDNS: macOS hands a multicast to this Mac's own
// listeners before pf sees it. pf.conf has the rule for this Mac too, but a VPN's own pf
// rules can pass all loopback traffic before it, and traffic from this Mac to any of its
// addresses is that.
const wall = `(version 1)(allow default)` +
	`(deny network-outbound (remote ip "localhost:*") (remote udp "*:5353"))` +
	`(allow network-outbound (remote ip "localhost:53"))`

// walled is the command that runs name behind wall, once wall is seen to hold.
func walled(name string, args ...string) (string, []string, error) {
	return sandboxExec, append([]string{"-p", wall, name}, args...), wallHolds(wall)
}

// wallHolds checks that the sandbox itself refuses profile's processes each of this Mac's
// IPv4 addresses (guests get no IPv6). Apple documents neither the profile language nor
// "localhost", so a macOS that changes them must stop the VM, not open this Mac to it.
func wallHolds(profile string) error {
	ips, err := ownIPv4()
	for _, ip := range ips {
		out, _ := exec.Command(sandboxExec, "-p", profile, "/usr/bin/nc", "-vz", "-G", "1", ip, "1").CombinedOutput()
		if !bytes.Contains(out, []byte("Operation not permitted")) {
			return fmt.Errorf("macOS's sandbox would let the VM reach this Mac at %s: %s", ip, bytes.TrimSpace(out))
		}
	}
	return err
}

// ownIPv4 is this Mac's IPv4 addresses.
func ownIPv4() ([]string, error) {
	addrs, err := net.InterfaceAddrs()
	var ips []string
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
			ips = append(ips, n.IP.String())
		}
	}
	return ips, err
}

// softnetArgs is the wall for a VM behind Softnet, whose own rules let a VM reach its
// gateway, which is this Mac, and any public or multicast address, this Mac's included.
// Softnet answers DHCP itself; the gateway is the guest's resolver. allow is the owner's
// (softnet_allow): Softnet takes a rule with a port first, then the longest prefix, and
// at a tie the block, so a range it lets through does not let the VM reach this Mac.
func softnetArgs(allow string) ([]string, error) {
	ips, err := ownIPv4()
	block := "out @host,out 224.0.0.0/4"
	for _, ip := range ips {
		block += ",out " + ip + "/32"
	}
	allow = strings.TrimSuffix("out proto udp @host port 53,out proto tcp @host port 53,"+allow, ",")
	return []string{"--net-softnet", "--net-softnet-allow=" + allow, "--net-softnet-block=" + block}, err
}

// softnetHolds checks, before its job, that the VM name can't reach this Mac: it has the
// guest send its gateway a datagram, which must not arrive. A Softnet that reads the rules
// another way must stop the VM, not open this Mac to it. (Nothing need answer: pf drops
// what the paddock user sends a guest, and a Mac in stealth mode refuses nothing.)
func softnetHolds(ctx context.Context, cfg *Config, name string) error {
	c, err := net.ListenPacket("udp4", ":0")
	if err != nil {
		return err
	}
	defer c.Close()
	_, port, _ := net.SplitHostPort(c.LocalAddr().String())
	if _, err := tart(ctx, cfg, "exec", name, "/bin/bash", "-c", `PATH=$PATH:/usr/sbin:/sbin
for _ in $(seq 1500); do
  gw=$({ ip -4 route show default; route -n get default; } 2>/dev/null |
    awk '/^default via/ { print $3; exit } /gateway:/ { print $2; exit }')
  [ -z "$gw" ] || break
  sleep 0.2
done
[ -n "$gw" ] || { echo "the VM got no network"; exit 1; }
for _ in 1 2 3; do echo "$0" >"/dev/udp/$gw/$1"; sleep 0.1; done`, name, port); err != nil {
		return err
	}
	_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	for b := make([]byte, 256); ; {
		n, from, err := c.ReadFrom(b)
		if err != nil {
			return nil
		}
		if string(b[:n]) == name+"\n" {
			return fmt.Errorf("Softnet lets the VM reach this Mac (from %s)", from)
		}
	}
}
