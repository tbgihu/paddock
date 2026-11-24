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
	"strconv"
	"strings"
	"sync"
	"time"
)

// Maintain keeps the machine's inputs current; launchd runs it weekly.
//   - the newest actions/runner package per OS, verified against the SHA-256 the
//     release publishes (runners are registered with updates disabled, so this is
//     what keeps them current)
//   - each Tart image re-pulled, then provisioned into the base VM jobs clone
//   - old caches and job logs pruned
func Maintain(ctx context.Context, cfg *Config, log *slog.Logger) error {
	prog := newProgress(cfg)
	defer prog.finish()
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
		if free := FreeDiskGB(cfg.StateDir); free >= 0 && free < cfg.MinFreeDiskGB+imageHeadroomGB {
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
		if err := buildBase(ctx, cfg, name, p, log, func(d string) { prog.detail(name, d, -1) }); err != nil {
			fail(name, fmt.Errorf("%w (jobs keep the previous image)", err))
			continue
		}
		prog.done(name, "ready")
	}
	wg.Wait()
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

// buildBase clones the pulled image, runs the platform's provisioning script in
// it once, and swaps the result in as the base VM. Running jobs are unaffected:
// their clones are independent copies.
func buildBase(ctx context.Context, cfg *Config, name string, p *Platform, log *slog.Logger, status func(string)) (err error) {
	base := BaseName(p.Image)
	// Rebuild only when the pulled image (its digest) or the provisioning changed.
	fqn, err := tart(ctx, cfg, "fqn", p.Image)
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(p.Provision))
	source := strings.TrimSpace(string(fqn)) + " " + hex.EncodeToString(sum[:8])
	stamp := filepath.Join(cfg.StateDir, base+".source")
	if old, _ := os.ReadFile(stamp); string(old) == source && tartExists(ctx, cfg, base) {
		log.Info("base up to date", "base", base)
		return nil
	}
	defer func() {
		if err == nil {
			_ = os.WriteFile(stamp, []byte(source), 0o644)
		}
	}()
	next := base + "-next"
	_, _ = tart(ctx, cfg, "delete", next)
	if _, err := tart(ctx, cfg, "clone", p.Image, next); err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			_, _ = tart(context.Background(), cfg, "delete", next)
		}
	}()
	logf, err := os.Create(filepath.Join(cfg.LogDir, "provision-"+base+".log"))
	if err != nil {
		return err
	}
	defer logf.Close()
	log.Info("provisioning", "base", base)
	release, err := holdSlot(ctx, cfg, name, func() { status("waiting for a free " + platformTitle(name) + " slot") })
	if err != nil {
		return err
	}
	defer release() // its VM counts like a job's
	status("preparing")
	// However long it takes, as long as the VM keeps writing its disk or the log
	// (stall.go); one that does neither for vmStall is stuck.
	ctx, stuck := context.WithCancelCause(ctx)
	defer stuck(nil)
	go watchStall(ctx, stallCheck, vmStall, func() string { return dirProgress(tartDir(next)) + filesProgress(logf.Name()) },
		func() { stuck(errStuck("provisioning "+base, vmStall)) })
	run, err := tartBoot(ctx, cfg, next, logf)
	if err != nil {
		return err
	}
	if p.Provision != "" {
		cmd := exec.CommandContext(ctx, tartBin(cfg), "exec", "-i", next, "/bin/bash", "-l", "-s")
		cmd.Stdin = strings.NewReader(p.Provision + "\n")
		cmd.Stdout, cmd.Stderr = logf, logf
		err = cmd.Run()
	}
	if err == nil {
		// tartHalt gives the guest seconds to shut down, then stops it: this disk
		// becomes the base, so everything is on it first, however slowly the guest gets there.
		err = exec.CommandContext(ctx, tartBin(cfg), "exec", next, "sync").Run()
	}
	tartHalt(cfg, next, run)
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	if err != nil {
		return fmt.Errorf("provisioning failed (see %s): %w", logf.Name(), err)
	}
	_, _ = tart(ctx, cfg, "delete", base)
	if _, err := tart(ctx, cfg, "rename", next, base); err != nil {
		return err
	}
	ok = true
	log.Info("base ready", "base", base)
	return nil
}

// WindowsISO is where setup puts a Mac's Windows ISO.
func WindowsISO(p *Platform) string { return filepath.Join(filepath.Dir(p.BaseDisk), "windows.iso") }

// buildWindows builds this Mac's Windows base image from its ISO, once: every Mac makes
// its own (about an hour, unattended). The ISO is deleted afterwards (8 GB); a rebuild
// takes a fresh one, which is what one wants for a newer Windows anyway.
func buildWindows(ctx context.Context, cfg *Config, p *Platform, log *slog.Logger, prog *progressWriter, id string) error {
	if fileExists(p.BaseDisk) {
		prog.done(id, "ready")
		return nil
	}
	iso := WindowsISO(p)
	if !fileExists(iso) {
		prog.skip(id, "waiting for the Windows ISO (paddock setup)")
		return nil
	}
	if free := FreeDiskGB(cfg.StateDir); free >= 0 && free < cfg.MinFreeDiskGB+imageHeadroomGB {
		return fmt.Errorf("not enough free disk: %d GB, needs %d", free, cfg.MinFreeDiskGB+imageHeadroomGB)
	}
	if err := wallHolds(wall); err != nil {
		return err
	}
	logf, err := os.Create(filepath.Join(cfg.LogDir, "windows-build.log"))
	if err != nil {
		return err
	}
	defer logf.Close()
	screen := filepath.Join(cfg.LogDir, "windows-screen.png")
	log.Info("building the Windows image", "log", logf.Name(), "screen", screen)
	prog.start(id, "starting")
	script := filepath.Join(filepath.Dir(cfg.BinDir), "windows", "build-image.sh")
	cmd := exec.CommandContext(ctx, "/bin/bash", script, iso, filepath.Dir(p.BaseDisk), cfg.QemuPrefix)
	cmd.Env = append(os.Environ(), "SCREENSHOT="+screen, "VCPUS="+strconv.Itoa(cfg.VCPUs("windows")), "WALL="+wall)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(out)
	last := ""
	for sc.Scan() {
		line := sc.Text()
		fmt.Fprintln(logf, line)
		if strings.TrimSpace(line) != "" {
			last = line
		}
		if stage, ok := strings.CutPrefix(line, "==> "); ok {
			prog.detail(id, stage, -1)
		}
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("build failed: %s (see %s, and its screen %s)", strings.TrimSpace(last), logf.Name(), screen)
	}
	_ = os.Remove(iso)
	log.Info("Windows image ready")
	prog.done(id, "ready")
	return nil
}

func pruneLogs(dir string, age time.Duration) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > age {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
