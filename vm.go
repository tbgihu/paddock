package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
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

const (
	jobPrefix  = "paddock-job-"  // throwaway per-job VMs and runners
	basePrefix = "paddock-base-" // provisioned VMs jobs are cloned from
	// The firewall anchor lets the ci user reach loopback only on these ports,
	// which carry SSH into the Windows VMs.
	sshPortFirst, sshPortLast = 22200, 22399
)

// VM is one throwaway machine that runs one ephemeral runner for one job.
type VM interface {
	Boot(ctx context.Context) error
	// Run starts the runner with its JIT config and blocks until the runner exits
	// (it does after its one job) or ctx is canceled. notice is what the job's log and
	// summary say of it: a job-started hook prints it (ACTIONS_RUNNER_HOOK_JOB_STARTED).
	// launched is called once the runner's package is unpacked and its process started:
	// from then on, reaching GitHub is up to the runner (connectWait).
	Run(ctx context.Context, jitConfig, notice string, launched func()) error
	Destroy()
	HostPID() int // the host process backing the VM
	// Peaks is, once Run has ended, the most memory the VM took of the Mac, and its guest used.
	Peaks() (hostMB, guestMB int)
	// Progress fingerprints what the VM has written to its disk (stall.go): it changes
	// whenever the guest writes. Safe to call at any time, from any goroutine.
	Progress() string
}

// runnerDiag is a VM that can copy the complaints of its runner's own log into the job's
// log (tartVM.RunnerSaid), for a runner that could not reach GitHub.
type runnerDiag interface{ RunnerSaid() }

// machine is a VM as the job's process has it (job.go).
type machine interface {
	Boot(ctx context.Context) error
	Run(ctx context.Context, jitConfig, notice string, launched func()) error
	Destroy()
	HostPID() int
	GuestUsedMB(ctx context.Context) (int, error)
	Progress() string
}

func newDriver(cfg *Config, platform, name string, log io.Writer) (machine, error) {
	p := cfg.Platforms[platform]
	switch p.Driver {
	case "tart":
		return &tartVM{cfg: cfg, p: p, platform: platform, name: name, log: log}, nil
	case "qemu":
		return &qemuVM{cfg: cfg, p: p, platform: platform, name: name, log: log}, nil
	}
	return nil, fmt.Errorf("unknown driver %q", p.Driver)
}

// command builds a subprocess that dies with ctx: SIGTERM first, SIGKILL 10 s later.
func command(ctx context.Context, out io.Writer, name string, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, name, args...)
	c.Stdout, c.Stderr = out, out
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error { return c.Process.Signal(syscall.SIGTERM) }
	c.WaitDelay = 10 * time.Second
	return c
}

func niced(cfg *Config, name string, args ...string) (string, []string) {
	if cfg.Nice == 0 {
		return name, args
	}
	return "/usr/bin/nice", append([]string{"-n", strconv.Itoa(cfg.Nice), name}, args...)
}

var runnerPkgRe = regexp.MustCompile(`^actions-runner-(osx|linux|win)-arm64-(\d+)\.(\d+)\.(\d+)\.(tar\.gz|zip)$`)

// RunnerPackage is the newest actions/runner package `maintain` fetched for an OS.
func RunnerPackage(dir, runnerOS string) (string, error) {
	entries, _ := os.ReadDir(dir)
	var best string
	var bestV []int
	for _, e := range entries {
		m := runnerPkgRe.FindStringSubmatch(e.Name())
		if m == nil || m[1] != runnerOS {
			continue
		}
		v := []int{atoi(m[2]), atoi(m[3]), atoi(m[4])}
		if best == "" || slices.Compare(v, bestV) > 0 {
			best, bestV = e.Name(), v
		}
	}
	if best == "" {
		return "", fmt.Errorf("no %s runner package in %s; run `paddock setup`", runnerOS, dir)
	}
	return filepath.Join(dir, best), nil
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

// probeFirst and probeMax bound each try at asking a booting guest whether it is up. A
// try that takes most of its time is followed by one with twice as long, so a starved
// guest that is slow to answer still gets to answer.
const probeFirst, probeMax = 15 * time.Second, 4 * time.Minute

// waitUp asks probe, every pause, whether the guest is up, until it is, the VM's process
// exits, or ctx ends. It has no time limit of its own: a VM that is stuck rather than
// slow is its caller's to end (watchStall).
func waitUp(ctx context.Context, exited <-chan error, pause time.Duration, probe func(ctx context.Context, limit time.Duration) error) error {
	limit := probeFirst
	for {
		start := time.Now()
		try, cancel := context.WithTimeout(ctx, limit)
		err := probe(try, limit)
		cancel()
		if err == nil {
			return nil
		}
		if time.Since(start) >= limit/2 {
			limit = min(2*limit, probeMax)
		}
		select {
		case err := <-exited:
			return fmt.Errorf("its process exited: %v", err)
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(pause):
		}
	}
}

// ------------------------------------------------------------------------- Tart

func tartBin(cfg *Config) string { return filepath.Join(cfg.BinDir, "tart") }

// tartHome is Tart's folder: TART_HOME, or .tart in the user's home.
func tartHome() string {
	if d := os.Getenv("TART_HOME"); d != "" {
		return d
	}
	return expand("~/.tart")
}

// tartDir is where Tart keeps a local VM: its disk, NVRAM and configuration.
func tartDir(name string) string { return filepath.Join(tartHome(), "vms", name) }

// BaseName is the local VM `maintain` derives (pulled + provisioned) from an image.
func BaseName(image string) string {
	s := image[strings.LastIndex(image, "/")+1:]
	return basePrefix + strings.Trim(regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(strings.ToLower(s), "-"), "-")
}

func tart(ctx context.Context, cfg *Config, args ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, tartBin(cfg), args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("tart %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func tartExists(ctx context.Context, cfg *Config, name string) bool {
	_, err := tart(ctx, cfg, "get", name)
	return err == nil
}

// tartRun is a booted Tart VM's processes: tart's, and its network's while it has the
// VPN-safe one (relay.go).
type tartRun struct {
	cmd   *exec.Cmd
	relay *relay
}

// tartBoot starts a VM headless, on its network (tartNetFor), and waits for its guest
// agent, for as long as it takes: the caller ends a VM that is stuck by ending ctx
// (watchStall).
func tartBoot(ctx context.Context, cfg *Config, name string, log io.Writer) (*tartRun, error) {
	// Virtualization.framework needs the login keychain unlocked at boot; a
	// keychain re-locked (sleep, a security update) must never cost a job.
	if err := unlockKeychain(); err != nil {
		return nil, err
	}
	args := []string{"run", name, "--no-graphics", "--no-audio"}
	r := &tartRun{}
	tunnel := githubTunnel()
	network := tartNetFor(cfg, tunnel)
	switch network {
	case netRelay:
		rl, err := startRelay(ctx, cfg, name, log)
		if err != nil {
			return nil, fmt.Errorf("the VPN-safe network: %w", err)
		}
		r.relay = rl
		args = append(args, "--net-fd=3")
		fmt.Fprintf(log, "paddock: this Mac's route to GitHub goes through a VPN (%s): the VM uses the VPN-safe network\n", tunnel)
	case netSoftnet:
		rules, err := softnetArgs(cfg.SoftnetAllow)
		if err != nil {
			return nil, err
		}
		args = append(args, rules...)
	}
	bin, argv := niced(cfg, tartBin(cfg), args...)
	// Not tied to ctx: the VM is stopped deliberately by tartHalt.
	r.cmd = command(context.WithoutCancel(ctx), log, bin, argv...)
	r.cmd.Env = append(os.Environ(), "PATH="+cfg.BinDir+":/usr/bin:/bin:/usr/sbin:/sbin") // finds softnet
	if r.relay != nil {
		r.cmd.ExtraFiles = []*os.File{r.relay.vm} // fd 3
	}
	said := fileSize(log)
	if err := r.cmd.Start(); err != nil {
		r.relay.stop()
		return nil, err
	}
	r.relay.handedOff()
	exited := make(chan error, 1)
	go func() { exited <- r.cmd.Wait() }()
	err := waitUp(ctx, exited, 500*time.Millisecond, func(try context.Context, _ time.Duration) error {
		return exec.CommandContext(try, tartBin(cfg), "exec", name, "true").Run()
	})
	if err == nil && network == netSoftnet {
		err = softnetHolds(ctx, cfg, name)
	}
	if err != nil {
		tartHalt(cfg, name, r)
		if ctx.Err() != nil {
			return nil, err
		}
		if saidSince(log, said, "exceeds the system limit") {
			err = errVMLimit
		}
		return nil, fmt.Errorf("tart run: %w", err)
	}
	return r, nil
}

// tartHalt stops the VM name, and ends r's processes when the caller has them (r may be
// nil: cleanup stops a crashed run's VMs, and reapRelays their networks).
func tartHalt(cfg *Config, name string, r *tartRun) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, _ = tart(ctx, cfg, "stop", name, "--timeout", "5")
	if r == nil {
		return
	}
	if r.cmd != nil && r.cmd.Process != nil {
		_ = r.cmd.Process.Kill()
	}
	r.relay.stop()
}

type tartVM struct {
	cfg      *Config
	p        *Platform
	platform string
	name     string
	from     string // the VM it is cloned from, if not the platform's base
	log      io.Writer
	run      *tartRun
	pid      int
}

// HostPID: Virtualization.framework runs each VM in its own XPC process; the one
// holding this VM's disk image open is this VM's.
func (v *tartVM) HostPID() int {
	if v.pid == 0 {
		disk := filepath.Join(tartDir(v.name), "disk.img")
		out, _ := exec.Command("/usr/sbin/lsof", "-t", disk).Output()
		for _, f := range strings.Fields(string(out)) {
			if p, err := strconv.Atoi(f); err == nil && (v.run == nil || p != v.run.cmd.Process.Pid) {
				v.pid = p
				break
			}
		}
	}
	return v.pid
}

func (v *tartVM) Progress() string { return dirProgress(tartDir(v.name)) }

func (v *tartVM) GuestUsedMB(ctx context.Context) (int, error) {
	out, err := exec.CommandContext(ctx, tartBin(v.cfg), "exec", v.name, "/bin/sh", "-c",
		guestUsedScript[v.p.RunnerOS]).Output()
	if err != nil {
		return 0, err
	}
	return parseMB(out)
}

func (v *tartVM) Boot(ctx context.Context) error {
	src := cmp.Or(v.from, BaseName(v.p.Image))
	if !tartExists(ctx, v.cfg, src) {
		fmt.Fprintf(v.log, "paddock: no provisioned base %s yet, using %s\n", src, v.p.Image)
		src = v.p.Image
	}
	// APFS copy-on-write clone: instant, and costs disk only for what the job writes.
	if _, err := tart(ctx, v.cfg, "clone", src, v.name); err != nil {
		return err
	}
	if _, err := tart(ctx, v.cfg, "set", v.name, "--cpu", strconv.Itoa(v.cfg.VCPUs(v.platform)),
		"--memory", strconv.Itoa(v.p.MemoryGB*1024)); err != nil {
		return err
	}
	run, err := tartBoot(ctx, v.cfg, v.name, v.log)
	v.run = run
	if err != nil {
		return err
	}
	// The guest's vCPUs run in Virtualization.framework's XPC process, which launchd
	// starts for tart: it does not inherit tart's nice. Lower its priority as well, so
	// the owner's own work always comes first.
	if pid := v.HostPID(); pid > 0 && v.cfg.Nice > 0 {
		if err := syscall.Setpriority(syscall.PRIO_PROCESS, pid, v.cfg.Nice); err != nil {
			fmt.Fprintf(v.log, "paddock: renice VM process %d: %v\n", pid, err)
		}
	}
	return nil
}

func (v *tartVM) Run(ctx context.Context, jit, notice string, launched func()) error {
	if err := v.addRunner(ctx); err != nil {
		return err
	}
	// The image's own runner directory carries the hosted-image environment
	// (toolcache paths and the like); reuse it. The JIT config travels on stdin,
	// never on a command line, and the hook's files after it (runnerInput).
	runner := command(ctx, v.log, tartBin(v.cfg), "exec", "-i", v.name, "/bin/bash", "-lc", startRunnerScript)
	runner.Stdin = runnerInput("hook.sh", jit, notice)
	if err := runner.Start(); err != nil {
		return err
	}
	launched()
	if err := runner.Wait(); err != nil {
		if ctx.Err() != nil {
			return err // ended by Paddock: it says why (watch), and the runner's log adds nothing
		}
		v.RunnerSaid()
		if v.p.RunnerOS == "linux" {
			return v.whyFailed(err)
		}
		return err
	}
	return nil
}

// startRunnerScript reads runnerInput in a Tart guest and becomes the runner.
const startRunnerScript = `cd "$HOME/paddock-runner" && { [ ! -f "$HOME/actions-runner/.env" ] || cp "$HOME/actions-runner/.env" .env; } && ` +
	`IFS= read -r J && for f in notice.md guard.js hook.sh; do IFS= read -r L && printf '%s' "$L" | base64 -d > "paddock-$f" || exit 1; done && ` +
	`export ACTIONS_RUNNER_HOOK_JOB_STARTED="$PWD/paddock-hook.sh" && exec ./run.sh --jitconfig "$J"`

// runnerInput is what the guest reads before it starts the runner: the JIT config, then the
// job-started hook's files, each a line of base64: its notice, the guard, and hook, which runs
// them. Each is read up to its newline, so nothing waits for the end of the input, and the
// notice can't be taken for anything but data.
func runnerInput(hook, jit, notice string) io.Reader {
	guard, _ := assets.ReadFile("assets/hook/guard.js")
	run, _ := assets.ReadFile("assets/hook/" + hook)
	lines := []string{jit}
	for _, b := range [][]byte{[]byte(notice), guard, run} {
		lines = append(lines, base64.StdEncoding.EncodeToString(b))
	}
	return strings.NewReader(strings.Join(lines, "\n") + "\n")
}

// addRunner unpacks the runner's package in the guest.
func (v *tartVM) addRunner(ctx context.Context) error {
	pkg, err := RunnerPackage(v.cfg.RunnerCache, v.p.RunnerOS)
	if err != nil {
		return err
	}
	f, err := os.Open(pkg)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := v.unpack(ctx, f); err != nil {
		return fmt.Errorf("unpack runner: %w", err)
	}
	return nil
}

// pushChunk is the most one `tart exec -i` is given on its stdin. Tart 2.43.0's exec loses
// its connection to the guest ("Transport became inactive") once some 35 MB wait there,
// whatever the guest does with them, and a runner's package is 90 MB and more; under
// 32 MB it never has. A variable: tests shorten it.
var pushChunk = 8 << 20

// unpack copies the runner's package pkg into the guest, a piece per exec (pushChunk),
// and unpacks it as $HOME/paddock-runner.
func (v *tartVM) unpack(ctx context.Context, pkg io.Reader) error {
	const file = `"$HOME/paddock-runner.tgz"`
	buf := make([]byte, pushChunk)
	for to := ">"; ; to = ">>" { // the first piece replaces what a failed try left
		n, err := io.ReadFull(pkg, buf)
		if n > 0 {
			push := command(ctx, v.log, tartBin(v.cfg), "exec", "-i", v.name, "/bin/sh", "-c", "cat "+to+" "+file)
			push.Stdin = bytes.NewReader(buf[:n])
			if err := push.Run(); err != nil {
				return err
			}
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return err
		}
	}
	return command(ctx, v.log, tartBin(v.cfg), "exec", v.name, "/bin/sh", "-c",
		`rm -rf "$HOME/paddock-runner" && mkdir -p "$HOME/paddock-runner" && `+
			`tar -xzf `+file+` -C "$HOME/paddock-runner" && rm -f `+file).Run()
}

// RunnerSaid copies into the job's log the last warnings and errors of the runner's own
// log (_diag), for a runner that failed by itself or could not reach GitHub (watch). One
// that can't reach GitHub (no DNS, no route) retries for minutes and prints nothing while
// it does, GitHub's list shows it offline and its log stays empty: this is the one place
// its reason is. It takes up to 30 s, so it is not run for a runner Paddock ended.
func (v *tartVM) RunnerSaid() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, tartBin(v.cfg), "exec", v.name, "/bin/sh", "-c",
		`f=$(ls -t "$HOME"/paddock-runner/_diag/Runner_*.log 2>/dev/null | head -n 1) && [ -n "$f" ] && tail -n 2000 "$f"`).Output()
	if err != nil {
		return
	}
	if lines := runnerTrouble(out, 5); len(lines) > 0 {
		fmt.Fprintf(v.log, "paddock: the runner's own log (_diag) ends with:\n  %s\n", strings.Join(lines, "\n  "))
	}
}

// runnerTrouble is the last n distinct warnings and errors of a runner's _diag log, each
// line as written ("[2006-01-02 15:04:05Z WARN Component] message"), the repeats of a
// retry loop counted once (by their text without its numbers: time, attempt, delay).
func runnerTrouble(diag []byte, n int) []string {
	var out []string
	seen := map[string]bool{}
	lines := strings.Split(string(diag), "\n")
	for i := len(lines) - 1; i >= 0 && len(out) < n; i-- {
		l := strings.TrimSpace(lines[i])
		_, rest, ok := strings.Cut(l, "Z ")
		if !strings.HasPrefix(l, "[") || !ok || !(strings.HasPrefix(rest, "WARN ") || strings.HasPrefix(rest, "ERR ")) {
			continue
		}
		if strings.Trim(rest[strings.IndexByte(rest, ']')+1:], " #") == "" {
			continue // the runner's separator lines
		}
		key := strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return -1
			}
			return r
		}, strings.Join(strings.Fields(rest), " "))
		if !seen[key] {
			seen[key] = true
			if len(l) > 400 {
				l = l[:400] + "..."
			}
			out = append(out, l)
		}
	}
	slices.Reverse(out)
	return out
}

// whyFailed asks the guest, once its runner failed, whether Linux ended processes for lack
// of memory: a job that outgrows its VM otherwise leaves no word of it, its runner gone with
// tart's link to the guest ("Transport became inactive") and GitHub's log of it empty.
func (v *tartVM) whyFailed(err error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, perr := exec.CommandContext(ctx, tartBin(v.cfg), "exec", v.name, "/bin/cat", "/proc/vmstat").Output()
	if perr != nil {
		return fmt.Errorf("%w; the VM no longer answers", err)
	}
	if n := oomKills(out); n > 0 {
		return fmt.Errorf("%w: %s", err, outOfMemory(v.p.MemoryGB, n))
	}
	return err
}

// oomKills is how many processes Linux has ended for lack of memory since boot
// (/proc/vmstat oom_kill; a VM boots for its one job, so they are that job's).
func oomKills(vmstat []byte) int {
	for _, line := range strings.Split(string(vmstat), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "oom_kill" {
			n, _ := strconv.Atoi(f[1])
			return n
		}
	}
	return 0
}

func outOfMemory(memGB, kills int) string {
	what := "a process"
	if kills > 1 {
		what = strconv.Itoa(kills) + " processes"
	}
	return fmt.Sprintf("the VM ran out of its %d GB of memory, and Linux ended %s of the job to free some; "+
		`give Ubuntu VMs more with "platforms": {"linux": {"memory_gb": %d}} in config.json`, memGB, what, 2*memGB)
}

func (v *tartVM) Destroy() {
	tartHalt(v.cfg, v.name, v.run)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, _ = tart(ctx, v.cfg, "delete", v.name)
}

// ------------------------------------------------------------------------- QEMU

// qemuVM runs Windows 11 arm64 under QEMU with HVF. Each job boots a qcow2
// overlay on the read-only base disk, so it starts clean and its writes are discarded.
type qemuVM struct {
	cfg      *Config
	p        *Platform
	platform string
	name     string
	log      io.Writer
	dir      string
	port     int
	run      *exec.Cmd
	gone     chan struct{} // closed once QEMU has exited
}

func freePort() (int, error) {
	const n = sshPortLast - sshPortFirst + 1
	first := rand.IntN(n) // each job looks from its own process: two at once shouldn't find the same one
	for i := range n {
		port := sshPortFirst + (first+i)%n
		l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err == nil {
			l.Close()
			return port, nil
		}
	}
	return 0, errors.New("no free SSH port")
}

// qemuNet is the VM's network: QEMU's user-mode one, with the controller's way in to the
// guest's SSH. No IPv6, which gvproxy and Softnet don't carry either: pf.conf can't tell a
// neighbour's public address from the internet's.
func qemuNet(port int) string {
	return fmt.Sprintf("user,id=n0,ipv6=off,hostfwd=tcp:127.0.0.1:%d-:22", port)
}

func (v *qemuVM) Boot(ctx context.Context) error {
	q := v.cfg.QemuPrefix
	v.dir = v.vmDir()
	if err := os.MkdirAll(v.dir, 0o700); err != nil {
		return err
	}
	disk, vars := filepath.Join(v.dir, "disk.qcow2"), filepath.Join(v.dir, "efi-vars.fd")
	base, err := v.takeBase(vars)
	if err != nil {
		return err
	}
	if out, err := exec.CommandContext(ctx, q+"/bin/qemu-img", "create", "-q", "-f", "qcow2", "-F", "qcow2",
		"-b", base, disk).CombinedOutput(); err != nil {
		return fmt.Errorf("qemu-img: %w: %s", err, out)
	}
	port, err := freePort()
	if err != nil {
		return err
	}
	v.port = port
	bin, argv, err := walled(q+"/bin/qemu-system-aarch64",
		"-name", v.name, "-machine", "virt,highmem=on", "-accel", "hvf", "-cpu", "host",
		"-smp", strconv.Itoa(v.cfg.VCPUs(v.platform)), "-m", strconv.Itoa(v.p.MemoryGB)+"G",
		"-drive", "if=pflash,format=raw,readonly=on,file="+q+"/share/qemu/edk2-aarch64-code.fd",
		"-drive", "if=pflash,format=raw,file="+vars,
		"-drive", "if=none,id=d0,format=qcow2,discard=unmap,file="+disk,
		"-device", "nvme,drive=d0,serial=paddock",
		"-device", "virtio-net-pci,netdev=n0",
		"-netdev", qemuNet(port),
		"-device", "qemu-xhci", "-device", "usb-kbd",
		"-display", "none", "-monitor", "none", "-serial", "null")
	if err != nil {
		return err
	}
	bin, argv = niced(v.cfg, bin, argv...)
	v.run = command(context.WithoutCancel(ctx), v.log, bin, argv...)
	if err := v.run.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	v.gone = make(chan struct{})
	go func() { exited <- v.run.Wait(); close(v.gone) }()
	// Until SSH answers, for as long as it takes (the caller ends a VM that is stuck).
	err = waitUp(ctx, exited, time.Second, func(try context.Context, limit time.Duration) error {
		return exec.CommandContext(try, "/usr/bin/ssh", v.sshArgs(limit, "exit 0")...).Run()
	})
	if err != nil && ctx.Err() == nil {
		return fmt.Errorf("qemu: %w", err)
	}
	return err
}

// takeBase gives the VM the base's disk and UEFI variables as they are together now: a link to
// the disk, which stays whole when another base takes its place, and a copy of the variables.
func (v *qemuVM) takeBase(vars string) (disk string, err error) {
	unlock, err := baseImage{lock: filepath.Dir(v.p.BaseDisk)}.locked()
	if err != nil {
		return "", err
	}
	defer unlock()
	disk = filepath.Join(v.dir, "base.qcow2")
	if err := os.Link(v.p.BaseDisk, disk); err != nil {
		if !errors.Is(err, syscall.EXDEV) { // config.json may keep the base on another disk
			return "", err
		}
		disk = v.p.BaseDisk
	}
	return disk, copyFile(v.p.EFIVars, vars, 0o600)
}

// vmDir holds the VM's overlay disk and UEFI variables.
func (v *qemuVM) vmDir() string { return filepath.Join(v.cfg.StateDir, "vms", v.name) }

func (v *qemuVM) Progress() string { return filesProgress(filepath.Join(v.vmDir(), "disk.qcow2")) }

// sshConnect is how long the controller's SSH may take to connect and get the guest's
// greeting once the guest has answered: a starved guest is slow to send it.
const sshConnect = 5 * time.Minute

// sshArgs: the guest's SSH shell is pwsh, so each remote command is one PowerShell script.
// connect bounds connecting (sshConnect, or a boot probe's try). Once connected, a
// session ends only when the guest answers none of its keepalives, one a minute, for
// vmStall: a guest that slow is stuck, not busy.
func (v *qemuVM) sshArgs(connect time.Duration, script string) []string {
	return []string{"-i", v.p.SSHKey, "-p", strconv.Itoa(v.port),
		"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null",
		"-o", "LogLevel=ERROR", "-o", "ConnectTimeout=" + strconv.Itoa(max(1, int(connect.Seconds()))),
		"-o", "ServerAliveInterval=60", "-o", "ServerAliveCountMax=" + strconv.Itoa(max(1, int(vmStall/time.Minute))),
		v.p.SSHUser + "@127.0.0.1", script}
}

// addRunner unpacks the runner's package in the guest.
func (v *qemuVM) addRunner(ctx context.Context) error {
	pkg, err := RunnerPackage(v.cfg.RunnerCache, "win")
	if err != nil {
		return err
	}
	f, err := os.Open(pkg)
	if err != nil {
		return err
	}
	defer f.Close()
	unpack := command(ctx, v.log, "/usr/bin/ssh", v.sshArgs(sshConnect,
		`$ErrorActionPreference='Stop'; Remove-Item -Recurse -Force C:\r -ErrorAction SilentlyContinue; `+
			`New-Item -ItemType Directory C:\r | Out-Null; $o=[IO.File]::Create('C:\r\runner.zip'); `+
			`[Console]::OpenStandardInput().CopyTo($o); $o.Close(); `+
			`Expand-Archive C:\r\runner.zip C:\r; Remove-Item C:\r\runner.zip`)...)
	unpack.Stdin = f
	if err := unpack.Run(); err != nil {
		return fmt.Errorf("unpack runner: %w", err)
	}
	return nil
}

func (v *qemuVM) Run(ctx context.Context, jit, notice string, launched func()) error {
	if err := v.addRunner(ctx); err != nil {
		return err
	}
	runner := command(ctx, v.log, "/usr/bin/ssh", v.sshArgs(sshConnect,
		`$ErrorActionPreference='Stop'; $j=[Console]::In.ReadLine(); `+
			`foreach ($f in 'notice.md','guard.js','hook.ps1') { [IO.File]::WriteAllBytes("C:\r\paddock-$f", [Convert]::FromBase64String([Console]::In.ReadLine())) }; `+
			`$ErrorActionPreference='Continue'; `+
			`$env:ACTIONS_RUNNER_HOOK_JOB_STARTED='C:\r\paddock-hook.ps1'; Set-Location C:\r; `+
			`& .\run.cmd --jitconfig $j; exit $LASTEXITCODE`)...)
	runner.Stdin = runnerInput("hook.ps1", jit, notice)
	if err := runner.Start(); err != nil {
		return err
	}
	launched()
	return runner.Wait()
}

func (v *qemuVM) HostPID() int {
	if v.run == nil || v.run.Process == nil {
		return 0
	}
	return v.run.Process.Pid
}

func (v *qemuVM) GuestUsedMB(ctx context.Context) (int, error) {
	out, err := exec.CommandContext(ctx, "/usr/bin/ssh", v.sshArgs(sshConnect, guestUsedScript["win"])...).Output()
	if err != nil {
		return 0, err
	}
	return parseMB(out)
}

func (v *qemuVM) Destroy() {
	if v.gone != nil {
		_ = v.run.Process.Signal(syscall.SIGTERM)
		select {
		case <-v.gone:
		case <-time.After(15 * time.Second):
			_ = v.run.Process.Kill()
			<-v.gone
		}
	}
	if v.dir != "" {
		_ = os.RemoveAll(v.dir)
	}
}
