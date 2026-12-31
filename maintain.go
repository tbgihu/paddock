package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Maintain keeps the machine's inputs current; launchd runs it weekly.
//   - the newest actions/runner package per OS, verified against the SHA-256 the
//     release publishes (runners are registered with updates disabled, so this is
//     what keeps them current)
//   - each Tart image re-pulled, then provisioned into the base VM jobs clone
//   - the Windows image built from its ISO, and built anew every month (windows.go)
//   - old caches and job logs pruned
func Maintain(ctx context.Context, cfg *Config, log *slog.Logger) error {
	prog := newProgress(cfg)
	defer prog.finish()
	if downloadsOff(cfg) {
		keepAsIs(cfg, prog, log)
		return nil
	}
	ctx, stop := whileDownloadsOn(ctx, cfg)
	defer stop()
	var mu sync.Mutex
	var errs []error
	fail := func(id string, err error) {
		prog.fail(id, err)
		mu.Lock()
		errs = append(errs, fmt.Errorf("%s: %w", id, err))
		mu.Unlock()
	}
	prog.start("runners", "checking for a new release")
	if ver, err := fetchRunners(ctx, cfg, log); err != nil {
		fail("runners", err)
	} else {
		prog.done("runners", "actions/runner "+ver)
	}
	// The Windows build is mostly CPU and the image pulls mostly network: side by side.
	var wg sync.WaitGroup
	for _, name := range cfg.PlatformNames() {
		if p := cfg.Platforms[name]; p.Driver == "qemu" {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := buildWindows(ctx, cfg, p, log, prog, name); err != nil {
					fail(name, err)
				}
			}()
		}
	}
	for _, name := range cfg.PlatformNames() {
		p := cfg.Platforms[name]
		if p.Driver != "tart" {
			continue
		}
		if free := freeDisk(cfg.StateDir); free >= 0 && free < cfg.MinFreeDiskGB+imageHeadroomGB {
			fail(name, fmt.Errorf("not enough free disk: %d GB, needs %d", free, cfg.MinFreeDiskGB+imageHeadroomGB))
			continue
		}
		log.Info("pulling", "image", p.Image)
		prog.start(name, "checking for a new image")
		if err := tartPull(ctx, cfg, p.Image, func(detail string, pct int) { prog.detail(name, detail, pct) }); err != nil {
			fail(name, err)
			continue
		}
		prog.detail(name, "preparing", -1)
		note, err := buildBase(ctx, cfg, name, p, log, func(d string) { prog.detail(name, d, -1) })
		if err != nil {
			fail(name, fmt.Errorf("%w (jobs keep the previous image)", err))
			continue
		}
		prog.done(name, note)
	}
	wg.Wait()
	if errors.Is(context.Cause(ctx), errDownloadsOff) { // what it broke off is no failure
		keepAsIs(cfg, prog, log)
		return nil
	}
	_, _ = tart(ctx, cfg, "prune", "--entries=caches", "--older-than=14")
	pruneLogs(filepath.Join(cfg.LogDir, "jobs"), 14*24*time.Hour)
	trimJSONL(filepath.Join(metricsDir(cfg), "host.jsonl"), 90*24*time.Hour)
	trimJSONL(filepath.Join(metricsDir(cfg), "jobs.jsonl"), 365*24*time.Hour)
	return errors.Join(errs...)
}

var (
	pctRe  = regexp.MustCompile(`(\d{1,3})%`)
	sizeRe = regexp.MustCompile(`pulling disk \(([\d.]+ [KMGT]B)`)
)

// tartPull pulls an image (only what changed, if any), reporting its progress.
func tartPull(ctx context.Context, cfg *Config, image string, report func(string, int)) error {
	cmd := exec.CommandContext(ctx, tartBin(cfg), "pull", image)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(out)
	sc.Split(splitCRLF)
	detail, last := "downloading", ""
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		last = line
		if m := sizeRe.FindStringSubmatch(line); m != nil {
			detail = "downloading " + m[1]
		}
		if m := pctRe.FindStringSubmatch(line); m != nil {
			report(detail, min(100, atoi(m[1])))
		}
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("download failed: %v: %s", err, last)
	}
	return nil
}

// imageHeadroomGB: what a refresh may need on top of min_free_disk_gb (a new
// Xcode image version can bring most of its ~75 GB as new layers).
const imageHeadroomGB = 80

func lastLine(b []byte) string {
	s := strings.TrimSpace(string(b))
	return s[strings.LastIndex(s, "\n")+1:]
}

func fetchRunners(ctx context.Context, cfg *Config, log *slog.Logger) (string, error) {
	if err := os.MkdirAll(cfg.RunnerCache, 0o755); err != nil {
		return "", err
	}
	var rel struct {
		Tag    string `json:"tag_name"`
		Body   string `json:"body"`
		Assets []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := getJSON(ctx, "https://api.github.com/repos/actions/runner/releases/latest", &rel); err != nil {
		return "", err
	}
	ver := strings.TrimPrefix(rel.Tag, "v")
	oses := map[string]bool{}
	for _, p := range cfg.Platforms {
		oses[p.RunnerOS] = true
	}
	for ros := range oses {
		ext := ".tar.gz"
		if ros == "win" {
			ext = ".zip"
		}
		name := fmt.Sprintf("actions-runner-%s-arm64-%s%s", ros, ver, ext)
		dest := filepath.Join(cfg.RunnerCache, name)
		if fileExists(dest) {
			continue
		}
		m := regexp.MustCompile(`<!-- BEGIN SHA ` + ros + `-arm64 -->([0-9a-f]{64})`).FindStringSubmatch(rel.Body)
		if m == nil {
			return "", fmt.Errorf("release %s publishes no checksum for %s", rel.Tag, name)
		}
		i := slices.IndexFunc(rel.Assets, func(a struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		}) bool {
			return a.Name == name
		})
		if i < 0 {
			return "", fmt.Errorf("release %s has no %s", rel.Tag, name)
		}
		log.Info("fetching runner", "package", name)
		if err := download(ctx, rel.Assets[i].URL, dest, m[1]); err != nil {
			return "", err
		}
		if err := hasNode(dest); err != nil {
			_ = os.Remove(dest) // jobs keep the runner before it
			return "", err
		}
	}
	// Keep the two newest per OS.
	for ros := range oses {
		var files []string
		entries, _ := os.ReadDir(cfg.RunnerCache)
		for _, e := range entries {
			if m := runnerPkgRe.FindStringSubmatch(e.Name()); m != nil && m[1] == ros {
				files = append(files, e.Name())
			}
		}
		sort.Slice(files, func(i, j int) bool {
			a, b := runnerPkgRe.FindStringSubmatch(files[i]), runnerPkgRe.FindStringSubmatch(files[j])
			return slices.Compare([]int{atoi(a[2]), atoi(a[3]), atoi(a[4])}, []int{atoi(b[2]), atoi(b[3]), atoi(b[4])}) < 0
		})
		for _, f := range files[:max(0, len(files)-2)] {
			_ = os.Remove(filepath.Join(cfg.RunnerCache, f))
		}
	}
	return ver, nil
}

var nodeRe = regexp.MustCompile(`(?m)^(\./)?externals/node[0-9][0-9]/bin/node(\.exe)?$`)

// hasNode refuses a runner's package without the Node that the job-started hook checks jobs
// with (assets/hook), where the hook looks for it: every job would be refused.
func hasNode(pkg string) error {
	out, err := exec.Command("/usr/bin/tar", "-tf", pkg).Output() // reads a .zip too
	if err != nil {
		return fmt.Errorf("listing %s: %w", filepath.Base(pkg), err)
	}
	if !nodeRe.Match(out) {
		return fmt.Errorf("%s holds no Node where Paddock's check of each job needs it: Paddock needs an update for it", filepath.Base(pkg))
	}
	return nil
}

func getJSON(ctx context.Context, url string, out any) error {
	var b bytes.Buffer
	if err := fetch(ctx, url, &b); err != nil {
		return err
	}
	return json.Unmarshal(b.Bytes(), out)
}

// download writes url to dest only if its SHA-256 matches.
func download(ctx context.Context, url, dest, sha string) error {
	tmp := dest + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	h := sha256.New()
	err = fetch(ctx, url, io.MultiWriter(f, h))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != sha {
		err = fmt.Errorf("checksum mismatch for %s", url)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dest)
}

// buildBase makes the platform's next base from the pulled image: cloned, provisioned
// (provisionVM), tried as a job's VM (tryBase), and put in the base's place in one step
// (baseImage.install). Running jobs are unaffected: their clones are independent copies. note is
// what became of it, for its progress line.
func buildBase(ctx context.Context, cfg *Config, name string, p *Platform, log *slog.Logger, status func(string)) (note string, err error) {
	vm, b := BaseName(p.Image), baseOf(cfg, name)
	next := vm + nextBase
	fqn, err := tart(ctx, cfg, "fqn", p.Image)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(p.Provision))
	source := strings.TrimSpace(string(fqn)) + " " + hex.EncodeToString(sum[:8])
	if have := tartExists(ctx, cfg, vm); have && b.source() == source {
		log.Info("base up to date", "base", vm)
		return "ready", nil
	} else if r, ok := b.refused(); ok && have && r.Source == source {
		log.Info("base refused before", "base", vm, "why", r.Why)
		return keptPrevious, nil
	}
	b.drop(nextBase) // a run cut short
	if _, err := tart(ctx, cfg, "clone", p.Image, next); err != nil {
		return "", err
	}
	defer b.drop(nextBase)
	logf, err := os.Create(filepath.Join(cfg.LogDir, "provision-"+vm+".log"))
	if err != nil {
		return "", err
	}
	defer logf.Close()
	release, err := holdSlot(ctx, cfg, name, func() { status("waiting for a free " + platformTitle(name) + " slot") })
	if err != nil {
		return "", err
	}
	defer release() // its VM counts like a job's
	log.Info("provisioning", "base", vm)
	status("preparing")
	if err := provisionVM(ctx, cfg, next, p.Provision, logf); err != nil {
		return "", fmt.Errorf("provisioning failed (see %s): %w", logf.Name(), err)
	}
	status("trying it out")
	if bad := tryBase(ctx, cfg, name, next, logf); bad != nil {
		if ctx.Err() != nil {
			return "", bad
		}
		// The image, or this Mac? What the current base does now tells them apart.
		if !tartExists(ctx, cfg, vm) || tryBase(ctx, cfg, name, vm, logf) != nil {
			return "", fmt.Errorf("the new image's trial failed (see %s): %w", logf.Name(), bad)
		}
		log.Error("new image refused: it failed where the current one works", "base", vm, "err", bad)
		return keptPrevious, b.refuse(source, bad)
	}
	keep := freeDisk(cfg.StateDir) >= cfg.MinFreeDiskGB+imageHeadroomGB
	if err := b.install(source, keep); err != nil {
		return "", err
	}
	log.Info("base ready", "base", vm, "previous_kept", keep)
	return "ready", nil
}

const keptPrevious = "ready (the previous image: the newest one did not work)"

// provisionVM boots the VM name, runs script in it, and shuts it down with all of it on disk.
// However long it takes, as long as the VM keeps writing its disk or the log (stall.go);
// one that does neither for vmStall is stuck.
func provisionVM(ctx context.Context, cfg *Config, name, script string, logf *os.File) error {
	ctx, stuck := context.WithCancelCause(ctx)
	defer stuck(nil)
	go watchStall(ctx, stallCheck, vmStall, func() string { return dirProgress(tartDir(name)) + filesProgress(logf.Name()) },
		func() { stuck(errStuck("provisioning "+name, vmStall)) })
	run, err := tartBoot(ctx, cfg, name, logf)
	if err != nil {
		return err
	}
	if script != "" {
		cmd := exec.CommandContext(ctx, tartBin(cfg), "exec", "-i", name, "/bin/bash", "-l", "-s")
		cmd.Stdin = strings.NewReader(script + "\n")
		cmd.Stdout, cmd.Stderr = logf, logf
		err = cmd.Run()
	}
	if err == nil {
		// tartHalt gives the guest seconds to shut down, then stops it: this disk
		// becomes the base, so everything is on it first, however slowly the guest gets there.
		err = exec.CommandContext(ctx, tartBin(cfg), "exec", name, "sync").Run()
	}
	tartHalt(cfg, name, run)
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}

// trialScript is a job's start without a job: the runner's program runs, and the guest
// reaches GitHub, whatever GitHub answers.
const trialScript = `"$HOME/paddock-runner/bin/Runner.Listener" --version && ` +
	`curl -sS -o /dev/null --connect-timeout 10 --retry 30 --retry-delay 2 --retry-all-errors https://api.github.com/`

// tryBase boots a clone of the VM from as a job's VM of platform, and starts a runner in it
// as far as that goes without a job.
func tryBase(ctx context.Context, cfg *Config, platform, from string, logf *os.File) error {
	vm := &tartVM{cfg: cfg, p: cfg.Platforms[platform], platform: platform, name: BaseName(cfg.Platforms[platform].Image) + "-trial",
		from: from, log: logf}
	fmt.Fprintf(logf, "paddock: trying %s as a job's VM\n", from)
	_ = os.RemoveAll(tartDir(vm.name)) // a run cut short
	ctx, stuck := context.WithCancelCause(ctx)
	defer stuck(nil)
	go watchStall(ctx, stallCheck, vmStall, func() string { return vm.Progress() + filesProgress(logf.Name()) },
		func() { stuck(errStuck("trying "+from, vmStall)) })
	defer vm.Destroy()
	err := vm.Boot(ctx)
	if err == nil {
		err = vm.addRunner(ctx)
	}
	if err == nil {
		if err = command(ctx, logf, tartBin(cfg), "exec", vm.name, "/bin/bash", "-lc", trialScript).Run(); err != nil {
			err = fmt.Errorf("its runner did not run, or did not reach GitHub: %w", err)
		}
	}
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	if err != nil {
		fmt.Fprintf(logf, "paddock: %s failed: %v\n", from, err)
	}
	return err
}

func pruneLogs(dir string, age time.Duration) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > age {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
