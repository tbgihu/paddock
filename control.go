package main

// The control socket lets the Mac's own users steer the service without root and
// without a GitHub login: `paddock available on|off`, `paddock route REPO here|HOST|auto`;
// and lets setup ask which of the App's permissions GitHub has yet to grant.
// It is a Unix socket in the service's state folder, open to the staff group (the
// Mac's own users) only. A request is one line; the reply is one line, "ok" and what
// happens now, or "error: " and why.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func controlSocket(cfg *Config) string { return filepath.Join(cfg.StateDir, "control.sock") }

func (c *Controller) serveControl(ctx context.Context) {
	path := controlSocket(c.cfg)
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		c.log.Error("control socket", "err", err)
		return
	}
	_ = os.Chmod(path, 0o660) // owner and the staff group (the service runs with group staff)
	go func() { <-ctx.Done(); ln.Close() }()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
			line, err := bufio.NewReader(conn).ReadString('\n')
			if err != nil {
				return
			}
			if req := strings.Fields(line); len(req) == 2 && req[0] == "hold" {
				c.hold(conn, req[1])
				return
			}
			if strings.TrimSpace(line) == "pause" {
				c.pause(conn)
				return
			}
			msg, err := c.handle(ctx, strings.Fields(line))
			reply := strings.TrimSpace("ok " + msg)
			if err != nil {
				reply = "error: " + err.Error()
			}
			fmt.Fprintln(conn, reply)
		}()
	}
}

// handle carries out one control request.
func (c *Controller) handle(ctx context.Context, req []string) (string, error) {
	switch {
	case len(req) == 2 && req[0] == "available" && (req[1] == "on" || req[1] == "off"):
		return "", c.setAvailable(ctx, req[1] == "on")
	case len(req) == 2 && req[0] == "downloads" && (req[1] == "on" || req[1] == "off"):
		return "", setDownloads(c.cfg, req[1])
	case len(req) == 3 && req[0] == "route":
		return c.setRoute(ctx, req[1], req[2])
	case len(req) == 1 && req[0] == "permissions": // setup: what the App still has to be granted
		pc, err := c.checkPermissions(ctx)
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(pc)
		return string(b), nil
	}
	return "", errors.New("unknown request")
}

// hold lends `maintain` one slot of platform for as long as it keeps the connection
// open: preparing an image boots a VM too, and macOS allows two macOS VMs at most. GitHub
// is told there is one less; the slot comes back when the connection closes, however
// maintain ends.
func (c *Controller) hold(conn net.Conn, platform string) {
	if !c.pool.TryAcquire(platform) {
		fmt.Fprintln(conn, "busy")
		return
	}
	c.forEachSupervisor(func(s *Supervisor) { s.capacityChanged() })
	fmt.Fprintln(conn, "ok")
	_ = conn.SetDeadline(time.Time{})
	_, _ = io.Copy(io.Discard, conn)
	c.pool.Release(platform)
	c.forEachSupervisor(func(s *Supervisor) { s.capacityChanged() })
}

// pause: an update waits for running jobs to finish, so no new ones are taken for as
// long as setup keeps this connection open. However setup ends (done, Ctrl-C, a closed
// window, a crash), the connection closes and jobs are taken again; an update that
// went through restarts the controller anyway.
func (c *Controller) pause(conn net.Conn) {
	changed := func() {
		c.forEachSupervisor(func(s *Supervisor) { s.capacityChanged() })
		c.statusChanged()
	}
	c.paused.Add(1)
	changed()
	fmt.Fprintln(conn, "ok")
	_ = conn.SetDeadline(time.Time{})
	_, _ = io.Copy(io.Discard, conn)
	c.paused.Add(-1)
	changed()
}

// holdSlot is maintain's side of hold: it waits for a free slot of platform and returns
// what gives it back. Without a running controller there are no jobs to make room for.
func holdSlot(ctx context.Context, cfg *Config, platform string, waiting func()) (func(), error) {
	for {
		conn, err := net.DialTimeout("unix", controlSocket(cfg), 5*time.Second)
		if err != nil {
			return func() {}, nil
		}
		_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
		fmt.Fprintf(conn, "hold %s\n", platform)
		reply, err := bufio.NewReader(conn).ReadString('\n')
		if err == nil && strings.TrimSpace(reply) == "ok" {
			_ = conn.SetDeadline(time.Time{})
			return func() { conn.Close() }, nil
		}
		conn.Close()
		waiting()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(15 * time.Second):
		}
	}
}

// controlRequest sends one request to this Mac's controller and returns its answer.
func controlRequest(cfg *Config, req string) (string, error) {
	conn, err := net.DialTimeout("unix", controlSocket(cfg), 5*time.Second)
	if err != nil {
		return "", errors.New("Paddock isn't running on this Mac (paddock status)")
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(40 * time.Second))
	fmt.Fprintln(conn, req)
	reply, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return "", err
	}
	r := strings.TrimSpace(reply)
	if msg, ok := strings.CutPrefix(r, "ok"); ok {
		return strings.TrimSpace(msg), nil
	}
	return "", errors.New(strings.TrimPrefix(r, "error: "))
}

// controlHold makes a request that lasts as long as the returned connection stays open.
func controlHold(cfg *Config, req string) (net.Conn, error) {
	conn, err := net.DialTimeout("unix", controlSocket(cfg), 5*time.Second)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(40 * time.Second))
	fmt.Fprintln(conn, req)
	reply, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || strings.TrimSpace(reply) != "ok" {
		conn.Close()
		return nil, fmt.Errorf("%s: %q %v", req, strings.TrimSpace(reply), err)
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

// availableCmd: `paddock available [on|off]`, run by the Mac's own user.
func availableCmd(cfg *Config, args []string) error {
	switch {
	case len(args) == 0:
		st, err := readStatus(cfg)
		if err != nil {
			return err
		}
		fmt.Println(availableLine(st.Available))
	case len(args) == 1 && (args[0] == "on" || args[0] == "off"):
		if _, err := controlRequest(cfg, "available "+args[0]); err != nil {
			return err
		}
		fmt.Println(availableLine(args[0] == "on"))
		if args[0] == "off" {
			fmt.Println("Jobs running here finish first.")
		}
	default:
		return errors.New("usage: paddock available on|off")
	}
	return nil
}

// availableLine says whether this Mac takes jobs.
func availableLine(on bool) string {
	if on {
		return "Available: takes jobs when it would finish them soonest.  (paddock available off)"
	}
	return "Not available: takes jobs only for repositories routed here.  (paddock available on)"
}

const routeUsage = `usage: paddock route                  list the routes
       paddock route REPO here        REPO's CI comes to this Mac first
       paddock route REPO HOST        ... to the Mac named HOST first
       paddock route REPO auto        ... to the Mac that would finish it soonest`

// routeCmd: `paddock route [REPO here|HOST|auto]`, run by the Mac's own user.
func routeCmd(cfg *Config, args []string) error {
	switch len(args) {
	case 0:
		st, err := readStatus(cfg)
		if err != nil {
			return err
		}
		fmt.Print(routesText(st))
		return nil
	case 2:
		msg, err := controlRequest(cfg, "route "+args[0]+" "+args[1])
		if err == nil {
			fmt.Println(msg)
		}
		return err
	}
	return errors.New(routeUsage)
}

// routesText lists the routes, and which of them hold now.
func routesText(st *Status) string {
	if len(st.Routes) == 0 {
		return "No routes: each job goes to the Mac that would finish it soonest.  (paddock route REPO here)\n"
	}
	live := map[string]bool{st.Host: true}
	for _, p := range st.Peers {
		live[p.Host] = p.age(time.Now()) <= peerStale
	}
	repos := make([]string, 0, len(st.Routes))
	for r := range st.Routes {
		repos = append(repos, r)
	}
	sort.Strings(repos)
	var b strings.Builder
	b.WriteString("Routes (first choice; the rest of the pool takes what doesn't fit):\n")
	for _, r := range repos {
		to, note := st.Routes[r], ""
		switch {
		case to == st.Host:
			note = "  (this Mac)"
		case !live[to]:
			note = "  (" + to + " isn't in the pool now: automatic)"
		}
		fmt.Fprintf(&b, "  %-20s -> %s%s\n", r, to, note)
	}
	return b.String()
}

func readStatus(cfg *Config) (*Status, error) {
	b, err := os.ReadFile(filepath.Join(cfg.StateDir, "status.json"))
	if err != nil {
		return nil, errors.New("no status yet: Paddock isn't running on this Mac")
	}
	var st Status
	return &st, json.Unmarshal(b, &st)
}
