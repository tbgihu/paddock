package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// ------------------------------------------------------------------ policy

func TestEligible(t *testing.T) {
	base := func() Repo {
		r := Repo{Private: true, Visibility: "private"}
		r.Owner.Login = "me"
		return r
	}
	if r := base(); !r.Eligible("ME") {
		t.Fatal("own private repo must be served")
	}
	for name, mut := range map[string]func(*Repo){
		"public":   func(r *Repo) { r.Private, r.Visibility = false, "public" },
		"internal": func(r *Repo) { r.Visibility = "internal" },
		"fork":     func(r *Repo) { r.Fork = true },
		"archived": func(r *Repo) { r.Archived = true },
		"disabled": func(r *Repo) { r.Disabled = true },
		"other":    func(r *Repo) { r.Owner.Login = "someone" },
	} {
		r := base()
		mut(&r)
		if r.Eligible("me") {
			t.Errorf("%s repo must not be served", name)
		}
	}
}

func TestBaseName(t *testing.T) {
	for in, want := range map[string]string{
		"ghcr.io/cirruslabs/macos-tahoe-xcode:latest":  "paddock-base-macos-tahoe-xcode-latest",
		"ghcr.io/cirruslabs/ubuntu-runner-arm64:24.04": "paddock-base-ubuntu-runner-arm64-24-04",
	} {
		if got := BaseName(in); got != want {
			t.Errorf("BaseName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRunnerPackagePicksNewest(t *testing.T) {
	d := t.TempDir()
	for _, f := range []string{"actions-runner-osx-arm64-2.9.10.tar.gz", "actions-runner-osx-arm64-2.10.1.tar.gz",
		"actions-runner-osx-arm64-2.10.0.tar.gz", "actions-runner-win-arm64-2.99.0.zip", "junk"} {
		os.WriteFile(filepath.Join(d, f), nil, 0o644)
	}
	if p, _ := RunnerPackage(d, "osx"); !strings.HasSuffix(p, "2.10.1.tar.gz") {
		t.Errorf("osx: %s", p)
	}
	if p, _ := RunnerPackage(d, "win"); !strings.HasSuffix(p, "2.99.0.zip") {
		t.Errorf("win: %s", p)
	}
	if _, err := RunnerPackage(d, "linux"); err == nil {
		t.Error("linux: want error")
	}
}

// A Tart whose exec takes only so much on its stdin (2.43.0 drops its connection past some
// 35 MB) still gets the runner's package, whole: it goes in pieces.
func TestUnpackSendsTheRunnerInPieces(t *testing.T) {
	old := pushChunk
	pushChunk = 1 << 10
	t.Cleanup(func() { pushChunk = old })
	d := shortDir(t)
	home := filepath.Join(d, "home")
	if err := os.MkdirAll(filepath.Join(home, "paddock-runner", "stale"), 0o755); err != nil {
		t.Fatal(err)
	}
	// tart exec [-i] NAME COMMAND...: the guest is this Mac, its home a directory; an exec
	// given more than two pieces' worth of stdin fails, as Tart's does.
	tart := fmt.Sprintf(`#!/bin/sh
[ "$1" = exec ] || exit 2
shift
[ "$1" = -i ] && shift
shift
export HOME=%q
in=$(mktemp %q) || exit 2
cat > "$in"
[ "$(wc -c < "$in")" -le 2048 ] || { echo "Error: unavailable (14): Transport became inactive" >&2; exit 1; }
echo x >> %q
"$@" < "$in"
`, home, filepath.Join(d, "in.XXXXXX"), filepath.Join(d, "execs"))
	if err := os.WriteFile(filepath.Join(d, "tart"), []byte(tart), 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(d, "src")
	want := make([]byte, 5000) // random: it does not compress, so the package is five pieces
	rand.Read(want)
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "run.sh"), want, 0o755); err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(d, "runner.tar.gz")
	if out, err := exec.Command("/usr/bin/tar", "-czf", pkg, "-C", src, "run.sh").CombinedOutput(); err != nil {
		t.Fatalf("tar: %v: %s", err, out)
	}
	f, err := os.Open(pkg)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var log bytes.Buffer
	v := &tartVM{cfg: &Config{BinDir: d}, name: "vm", log: &log}
	if err := v.unpack(context.Background(), f); err != nil {
		t.Fatalf("unpack: %v: %s", err, log.String())
	}
	got, _ := os.ReadFile(filepath.Join(home, "paddock-runner", "run.sh"))
	if !bytes.Equal(got, want) {
		t.Errorf("the runner arrived as %d bytes, not its %d", len(got), len(want))
	}
	if _, err := os.Stat(filepath.Join(home, "paddock-runner", "stale")); err == nil {
		t.Error("an earlier try's runner was left in place")
	}
	if _, err := os.Stat(filepath.Join(home, "paddock-runner.tgz")); err == nil {
		t.Error("the package was left in the guest")
	}
	if execs, _ := os.ReadFile(filepath.Join(d, "execs")); len(execs) < 2*6 {
		t.Errorf("%d execs for a package of five pieces and its unpacking", len(execs)/2)
	}
}

func TestConfigMergesPlatforms(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.json")
	os.WriteFile(p, []byte(`{"owner":"me","app_id":"1","idle_timeout":"3m",
		"platforms":{"linux":{"memory_gb":6},"windows":null}}`), 0o644)
	c, err := loadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Platforms["linux"].MemoryGB != 6 || c.Platforms["linux"].Image == "" || c.Platforms["linux"].Max != 3 {
		t.Errorf("linux not merged: %+v", c.Platforms["linux"])
	}
	if _, ok := c.Platforms["windows"]; ok {
		t.Error("windows: null should switch it off")
	}
	if c.IdleTimeout.Duration != 3*time.Minute || c.Label("macos") != "paddock-macos" || c.ScaleSetName("macos") != "studio-macos" {
		t.Error("durations or labels wrong")
	}
	os.WriteFile(p, []byte(`{"owner":"me"}`), 0o644)
	if _, err := loadConfig(p); err == nil {
		t.Error("missing app_id must fail")
	}
	os.WriteFile(p, []byte(`{"owner":"me","app_id":"1","platforms":{"linux":{"memroy_gb":4}}}`), 0o644)
	if _, err := loadConfig(p); err == nil {
		t.Error("a misspelled key must fail")
	}
	os.WriteFile(p, []byte(`{"owner":"me","app_id":"1","platforms":{"linux":{"cpu":4},"macos":{"cpu":0}}}`), 0o644)
	if c, err := loadConfig(p); err != nil || c.VCPUs("linux") != 4 || c.VCPUs("macos") != 12 || c.VCPUs("windows") != windowsVCPUs {
		t.Errorf("cpu override: %v", err)
	}
	os.WriteFile(p, []byte(`{"owner":"me","app_id":"1","platforms":{"linux":{"cpu":13}}}`), 0o644)
	if _, err := loadConfig(p); err == nil {
		t.Error("more vCPUs than the Mac has cores must fail")
	}
}

// Setup treats a Mac as new only without a config or without an App in it: one whose
// config has an App but doesn't load is reported, never given a second App.
func TestSetupConfig(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	if c, existing, err := setupConfig(p); err != nil || existing || c.Host != "studio" {
		t.Errorf("no config: new (%v)", err)
	}
	for _, bad := range []string{`{"owner":"me","app_id":"1","no_such_key":1}`, `{"owner":"me","app_id":`} {
		os.WriteFile(p, []byte(bad), 0o600)
		if _, existing, err := setupConfig(p); err == nil || existing {
			t.Errorf("%s: must be reported, not set up as new", bad)
		}
	}
	os.WriteFile(p, []byte(`{"host":"mini"}`), 0o600)
	if c, existing, err := setupConfig(p); err != nil || existing || c.Host != "mini" {
		t.Errorf("no App yet: new, keeping the name (%v)", err)
	}
}

func TestPoolLimitsAndWakes(t *testing.T) {
	p := NewPool(10, map[string]*Platform{"macos": {MemoryGB: 4, Max: 2}, "linux": {MemoryGB: 4, Max: 5}})
	if !p.TryAcquire("macos") || !p.TryAcquire("macos") || p.TryAcquire("macos") {
		t.Fatal("macos max 2")
	}
	if p.Free("linux") != 0 || p.TryAcquire("linux") { // 8 of 10 GB used
		t.Fatal("memory budget not enforced")
	}
	w := p.Subscribe()
	p.Release("macos")
	select {
	case <-w:
	default:
		t.Fatal("release did not wake subscriber")
	}
	if p.Free("linux") != 1 || p.Free("macos") != 1 { // 4 of 10 GB used
		t.Fatalf("free: linux %d macos %d", p.Free("linux"), p.Free("macos"))
	}
}

// ------------------------------------------------------------------ supervisor

type fakeAPI struct {
	mu      sync.Mutex
	jit     int
	removed []int64
	created int
	deleted int
	sets    map[string]string // the scale sets created: name -> their one label
	running atomic.Bool       // a job runs on every runner: none can be removed
}

func (f *fakeAPI) GetRunnerScaleSet(context.Context, int, string) (*scaleset.RunnerScaleSet, error) {
	return nil, nil
}
func (f *fakeAPI) CreateRunnerScaleSet(_ context.Context, s *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created++
	want := map[string]string{"studio-macos": "paddock-macos", "studio-macos-pin": "studio-macos"}
	if len(s.Labels) != 1 || want[s.Name] != s.Labels[0].Name || !s.RunnerSetting.DisableUpdate {
		panic("bad scale set")
	}
	if f.sets == nil {
		f.sets = map[string]string{}
	}
	f.sets[s.Name] = s.Labels[0].Name
	return &scaleset.RunnerScaleSet{ID: 7, Name: s.Name, Labels: s.Labels}, nil
}
func (f *fakeAPI) UpdateRunnerScaleSet(_ context.Context, id int, s *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	return s, nil
}
func (f *fakeAPI) DeleteRunnerScaleSet(context.Context, int) error {
	f.mu.Lock()
	f.deleted++
	f.mu.Unlock()
	return nil
}
func (f *fakeAPI) GenerateJitRunnerConfig(_ context.Context, s *scaleset.RunnerScaleSetJitRunnerSetting, id int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jit++
	return &scaleset.RunnerScaleSetJitRunnerConfig{Runner: &scaleset.RunnerReference{ID: 100 + f.jit, Name: s.Name},
		EncodedJITConfig: "jit-" + s.Name}, nil
}
func (f *fakeAPI) RemoveRunner(_ context.Context, id int64) error {
	if f.running.Load() {
		return scaleset.JobStillRunningError
	}
	f.mu.Lock()
	f.removed = append(f.removed, id)
	f.mu.Unlock()
	return nil
}

type fakeSession struct {
	msgs     chan *scaleset.RunnerScaleSetMessage
	acquired atomic.Int64
	maxCap   atomic.Int64
	noQueue  atomic.Bool  // GitHub's outage: sessions come without their message queue
	polls    atomic.Int64 // GetMessage calls
}

func (s *fakeSession) GetMessage(ctx context.Context, last, maxCap int) (*scaleset.RunnerScaleSetMessage, error) {
	s.polls.Add(1)
	s.maxCap.Store(int64(maxCap))
	select {
	case m := <-s.msgs:
		return m, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(50 * time.Millisecond):
		return nil, nil // long poll timed out
	}
}
func (s *fakeSession) DeleteMessage(context.Context, int) error { return nil }
func (s *fakeSession) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) {
	s.acquired.Add(int64(len(ids)))
	return ids, nil
}
func (s *fakeSession) Session() scaleset.RunnerScaleSetSession {
	q := scaleset.RunnerScaleSetSession{SessionID: uuid.New(), Statistics: &scaleset.RunnerScaleSetStatistic{},
		MessageQueueURL: "https://broker.example/queue", MessageQueueAccessToken: "token"}
	if s.noQueue.Load() {
		q.MessageQueueURL, q.MessageQueueAccessToken = "", ""
	}
	return q
}
func (s *fakeSession) Close(context.Context) error { return nil }

type fakeVM struct {
	name      string
	finish    chan struct{} // closed = the runner finishes its job and exits
	destroyed *atomic.Int64
	got       *sync.Map
	notices   *sync.Map
	log       *os.File
	hang      bool          // Boot never sees the guest come up
	progress  *atomic.Int64 // what the guest has written
	idle      *atomic.Bool  // its host process says the guest is idle
	unreached *atomic.Bool  // its runner can't reach GitHub: it never listens
	broken    *atomic.Bool  // its runner's package does not unpack: the runner never starts
}

func (v *fakeVM) Boot(ctx context.Context) error {
	if v.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}
func (v *fakeVM) Run(ctx context.Context, jit, notice string, launched func()) error {
	v.got.Store(v.name, jit)
	v.notices.Store(v.name, notice)
	if v.broken.Load() {
		return errors.New("unpack runner: exit status 1")
	}
	launched()
	if !v.unreached.Load() {
		fmt.Fprintln(v.log, "2026-11-26 12:00:00Z: "+listenLine)
	}
	select {
	case <-v.finish:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (v *fakeVM) Destroy()                                 { v.destroyed.Add(1) }
func (v *fakeVM) HostPID() int                             { return os.Getpid() }
func (v *fakeVM) GuestUsedMB(context.Context) (int, error) { return 1500, nil }
func (v *fakeVM) Peaks() (int, int)                        { return 100, 1500 }
func (v *fakeVM) Progress() string                         { return fmt.Sprint(v.progress.Load()) }
func (v *fakeVM) Activity() (float64, bool, bool)          { return 0, false, v.idle.Load() }

type harness struct {
	t         *testing.T
	c         *Controller
	s         *Supervisor
	api       *fakeAPI
	sess      *fakeSession
	finish    chan struct{}
	destroyed atomic.Int64
	jits      sync.Map
	notices   sync.Map
	public    atomic.Bool
	vars      *fakeVars                      // the control repository's Actions variables
	appVars   *fakeVars                      // the served repository's
	actions   *fakeActions                   // the served repository's runs, jobs and commit statuses
	hang      atomic.Bool                    // VMs never finish booting
	progress  atomic.Int64                   // what the VMs have written
	idle      atomic.Bool                    // the VMs' guests sit idle
	unreached atomic.Bool                    // the VMs' runners can't reach GitHub
	broken    atomic.Bool                    // the VMs can't start their runner
	opens     atomic.Int64                   // sessions opened
	openHook  atomic.Pointer[func() Session] // the session to open instead of sess
}

func newHarness(t *testing.T, maxMacOS int) *harness {
	h := &harness{t: t, api: &fakeAPI{}, sess: &fakeSession{msgs: make(chan *scaleset.RunnerScaleSetMessage, 8)},
		finish: make(chan struct{}), vars: &fakeVars{vars: map[string]variable{}},
		appVars: &fakeVars{vars: map[string]variable{}}, actions: &fakeActions{jobs: map[int64][]Job{}}}
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	keyPath := filepath.Join(t.TempDir(), "k.pem")
	os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/users/me/installation":
			tok, _, err := jwt.NewParser().ParseUnverified(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), jwt.MapClaims{})
			if err != nil || tok.Claims.(jwt.MapClaims)["iss"] != "1" {
				w.WriteHeader(401)
				return
			}
			io.WriteString(w, `{"id":42}`)
		case r.URL.Path == "/app/installations/42/access_tokens":
			io.WriteString(w, `{"token":"t","expires_at":"`+time.Now().Add(time.Hour).Format(time.RFC3339)+`"}`)
		case r.URL.Path == "/repos/me/app":
			vis, priv := "private", true
			if h.public.Load() {
				vis, priv = "public", false
			}
			json.NewEncoder(w).Encode(map[string]any{"full_name": "me/app", "private": priv, "visibility": vis,
				"owner": map[string]string{"login": "me"}})
		case strings.HasPrefix(r.URL.Path, "/repos/me/ci/actions/variables"):
			h.vars.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.Path, "/repos/me/app/actions/variables"):
			h.appVars.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.Path, "/repos/me/app/"):
			h.actions.ServeHTTP(w, r)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	cfg := defaultConfig()
	cfg.Owner, cfg.AppID, cfg.AppKey = "me", "1", keyPath
	cfg.StateDir, cfg.LogDir = shortDir(t), t.TempDir() // short: a socket's path holds 104 bytes
	cfg.Platforms["macos"].Max = maxMacOS
	os.MkdirAll(filepath.Join(cfg.StateDir, "runners"), 0o755)
	os.MkdirAll(filepath.Join(cfg.LogDir, "jobs"), 0o755)
	c, err := NewController(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	c.gh.apiURL = srv.URL
	c.control, c.known = "me/ci", map[string]string{"app": "app"}
	c.load.speed = &Speed{Single: 100, All: 1000} // 10 performance cores' worth
	c.coord.checked = true                        // the App has every permission
	h.c = c
	h.s = h.start(false, func() Session {
		if f := h.openHook.Load(); f != nil {
			return (*f)()
		}
		return h.sess
	})
	return h
}

// start serves me/app's macOS pool set (or, with pin, its pin set) on the harness's
// Mac, with the session open gives, and VMs that share the harness's controls.
func (h *harness) start(pin bool, open func() Session) *Supervisor {
	name, label := h.c.cfg.ScaleSetName("macos"), h.c.cfg.Label("macos")
	if pin {
		name, label = h.c.cfg.PinSetName("macos"), h.c.cfg.PinLabel("macos")
	}
	s := &Supervisor{c: h.c, repo: "me/app", platform: "macos", name: name, label: label, pin: pin, api: h.api,
		log: slog.New(slog.DiscardHandler),
		open: func(context.Context, int) (Session, error) {
			h.opens.Add(1)
			return open(), nil
		},
		newVM: func(_, name string, log *os.File) (VM, error) {
			return &fakeVM{name: name, finish: h.finish, destroyed: &h.destroyed, got: &h.jits, notices: &h.notices, log: log,
				hang: h.hang.Load(), progress: &h.progress, idle: &h.idle, unreached: &h.unreached, broken: &h.broken}, nil
		}}
	h.c.mu.Lock()
	h.c.sups[setKey{"me/app", "macos", pin}] = s
	h.c.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	s.Start(ctx)
	h.t.Cleanup(func() { cancel(); s.Stop(false) })
	return s
}

// fakeVars is GitHub's Actions variables API for one repository, with ETags.
type fakeVars struct {
	mu                    sync.Mutex
	vars                  map[string]variable
	reads, notMod, writes int
}

func (f *fakeVars) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, name, _ := strings.Cut(r.URL.Path, "/actions/variables")
	name = strings.TrimPrefix(name, "/")
	switch {
	case r.Method == "GET" && name == "":
		f.reads++
		names := sortedKeys(f.vars)
		list := []variable{}
		for _, n := range names {
			list = append(list, f.vars[n])
		}
		b, _ := json.Marshal(map[string]any{"total_count": len(list), "variables": list})
		etag := fmt.Sprintf(`"%x"`, sha256.Sum256(b))
		if r.Header.Get("If-None-Match") == etag {
			f.notMod++
			w.WriteHeader(304)
			return
		}
		w.Header().Set("ETag", etag)
		w.Write(b)
	case r.Method == "GET":
		f.reads++
		v, ok := f.vars[name]
		if !ok {
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(v)
	case r.Method == "PATCH" || r.Method == "POST":
		var v variable
		json.NewDecoder(r.Body).Decode(&v)
		if _, ok := f.vars[v.Name]; (r.Method == "PATCH") != ok {
			w.WriteHeader(map[bool]int{true: 404, false: 409}[r.Method == "PATCH"])
			return
		}
		f.writes++
		f.vars[v.Name] = variable{Name: v.Name, Value: v.Value, UpdatedAt: time.Now().Truncate(time.Second)}
		w.WriteHeader(204)
	case r.Method == "DELETE":
		f.writes++
		if _, ok := f.vars[name]; !ok {
			w.WriteHeader(404)
			return
		}
		delete(f.vars, name)
		w.WriteHeader(204)
	}
}

func (f *fakeVars) set(name string, v any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := json.Marshal(v)
	f.vars[name] = variable{Name: name, Value: string(b)}
}

func (f *fakeVars) get(name string, v any) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	x, ok := f.vars[name]
	if ok && v != nil {
		json.Unmarshal([]byte(x.Value), v)
	}
	return ok
}

func (f *fakeVars) count() (reads, notModified, writes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads, f.notMod, f.writes
}

func (h *harness) send(m *scaleset.RunnerScaleSetMessage) { h.sess.msgs <- m }

func (h *harness) eventually(what string, cond func() bool) {
	h.t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	h.t.Fatalf("timed out waiting for: %s", what)
}

func (h *harness) runners() map[string]Runner {
	st := h.s.snapshot()
	m := map[string]Runner{}
	for _, r := range st.Runners {
		m[r.Name] = r
	}
	return m
}

// busyRunner has GitHub assign a job and start it, and returns its runner, the only VM
// that h.finish ends: those after it never finish booting.
func (h *harness) busyRunner() (name string) {
	h.t.Helper()
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: stats(1)})
	h.eventually("a runner online", func() bool {
		for n, r := range h.runners() {
			name = n
			return r.State == "idle"
		}
		return false
	})
	h.hang.Store(true)
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 2, JobStartedMessages: []*scaleset.JobStarted{{RunnerName: name}},
		Statistics: stats(1)})
	h.eventually("busy", func() bool { return h.runners()[name].State == "busy" })
	return name
}

func available(repo string) *scaleset.JobAvailable {
	j := &scaleset.JobAvailable{}
	j.RunnerRequestID, j.OwnerName, j.RepositoryName = 1, "me", repo
	return j
}

func stats(assigned int) *scaleset.RunnerScaleSetStatistic {
	return &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: assigned}
}

func TestJobLifecycle(t *testing.T) {
	h := newHarness(t, 2)
	h.eventually("scale set created", func() bool { h.api.mu.Lock(); defer h.api.mu.Unlock(); return h.api.created == 1 })
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 1, JobAvailableMessages: []*scaleset.JobAvailable{available("app")},
		Statistics: stats(1)})
	h.eventually("job acquired", func() bool { return h.sess.acquired.Load() == 1 })
	var name string
	h.eventually("runner online with its JIT config", func() bool {
		for n, r := range h.runners() {
			if v, ok := h.jits.Load(n); ok && v == "jit-"+n && r.State == "idle" {
				name = n
				return true
			}
		}
		return false
	})
	if !strings.HasPrefix(name, "paddock-job-macos-") {
		t.Fatalf("runner name %q", name)
	}
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 2, JobStartedMessages: []*scaleset.JobStarted{{RunnerName: name}},
		Statistics: stats(1)})
	h.eventually("busy", func() bool { return h.runners()[name].State == "busy" })
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 3, JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: name, Result: "succeeded"}},
		Statistics: stats(0)})
	close(h.finish) // the ephemeral runner exits after its job
	h.eventually("VM destroyed, runner removed, slot freed", func() bool {
		running, _ := h.c.pool.Snapshot()
		h.api.mu.Lock()
		defer h.api.mu.Unlock()
		return h.destroyed.Load() == 1 && len(h.api.removed) == 1 && running["macos"] == 0 && len(h.runners()) == 0
	})
	if files, _ := filepath.Glob(filepath.Join(h.c.cfg.StateDir, "runners", "*.json")); len(files) != 0 {
		t.Errorf("runner still tracked on disk: %v", files)
	}
	// The result may come before the runner exits or after (unreported): the job is
	// recorded once, with it, either way.
	var jobs []JobMetric
	h.eventually("job recorded", func() bool {
		jobs = readJSONL(filepath.Join(metricsDir(h.c.cfg), "jobs.jsonl"), time.Time{}, func(j JobMetric) time.Time { return j.TS })
		return len(jobs) > 0
	})
	if len(jobs) != 1 || jobs[0].GuestPeakMB != 1500 || jobs[0].HostPeakMB <= 0 || jobs[0].Result != "succeeded" ||
		jobs[0].Platform != "macos" || jobs[0].Repo != "me/app" {
		t.Errorf("job metric: %+v", jobs)
	}
}

func TestCapacityQueuesAndWakes(t *testing.T) {
	h := newHarness(t, 1)
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: stats(2)})
	h.eventually("one runner (max 1)", func() bool { return len(h.runners()) == 1 })
	time.Sleep(100 * time.Millisecond)
	if n := len(h.runners()); n != 1 {
		t.Fatalf("%d runners started past capacity", n)
	}
	if got := h.sess.maxCap.Load(); got != 1 {
		t.Errorf("advertised capacity %d, want 1", got)
	}
	var first string
	for n := range h.runners() {
		first = n
	}
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 2, JobStartedMessages: []*scaleset.JobStarted{{RunnerName: first}}})
	h.eventually("busy", func() bool { return h.runners()[first].State == "busy" })
	close(h.finish)
	h.eventually("second runner starts once the slot frees", func() bool {
		for n := range h.runners() {
			if n != first {
				return true
			}
		}
		return false
	})
}

// A job assigned here while another ends gets its VM as that one's runner exits, and keeps
// it: JobCompleted's count is already without the job that ended, so its runner's exit must
// not count it out again. GitHub offers a job left without a runner again only 5 minutes later.
func TestNextJobStartsAsOneEnds(t *testing.T) {
	for _, c := range []struct {
		name string
		room int
	}{{"full: it waits for the slot", 1}, {"with room: its VM boots already", 2}} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, c.room)
			first := h.busyRunner()
			h.send(&scaleset.RunnerScaleSetMessage{MessageID: 3, JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: first, Result: "succeeded"}},
				Statistics: stats(1)}) // the next job
			h.eventually("the first job completed, the next one's VM started if there is room", func() bool {
				r := h.runners()
				return r[first].State == "finishing" && len(r) == c.room
			})
			h.finish <- struct{}{}
			next := func() bool {
				r := h.runners()
				_, old := r[first]
				return len(r) == 1 && !old && h.destroyed.Load() == 1
			}
			h.eventually("the next job's VM", next)
			time.Sleep(100 * time.Millisecond)
			if !next() {
				t.Fatalf("the next job lost its VM: runners %v, %d VMs destroyed", h.runners(), h.destroyed.Load())
			}
		})
	}
}

// A runner may exit before GitHub's JobCompleted comes: its job gets no second VM.
func TestEndedJobGetsNoSecondVM(t *testing.T) {
	h := newHarness(t, 1)
	first := h.busyRunner()
	h.finish <- struct{}{}
	h.eventually("the runner gone", func() bool { _, ok := h.runners()[first]; return !ok })
	time.Sleep(100 * time.Millisecond)
	if r := h.runners(); len(r) != 0 {
		t.Fatalf("a VM for a job that ended: %v", r)
	}
}

// GitHub may deliver a job's messages again while its runner exits: it stays finished.
func TestRedeliveredJobStaysEnded(t *testing.T) {
	h := newHarness(t, 1)
	first := h.busyRunner()
	h.s.markCompleted(first, "succeeded")
	h.s.markStarted(first, "job")
	if r := h.runners()[first]; r.State != "finishing" {
		t.Fatalf("a job that ended started again: %+v", r)
	}
}

func TestScaleDownIdle(t *testing.T) {
	h := newHarness(t, 2)
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: stats(2)})
	h.eventually("two idle runners", func() bool {
		n := 0
		for _, r := range h.runners() {
			if r.State == "idle" {
				n++
			}
		}
		return n == 2
	})
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 2, Statistics: stats(0)}) // jobs canceled
	h.eventually("idle runners torn down", func() bool {
		return len(h.runners()) == 0 && h.destroyed.Load() == 2
	})
}

// One of two jobs is canceled, and GitHub has given the other to the runner Paddock would
// end, whose JobStarted is still to come: that runner stays, and the other goes once it comes.
func TestScaleDownSparesARunnerWithAJob(t *testing.T) {
	h := newHarness(t, 2)
	h.c.reachable("macos")
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: stats(2)})
	inState := func(state string) (names []string) {
		for n, r := range h.runners() {
			if r.State == state {
				names = append(names, n)
			}
		}
		return names
	}
	h.eventually("two idle runners", func() bool { return len(inState("idle")) == 2 })
	h.api.running.Store(true)
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 2, Statistics: stats(1)})
	h.eventually("one picked to go", func() bool { return len(inState("finishing")) == 1 })
	picked := inState("finishing")[0]
	time.Sleep(100 * time.Millisecond)
	if h.destroyed.Load() != 0 {
		t.Fatal("a runner with a job was ended")
	}
	h.api.running.Store(false)
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 3, JobStartedMessages: []*scaleset.JobStarted{{RunnerName: picked}},
		Statistics: stats(1)})
	h.eventually("the runner without a job gone", func() bool {
		r := h.runners()
		return len(r) == 1 && r[picked].State == "busy" && h.destroyed.Load() == 1
	})
}

func TestGuardRefusesPublicRepo(t *testing.T) {
	h := newHarness(t, 2)
	h.public.Store(true)
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 1, JobAvailableMessages: []*scaleset.JobAvailable{available("app")},
		Statistics: stats(1)})
	select {
	case <-h.c.rediscover: // it refused
	case <-time.After(20 * time.Second):
		t.Fatal("no rediscovery triggered")
	}
	if h.sess.acquired.Load() != 0 {
		t.Fatal("acquired a job for a public repository")
	}
}

func TestGuardRefusesForeignJob(t *testing.T) {
	h := newHarness(t, 2)
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 1, JobAvailableMessages: []*scaleset.JobAvailable{available("other")},
		Statistics: stats(1)})
	time.Sleep(200 * time.Millisecond)
	if h.sess.acquired.Load() != 0 {
		t.Fatal("acquired another repository's job")
	}
}

func TestStopRemovesScaleSet(t *testing.T) {
	h := newHarness(t, 2)
	h.eventually("scale set created", func() bool { h.api.mu.Lock(); defer h.api.mu.Unlock(); return h.api.created == 1 })
	h.s.Stop(true)
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	if h.api.deleted != 1 {
		t.Error("scale set not deleted")
	}
}

// ------------------------------------------------------------------ score

func TestEstimate(t *testing.T) {
	// 8 performance cores and 4 efficiency cores; all 12 together do 10 times one
	// performance core's work, so an efficiency core is worth half of one.
	sp := &Speed{Single: 100, All: 1000}
	for _, c := range []struct {
		name     string
		other    float64
		running  int
		critical bool
		cores    float64
	}{
		{name: "idle Mac: the job gets every core", cores: 10},
		{name: "the owner uses 4 cores, performance cores first", other: 4, cores: 6},
		{name: "the owner uses 10: all 8 performance cores and 2 efficiency cores", other: 10, cores: 1},
		{name: "the owner uses them all", other: 14, cores: 0},
		{name: "one job runs: two share", running: 1, cores: 5},
		{name: "owner and three jobs", other: 2, running: 3, cores: 2},
		{name: "critical memory pressure: only if nobody else can", critical: true, cores: 0},
	} {
		e := estimate(sp, 12, 8, c.other, c.running, c.critical)
		if math.Abs(e.Cores-c.cores) > 1e-9 || e.Speed != 100 || math.Abs(e.Score()-100*c.cores) > 1e-6 {
			t.Errorf("%s: %+v, want %.1f cores", c.name, e, c.cores)
		}
	}
	if e := estimate(nil, 12, 8, 0, 0, false); e.Score() != 0 {
		t.Errorf("no measurement must score 0, got %+v", e)
	}
	// One kind of core: each is worth what the benchmark says.
	if e := estimate(&Speed{Single: 100, All: 760}, 8, 8, 2, 0, false); math.Abs(e.Cores-5.6) > 1e-9 {
		t.Errorf("uniform cores: %+v", e)
	}
}

func TestSticky(t *testing.T) {
	pub := Estimate{Speed: 100, Cores: 10}
	if got := sticky(pub, Estimate{Speed: 100, Cores: 9.5}); got != pub {
		t.Errorf("a 5%% change must not republish: %+v", got)
	}
	if now := (Estimate{Speed: 100, Cores: 5}); sticky(pub, now) != now {
		t.Error("a job starting halves the estimate: republish")
	}
	if now := (Estimate{Speed: 100, Cores: 3}); sticky(Estimate{}, now) != now {
		t.Error("nothing published yet: publish")
	}
}

func peer(host string, age time.Duration, score float64, free int, now time.Time) Peer {
	return Peer{Host: host, TS: now.Add(-age).Unix(), Estimate: Estimate{Speed: 100, Cores: score / 100},
		Free: map[string]int{"linux": free}, Repos: []string{"app"}, Available: true}
}

func TestLeader(t *testing.T) {
	now := time.Now()
	studio := func(score float64) Peer { return peer("studio", 0, score, 1, now) }
	other := func(p Peer) Peer { p.Repos = []string{"web"}; return p }
	for _, c := range []struct {
		name   string
		macs   []Peer
		routes map[string]string
		want   string
	}{
		{"alone", []Peer{studio(500)}, nil, "studio"},
		{"the faster Mac leads", []Peer{studio(500), peer("mini", 0, 900, 1, now)}, nil, "mini"},
		{"within 10%: a tie, the name decides", []Peer{studio(500), peer("mini", 0, 540, 1, now)}, nil, "mini"},
		{"within 10%, the other way", []Peer{studio(540), peer("zed", 0, 500, 1, now)}, nil, "studio"},
		{"more than 10% beats the name", []Peer{studio(500), peer("aaa", 0, 440, 1, now)}, nil, "studio"},
		{"a full Mac doesn't lead", []Peer{studio(500), peer("mini", 0, 900, 0, now)}, nil, "studio"},
		{"nobody has room", []Peer{peer("studio", 0, 500, 0, now)}, nil, ""},
		{"a Mac that doesn't serve the repository", []Peer{studio(500), other(peer("mini", 0, 900, 1, now))}, nil, "studio"},
		{"routed to a slower Mac", []Peer{studio(900), peer("laptop", 0, 300, 1, now)}, map[string]string{"app": "laptop"}, "laptop"},
		{"routed to a full Mac: overflow, by score", []Peer{studio(900), peer("laptop", 0, 300, 0, now), peer("mini", 0, 100, 1, now)},
			map[string]string{"app": "laptop"}, "studio"},
		{"routed to an absent Mac: automatic", []Peer{studio(500), peer("mini", 0, 900, 1, now)}, map[string]string{"app": "gone"}, "mini"},
		{"routed to a Mac that doesn't serve it: automatic", []Peer{studio(500), other(peer("laptop", 0, 300, 1, now))},
			map[string]string{"app": "laptop"}, "studio"},
		{"another repository's route", []Peer{studio(500), peer("laptop", 0, 300, 1, now)}, map[string]string{"web": "laptop"}, "studio"},
		{"the fastest of three", []Peer{studio(500), peer("mini", 0, 900, 1, now), peer("laptop", 0, 1400, 1, now)}, nil, "laptop"},
		{"the fastest is full: the next", []Peer{studio(500), peer("mini", 0, 900, 1, now), peer("laptop", 0, 1400, 0, now)}, nil, "mini"},
		{"all score 0: the name decides", []Peer{studio(0), peer("mini", 0, 0, 1, now)}, nil, "mini"},
	} {
		if got := leader(c.macs, c.routes, "app", "linux"); got != c.want {
			t.Errorf("%s: leader %q, want %q", c.name, got, c.want)
		}
	}
}

// Whatever the pool's state, exactly one Mac with room leads, so no job is stranded
// while some Mac could take it.
func TestLeaderNeverStrands(t *testing.T) {
	now := time.Now()
	x := uint32(1)
	rnd := func(n int) int { x ^= x << 13; x ^= x >> 17; x ^= x << 5; return int(x % uint32(n)) }
	for range 5000 {
		var macs []Peer
		room := false
		for i := range 1 + rnd(5) {
			p := peer(string(rune('a'+i)), 0, float64(rnd(1000)), rnd(3), now)
			if rnd(5) == 0 {
				p.Repos = nil
			}
			room = room || (p.Free["linux"] > 0 && p.serves("app"))
			macs = append(macs, p)
		}
		routes := map[string]string{}
		if rnd(2) == 0 {
			routes["app"] = string(rune('a' + rnd(6)))
		}
		l := leader(macs, routes, "app", "linux")
		ok := !room && l == ""
		for _, m := range macs {
			ok = ok || (m.Host == l && m.Free["linux"] > 0 && m.serves("app"))
		}
		if !ok {
			t.Fatalf("leader %q of %+v (routes %v)", l, macs, routes)
		}
	}
}

// ------------------------------------------------------------------ coordination

func TestCoordination(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name   string
		peers  []Peer
		routes map[string]string
		leads  bool
	}{
		{name: "alone", leads: true},
		{name: "a faster Mac with room", peers: []Peer{peer("mini", 0, 2000, 1, now)}},
		{name: "a faster Mac, full", peers: []Peer{peer("mini", 0, 2000, 0, now)}, leads: true},
		{name: "a tie, mini comes first by name", peers: []Peer{peer("mini", 0, 1050, 1, now)}},
		{name: "a tie, studio comes first by name", peers: []Peer{peer("zed", 0, 1050, 1, now)}, leads: true},
		{name: "a stale faster Mac is ignored", peers: []Peer{peer("mini", 4*time.Minute, 2000, 1, now)}, leads: true},
		{name: "routed here, though mini is faster", peers: []Peer{peer("mini", 0, 2000, 1, now)},
			routes: map[string]string{"app": "studio"}, leads: true},
		{name: "routed to the slower laptop", peers: []Peer{peer("laptop", 0, 200, 1, now)},
			routes: map[string]string{"app": "laptop"}},
		{name: "routed to a stale laptop: automatic", peers: []Peer{peer("laptop", 5*time.Minute, 200, 1, now)},
			routes: map[string]string{"app": "laptop"}, leads: true},
		{name: "routed to a stale laptop, mini faster: automatic", routes: map[string]string{"app": "laptop"},
			peers: []Peer{peer("laptop", 5*time.Minute, 200, 1, now), peer("mini", 0, 2000, 1, now)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, 1)
			for _, p := range tc.peers {
				p.Free = map[string]int{"macos": p.Free["linux"]}
				h.vars.set(hostVar(p.Host), p)
			}
			for repo, host := range tc.routes {
				h.vars.set(routeVar(repo), Route{Repo: repo, Host: host})
			}
			if _, err := h.c.coordTick(context.Background(), "me/ci", now); err != nil {
				t.Fatal(err)
			}
			if got := h.c.leads("me/app", "macos"); got != tc.leads {
				t.Fatalf("leads = %v, want %v", got, tc.leads)
			}
			want := int64(0)
			if tc.leads {
				want = 1
			}
			h.eventually("GitHub told the capacity", func() bool { return h.sess.maxCap.Load() == want })
			var me Peer
			if !h.vars.get("PADDOCK_HOST_STUDIO", &me) || me.TS != now.Unix() || me.Free["macos"] != 1 ||
				!slices.Equal(me.Repos, []string{"app"}) || me.Score() != 1000 {
				t.Errorf("published %+v", me)
			}
			for _, p := range tc.peers {
				if !h.vars.get(hostVar(p.Host), nil) {
					t.Errorf("%s's variable removed before it expired", p.Host)
				}
			}
		})
	}
}

// told waits for a poll that starts after now and returns the capacity it tells GitHub.
func (h *harness) told(sess *fakeSession) int64 {
	h.t.Helper()
	from := sess.polls.Load()
	h.eventually("a new poll", func() bool { return sess.polls.Load() > from+1 })
	return sess.maxCap.Load()
}

// A job pinned to this Mac (`runs-on: studio-macos`) runs here though a faster Mac
// leads: it matches only this Mac's pin set, which has room whoever leads. A job for
// the pool's label matches only pool sets, and this Mac's offers no room to it.
func TestPinnedJobRunsOnANonLeader(t *testing.T) {
	h := newHarness(t, 1)
	now := time.Now()
	mini := peer("mini", 0, 2000, 1, now)
	mini.Free = map[string]int{"macos": 1}
	h.vars.set(hostVar("mini"), mini)
	if _, err := h.c.coordTick(context.Background(), "me/ci", now); err != nil {
		t.Fatal(err)
	}
	if h.c.leads("me/app", "macos") {
		t.Fatal("mini, faster and with room, leads")
	}
	pinSess := &fakeSession{msgs: make(chan *scaleset.RunnerScaleSetMessage, 8)}
	pin := h.start(true, func() Session { return pinSess })
	h.eventually("both scale sets created", func() bool { h.api.mu.Lock(); defer h.api.mu.Unlock(); return h.api.created == 2 })
	h.api.mu.Lock()
	sets := maps.Clone(h.api.sets)
	h.api.mu.Unlock()
	if sets["studio-macos"] != "paddock-macos" || sets["studio-macos-pin"] != "studio-macos" {
		t.Fatalf("scale sets and their labels: %v", sets)
	}
	if got := h.told(h.sess); got != 0 {
		t.Errorf("the pool set offers %d to the pool's jobs; mini leads", got)
	}
	if got := h.told(pinSess); got != 1 {
		t.Fatalf("the pin set offers %d, want 1", got)
	}
	pinSess.msgs <- &scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: stats(1)} // GitHub assigns the pinned job
	var name string
	h.eventually("the pinned job's runner online", func() bool {
		for _, r := range pin.snapshot().Runners {
			if r.State == "idle" {
				name = r.Name
				return true
			}
		}
		return false
	})
	if n := len(h.runners()); n != 0 {
		t.Errorf("the pool set started %d runners", n)
	}
	pinSess.msgs <- &scaleset.RunnerScaleSetMessage{MessageID: 2, JobStartedMessages: []*scaleset.JobStarted{{RunnerName: name}},
		Statistics: stats(1)}
	h.eventually("busy", func() bool { return len(pin.snapshot().Runners) == 1 && pin.snapshot().Runners[0].State == "busy" })
	if got := h.told(pinSess); got != 1 {
		t.Errorf("full: the pin set offers %d, want only its running job", got)
	}
	pinSess.msgs <- &scaleset.RunnerScaleSetMessage{MessageID: 3,
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: name, Result: "succeeded"}}, Statistics: stats(0)}
	close(h.finish)
	h.eventually("done, slot freed", func() bool {
		running, _ := h.c.pool.Snapshot()
		return len(pin.snapshot().Runners) == 0 && running["macos"] == 0
	})

	// Once this Mac leads (mini is full), its pool set offers room to the pool's jobs too.
	mini.Free, mini.TS = map[string]int{"macos": 0}, now.Add(time.Second).Unix()
	h.vars.set(hostVar("mini"), mini)
	if _, err := h.c.coordTick(context.Background(), "me/ci", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	h.eventually("the leader's pool set offers room", func() bool { return h.told(h.sess) == 1 })
}

// The pin set holds to what the Mac can start, as the pool set does: no room while the
// CPU rule, a pause or a drain holds new jobs back.
func TestPinSetHasOnlyRealRoom(t *testing.T) {
	h := newHarness(t, 1)
	pinSess := &fakeSession{msgs: make(chan *scaleset.RunnerScaleSetMessage, 8)}
	pin := h.start(true, func() Session { return pinSess })
	if got := h.told(pinSess); got != 1 {
		t.Fatalf("the pin set offers %d, want 1", got)
	}
	h.c.paused.Add(1)
	pin.capacityChanged()
	if got := h.told(pinSess); got != 0 {
		t.Errorf("paused: the pin set offers %d", got)
	}
	h.c.paused.Add(-1)
	pin.draining.Store(true)
	pin.capacityChanged()
	if got := h.told(pinSess); got != 0 {
		t.Errorf("draining: the pin set offers %d", got)
	}
}

// A Mac low on disk has room for nothing new, and says so alike to GitHub (the pool set and
// the pin set) and to the pool, whose other Macs then take the jobs; its running jobs still
// count.
func TestLowDiskHasNoRoom(t *testing.T) {
	h := newHarness(t, 2)
	ctx := context.Background()
	pinSess := &fakeSession{msgs: make(chan *scaleset.RunnerScaleSetMessage, 8)}
	pin := h.start(true, func() Session { return pinSess })
	h.busyRunner()
	h.eventually("room for one more", func() bool { return h.s.capacity() == 2 && pin.capacity() == 1 })
	zed := peer("zed", 0, 100, 1, time.Now()) // slower, with room
	zed.Free = map[string]int{"macos": 1}
	h.vars.set("PADDOCK_HOST_ZED", zed)
	if _, err := h.c.coordTick(ctx, "me/ci", time.Now()); err != nil {
		t.Fatal(err)
	}
	if !h.c.leads("me/app", "macos") {
		t.Fatal("with room, the fastest Mac leads")
	}
	diskFull.Store(true)
	t.Cleanup(func() { diskFull.Store(false) })
	if _, err := h.c.coordTick(ctx, "me/ci", time.Now()); err != nil {
		t.Fatal(err)
	}
	var me Peer
	if h.vars.get("PADDOCK_HOST_STUDIO", &me); me.Free["macos"] != 0 || me.Why["macos"] != "disk" {
		t.Errorf("the pool hears: %+v", me)
	}
	if h.c.leads("me/app", "macos") {
		t.Error("low on disk, this Mac still leads")
	}
	if got := h.s.capacity(); got != 1 {
		t.Errorf("the pool set offers %d, want its running job alone", got)
	}
	if got := pin.capacity(); got != 0 {
		t.Errorf("the pin set offers %d, want 0", got)
	}
	h.vars.mu.Lock()
	delete(h.vars.vars, "PADDOCK_HOST_ZED")
	h.vars.mu.Unlock()
	if _, err := h.c.coordTick(ctx, "me/ci", time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := h.s.capacity(); got != 1 {
		t.Errorf("alone, the pool set offers %d, want its running job alone", got)
	}
}

// A Mac that is not available keeps no pin set either, so a job pinned to it waits in
// GitHub's queue until it is available, or its repository is routed to it.
func TestUnavailableMacTakesNoPin(t *testing.T) {
	h := newHarness(t, 1)
	ctx := context.Background()
	both := []setKey{{"me/app", "macos", false}, {"me/app", "macos", true}}
	if got := h.c.setsFor("me/app", []string{"macos"}); !slices.Equal(got, both) {
		t.Fatalf("available: %v, want a pool set and a pin set", got)
	}
	if err := h.c.setAvailable(ctx, false); err != nil {
		t.Fatal(err)
	}
	if got := h.c.setsFor("me/app", []string{"macos"}); len(got) != 0 {
		t.Errorf("not available: %v, want none", got)
	}
	h.vars.set("PADDOCK_ROUTE_APP", Route{"app", "studio"})
	if _, err := h.c.coordTick(ctx, "me/ci", time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := h.c.setsFor("me/app", []string{"macos"}); !slices.Equal(got, both) {
		t.Errorf("not available, routed here: %v, want both", got)
	}
}

func TestCoordinationExpiresQuietMacs(t *testing.T) {
	h := newHarness(t, 1)
	now := time.Now()
	h.vars.set("PADDOCK_HOST_MINI", peer("mini", 11*time.Minute, 2000, 1, now))
	h.vars.set("PADDOCK_HOST_LAPTOP", peer("laptop", 2*time.Minute, 100, 1, now))
	h.vars.set("PADDOCK_HOST_FORGED", peer("mini", 0, 9000, 1, now)) // names another Mac: ignored
	if _, err := h.c.coordTick(context.Background(), "me/ci", now); err != nil {
		t.Fatal(err)
	}
	if h.vars.get("PADDOCK_HOST_MINI", nil) || !h.vars.get("PADDOCK_HOST_LAPTOP", nil) {
		t.Error("only the Mac quiet for over 10 minutes is removed")
	}
	if !h.c.leads("me/app", "macos") {
		t.Error("an expired or forged Mac must not hold CI up")
	}
}

// An idle Mac costs few requests: unchanged reads are 304s, and it writes only when
// something changed or its heartbeat is due, more often while others hold back for it.
func TestCoordinationCost(t *testing.T) {
	h := newHarness(t, 1)
	ctx, now := context.Background(), time.Now()
	tick := func(at time.Duration) {
		t.Helper()
		if _, err := h.c.coordTick(ctx, "me/ci", now.Add(at)); err != nil {
			t.Fatal(err)
		}
	}
	writes := func() int { _, _, w := h.vars.count(); return w }
	tick(0)
	if writes() != 1 {
		t.Fatal("first tick publishes")
	}
	tick(time.Second)
	tick(10 * time.Second)
	if _, notMod, w := h.vars.count(); w != 1 || notMod < 1 {
		t.Errorf("nothing changed: %d writes, %d 304s", w, notMod)
	}
	tick(70 * time.Second) // alone, nobody waits on this Mac
	if writes() != 1 {
		t.Error("alone: no heartbeat before 150 s")
	}
	tick(151 * time.Second)
	if writes() != 2 {
		t.Error("alone: heartbeat at 150 s")
	}
	// A slower Mac with room now holds back for this one: heartbeat every minute.
	zed := peer("zed", 0, 100, 1, now.Add(151*time.Second))
	zed.Free = map[string]int{"macos": 1}
	h.vars.set("PADDOCK_HOST_ZED", zed)
	tick(160 * time.Second)
	if writes() != 2 {
		t.Error("a peer appearing changes nothing of this Mac's")
	}
	tick(212 * time.Second)
	if w := writes(); w != 3 {
		t.Errorf("leading: heartbeat every minute, got %d writes", w)
	}
	// A job starts: the free slots change, published at once.
	if !h.c.pool.TryAcquire("macos") {
		t.Fatal("acquire")
	}
	tick(213 * time.Second)
	var me Peer
	if writes() != 4 || !h.vars.get("PADDOCK_HOST_STUDIO", &me) || me.Free["macos"] != 0 {
		t.Errorf("a change is published at once: %+v", me)
	}
	h.c.pool.Release("macos")
	h.c.leave(ctx, "me/ci")
	if h.vars.get("PADDOCK_HOST_STUDIO", nil) {
		t.Error("a Mac that stops removes its variable")
	}
}

// A Mac that is not available serves only the repositories routed to it, says so to
// the pool, and stays so across a restart; a desktop starts available, a laptop not.
func TestAvailable(t *testing.T) {
	h := newHarness(t, 1)
	ctx := context.Background()
	if !h.c.Available() || !h.c.takes("me/app") {
		t.Fatal("a desktop starts available, and serves every repository")
	}
	if err := h.c.setAvailable(ctx, false); err != nil {
		t.Fatal(err)
	}
	var me Peer
	if h.c.takes("me/app") || !h.vars.get("PADDOCK_HOST_STUDIO", &me) || me.Available {
		t.Errorf("off: serves nothing, and the pool hears of it: %+v", me)
	}
	h.vars.set("PADDOCK_ROUTE_APP", Route{"app", "studio"})
	if _, err := h.c.coordTick(ctx, "me/ci", time.Now()); err != nil {
		t.Fatal(err)
	}
	if !h.c.takes("me/app") || h.c.takes("me/web") {
		t.Error("off: a repository routed here is still served, and only that one")
	}
	restarted, err := NewController(h.c.cfg, slog.New(slog.DiscardHandler))
	if err != nil || restarted.Available() {
		t.Errorf("off survives a restart: %v", err)
	}
	if err := h.c.setAvailable(ctx, true); err != nil {
		t.Fatal(err)
	}
	if restarted, _ = NewController(h.c.cfg, slog.New(slog.DiscardHandler)); !restarted.Available() {
		t.Error("on survives a restart")
	}
	laptop := defaultConfigFor(Hardware{Name: "laptop", MemGB: 64, Cores: 16, Laptop: true})
	laptop.StateDir = t.TempDir()
	if availableNow(laptop) {
		t.Error("a laptop starts not available")
	}
}

func TestControlSocket(t *testing.T) {
	h := newHarness(t, 1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.c.serveControl(ctx)
	h.eventually("socket up", func() bool { _, err := os.Stat(controlSocket(h.c.cfg)); return err == nil })
	ask := func(req string) (string, error) { return controlRequest(h.c.cfg, req) }

	msg, err := ask("route app here")
	var r Route
	if err != nil || !h.vars.get("PADDOCK_ROUTE_APP", &r) || r != (Route{"app", "studio"}) || !strings.Contains(msg, "this Mac first") {
		t.Fatalf("route here: %q %v %+v", msg, err, r)
	}
	if !h.c.routedHere("me/app") {
		t.Error("the route is read back at once")
	}
	if msg, err = ask("route ME/App laptop"); err != nil || !strings.Contains(msg, "laptop isn't in the pool") {
		t.Errorf("route to an absent Mac: %q %v", msg, err)
	}
	if _, err = ask("route other here"); err == nil || !strings.Contains(err.Error(), "isn't a repository Paddock serves") {
		t.Errorf("unknown repository: %v", err)
	}
	if _, err = ask("route app Not_A_Mac"); err == nil {
		t.Error("a bad host name must fail")
	}
	if msg, err = ask("route app auto"); err != nil || h.vars.get("PADDOCK_ROUTE_APP", nil) || !strings.Contains(msg, "soonest") {
		t.Errorf("route auto: %q %v", msg, err)
	}
	if _, err = ask("available off"); err != nil || h.c.Available() {
		t.Errorf("available off: %v", err)
	}
	var me Peer
	if !h.vars.get("PADDOCK_HOST_STUDIO", &me) || me.Available {
		t.Errorf("available off published: %+v", me)
	}
	if _, err = ask("available on"); err != nil || !h.c.Available() {
		t.Errorf("available on: %v", err)
	}
	if _, err = ask("rm -rf /"); err == nil || err.Error() != "unknown request" {
		t.Errorf("unknown request: %v", err)
	}
	pause, err := controlHold(h.c.cfg, "pause")
	if err != nil || h.c.paused.Load() == 0 {
		t.Fatalf("pause: %v", err)
	}
	h.eventually("paused: no new capacity", func() bool { return h.sess.maxCap.Load() == 0 })
	pause.Close() // setup ended, however: the pause lapses
	h.eventually("pause lapsed", func() bool { return h.c.paused.Load() == 0 })
	h.eventually("capacity again", func() bool { return h.sess.maxCap.Load() > 0 })
}

func TestStatusShowsPoolAndRoutes(t *testing.T) {
	now := time.Now()
	st := &Status{Host: "studio", Estimate: Estimate{Speed: 100, Cores: 10}, Load: hostLoad{Other: 1.5},
		Me:     &Peer{Free: map[string]int{"linux": 6, "macos": 2}},
		Peers:  []Peer{peer("laptop", 0, 600, 2, now), peer("mini", 20*time.Minute, 900, 1, now)},
		Routes: map[string]string{"app": "laptop", "web": "mini"}}
	st.Peers[0].Available = false
	pool, routes := poolText(st), routesText(st)
	for _, want := range []string{fmt.Sprintf("%-12s score %5d = %4.1f cores x %5d   room: linux 6, macos 2", "studio", 1000, 10.0, 100),
		"your work uses 1.5", fmt.Sprintf("%-12s score %5d", "laptop", 600), "not available",
		fmt.Sprintf("%-12s not heard from for 20m0s: ignored", "mini")} {
		if !strings.Contains(pool, want) {
			t.Errorf("pool lacks %q:\n%s", want, pool)
		}
	}
	for _, want := range []string{fmt.Sprintf("%-20s -> laptop\n", "app"), fmt.Sprintf("%-20s -> mini  (mini isn't in the pool now: automatic)", "web")} {
		if !strings.Contains(routes, want) {
			t.Errorf("routes lack %q:\n%s", want, routes)
		}
	}
	if l := availableLine(false); !strings.Contains(l, "Not available") || !strings.Contains(l, "paddock available on") {
		t.Errorf("available line: %s", l)
	}
}

// ------------------------------------------------------------------ measuring

func TestSpeedIsMeasuredAndKept(t *testing.T) {
	cfg := defaultConfig()
	cfg.StateDir = t.TempDir()
	defer func(d time.Duration) { benchRound = d }(benchRound)
	benchRound = 20 * time.Millisecond
	h := hardware()
	if loadSpeed(cfg, h) != nil {
		t.Fatal("no measurement yet")
	}
	s, err := measureSpeed(cfg, h)
	if err != nil || s.Single <= 0 || s.All <= 0 {
		t.Fatalf("%+v %v", s, err)
	}
	if got := loadSpeed(cfg, h); got == nil || got.Single != s.Single {
		t.Error("measurement not kept")
	}
	h.Chip = "Apple M9"
	if loadSpeed(cfg, h) != nil {
		t.Error("a measurement belongs to its chip")
	}
	if a, b := benchData(), benchData(); len(a) != 256<<10 || !bytes.Equal(a, b) {
		t.Error("the benchmark's input must be fixed")
	}
}

func TestLoadParsing(t *testing.T) {
	out := []byte("              cpu    load average\n us sy id   1m   5m   15m\n 50 16 34  95.61 95.58 86.32\n 39 16 45  95.61 95.58 86.32\n")
	if busy, ok := parseIostat(out); !ok || math.Abs(busy-0.55) > 1e-9 {
		t.Errorf("iostat: %v %v", busy, ok)
	}
	if _, ok := parseIostat([]byte("garbage")); ok {
		t.Error("iostat garbage")
	}
	ps := parsePS([]byte("  119   0:00.15\n20573 110:58.53\n   7 1-02:03:04.50\n bad line here\n"))
	if ps[119] != 0.15 || math.Abs(ps[20573]-6658.53) > 1e-6 || math.Abs(ps[7]-(86400+7384.5)) > 1e-6 || len(ps) != 3 {
		t.Errorf("ps: %v", ps)
	}
	// 20573 used 10 s; 8 is new (started within the window); 119 has exited.
	if d := cpuDelta(map[int]float64{20573: 100, 119: 5}, map[int]float64{20573: 110, 8: 2}); d != 12 {
		t.Errorf("delta %v", d)
	}
}

func TestOOMKills(t *testing.T) {
	vmstat := []byte("pgfault 812\noom_kill 3\nnr_free_pages 5\n")
	if n := oomKills(vmstat); n != 3 {
		t.Errorf("oom_kill: %d", n)
	}
	if n := oomKills([]byte("pgfault 812\n")); n != 0 {
		t.Errorf("no oom_kill line: %d", n)
	}
	if m := outOfMemory(4, 3); !strings.Contains(m, "ran out of its 4 GB of memory") ||
		!strings.Contains(m, "3 processes") || !strings.Contains(m, `"memory_gb": 8`) {
		t.Errorf("message: %s", m)
	}
	if m := outOfMemory(4, 1); !strings.Contains(m, "ended a process") {
		t.Errorf("message: %s", m)
	}
}

// A runner whose guest can't resolve GitHub's names: its console says nothing, its _diag
// log says why, among repeats of the same retries.
func TestRunnerTrouble(t *testing.T) {
	diag := []byte(`[2026-11-27 22:53:01Z INFO BrokerMessageListener] Connecting to the Runner server...
[2026-11-27 22:53:31Z WARN GitHubActionsService] Attempt 1 of GET request to https://pipelines.example/_apis/connectionData failed (Socket Error: HostNotFound). The operation will be retried in 10.926 seconds.
[2026-11-27 22:54:01Z WARN GitHubActionsService] GET request to https://pipelines.example/_apis/connectionData timed out after 60 seconds.
[2026-11-27 22:55:01Z WARN GitHubActionsService] Attempt 2 of GET request to https://pipelines.example/_apis/connectionData failed (Socket Error: HostNotFound). The operation will be retried in 13.51 seconds.
[2026-11-27 22:55:01Z ERR  RunnerServer] System.TimeoutException: The HTTP request timed out after 00:01:00.
 ---> System.Threading.Tasks.TaskCanceledException: A task was canceled.
[2026-11-27 22:55:01Z ERR  RunnerServer] #####################################################
[2026-11-27 22:56:02Z WARN GitHubActionsService] GET request to https://pipelines.example/_apis/connectionData timed out after 60 seconds.
`)
	got := runnerTrouble(diag, 5)
	if len(got) != 3 || !strings.Contains(got[0], "Attempt 2") || !strings.Contains(got[0], "HostNotFound") ||
		!strings.Contains(got[1], "TimeoutException") || !strings.HasPrefix(got[2], "[2026-11-27 22:56:02Z WARN") {
		t.Errorf("trouble: %q", got)
	}
	if got := runnerTrouble(diag, 1); len(got) != 1 || !strings.Contains(got[0], "22:56:02Z") {
		t.Errorf("last one: %q", got)
	}
	if got := runnerTrouble([]byte("[2026-11-27 22:53:01Z INFO Runner] fine\n"), 5); len(got) != 0 {
		t.Errorf("no trouble: %q", got)
	}
}

func TestDrainingTakesNothingNew(t *testing.T) {
	h := newHarness(t, 2)
	h.c.reachable("macos") // its VMs have reached GitHub: the full room is offered (netFree)
	h.eventually("polling with capacity 2", func() bool { return h.sess.maxCap.Load() == 2 })
	h.s.draining.Store(true)
	h.s.capacityChanged()
	h.eventually("capacity 0 while draining", func() bool { return h.sess.maxCap.Load() == 0 })
	// A job GitHub assigned before the drain began is still served...
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: stats(1)})
	h.eventually("assigned job served", func() bool { return len(h.runners()) == 1 })
	// ...but GitHub is never offered room beyond the jobs already here.
	time.Sleep(100 * time.Millisecond)
	if c := h.sess.maxCap.Load(); c != 1 {
		t.Fatalf("draining advertised capacity %d, want 1 (its running job only)", c)
	}
}

func TestCapacityReport(t *testing.T) {
	cfg := defaultConfig()
	cfg.Host, cfg.StateDir = "studio", t.TempDir()
	if r := capacityReport(cfg, 14); !strings.Contains(r, "no data yet") {
		t.Fatalf("empty report:\n%s", r)
	}
	for i := range 20 {
		appendJSONL(filepath.Join(metricsDir(cfg), "jobs.jsonl"), JobMetric{TS: time.Now(), Platform: "linux",
			GuestPeakMB: 1000 + 50*i, HostPeakMB: 1500 + 50*i, JobSec: 60})
		appendJSONL(filepath.Join(metricsDir(cfg), "host.jsonl"), HostMetric{TS: time.Now(), AvailableMB: 20000 + 100*i})
	}
	r := capacityReport(cfg, 14)
	// p95 guest 1900 MB -> 1900*1.3+1024 = 3494 MB -> 4 GB; p95 host 2400 MB -> 2.34 GB -> 24/2.34 = 10
	if !strings.Contains(r, "memory_gb 4, up to 10 at once") {
		t.Errorf("recommendation:\n%s", r)
	}
	if !strings.Contains(r, "Host available memory") {
		t.Errorf("host summary missing:\n%s", r)
	}
}

func TestHostReadings(t *testing.T) {
	avail, load := hostAvailableMB(), load1()
	if avail <= 0 || avail > 1<<20 || load < 0 {
		t.Errorf("available %d MB, swap %d MB, load %.2f", avail, swapUsedMB(), load)
	}
	if rssMB(os.Getpid()) <= 0 {
		t.Error("rss of self")
	}
	t.Logf("available %d MB, swap %d MB, load %.2f", avail, swapUsedMB(), load)
}

// ------------------------------------------------------------------ stalls

func TestWatchStall(t *testing.T) {
	const every, window = 5 * time.Millisecond, 100 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// No progress at all: stuck, once, after about the window.
	var calls atomic.Int64
	start := time.Now()
	watchStall(ctx, every, window, func() string { return "same" }, func() { calls.Add(1) })
	if took := time.Since(start); calls.Load() != 1 || took < window || took > 20*window {
		t.Errorf("no progress: stuck called %d times, after %s", calls.Load(), took)
	}

	// Slow but steady: one change every third of the window, for ten windows.
	var n atomic.Int64
	slow, stop := context.WithTimeout(ctx, 10*window)
	defer stop()
	go func() {
		for slow.Err() == nil {
			time.Sleep(window / 3)
			n.Add(1)
		}
	}()
	watchStall(slow, every, window, func() string { return fmt.Sprint(n.Load()) }, func() { t.Error("slow progress counted as stuck") })

	// Progress, then none: stuck after the last sign.
	var m atomic.Int64
	calls.Store(0)
	go func() {
		for range 5 {
			time.Sleep(window / 3)
			m.Add(1)
		}
	}()
	start = time.Now()
	watchStall(ctx, every, window, func() string { return fmt.Sprint(m.Load()) }, func() { calls.Add(1) })
	if took := time.Since(start); calls.Load() != 1 || took < 5*window/3+window {
		t.Errorf("progress that stops: stuck %d, after %s", calls.Load(), took)
	}
}

func TestFilesProgress(t *testing.T) {
	d := t.TempDir()
	disk := filepath.Join(d, "disk.img")
	before := dirProgress(d)
	os.WriteFile(disk, make([]byte, 10), 0o644)
	created := dirProgress(d)
	f, _ := os.OpenFile(disk, os.O_WRONLY, 0)
	f.WriteAt([]byte("x"), 3) // rewritten in place: same size, new time
	f.Close()
	os.Chtimes(disk, time.Now(), time.Now().Add(time.Second))
	if rewritten := dirProgress(d); before == created || created == rewritten {
		t.Errorf("a write must show: %q, %q, %q", before, created, rewritten)
	}
	if filesProgress(disk) != filesProgress(disk) {
		t.Error("no write, no change")
	}
}

// stallTimes shortens the stall windows for one test.
func stallTimes(t *testing.T, stall time.Duration) {
	old := [4]time.Duration{vmStall, stallCheck, listenCheck, idleCheck}
	vmStall, stallCheck, listenCheck, idleCheck = stall, stall/20, 5*time.Millisecond, stall/10
	t.Cleanup(func() { vmStall, stallCheck, listenCheck, idleCheck = old[0], old[1], old[2], old[3] })
}

func TestWatchIdle(t *testing.T) {
	const every, window = 24 * time.Millisecond, 120 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var cpu atomic.Int64 // milliseconds of CPU time

	// Halted and wanting nothing, however much it writes: stuck, once, after the window.
	var calls atomic.Int64
	start := time.Now()
	watchIdle(ctx, every, window, func() (float64, bool, bool) { return float64(cpu.Load()) / 1000, false, true },
		func() { calls.Add(1) })
	if took := time.Since(start); calls.Load() != 1 || took < window || took > 20*window {
		t.Errorf("idle: stuck called %d times, after %s", calls.Load(), took)
	}

	run := func(what string, activity func() (float64, bool, bool)) {
		c, stop := context.WithTimeout(ctx, 5*window)
		defer stop()
		watchIdle(c, every, window, activity, func() { t.Error(what + " counted as idle") })
	}
	// Starved: it uses no CPU, but its threads are runnable.
	run("a starved VM", func() (float64, bool, bool) { return 0, true, true })
	// Working: half a core and more.
	go func() {
		for ctx.Err() == nil {
			time.Sleep(time.Millisecond)
			cpu.Add(1)
		}
	}()
	run("a working VM", func() (float64, bool, bool) { return float64(cpu.Load()) / 1000, false, true })
	// No process to ask (not started yet, or a VM that can't tell): never idle.
	run("a VM without a process", func() (float64, bool, bool) { return 0, false, false })
}

func TestThreadsWant(t *testing.T) {
	hdr := "USER   PID   TT   %CPU STAT PRI     STIME     UTIME COMMAND     \n"
	proc := "paddock 42635   ??    0.0 S    20T   0:00.04   0:00.07 /opt/homebrew/bin/qemu-system-aarch64 -name x S\n"
	thread := func(st string) string { return "        42635         0.0 S    20T   0:39.87   6:41.22  " + st + "\n" }
	if threadsWant([]byte(hdr + proc + thread("S") + thread("S"))) {
		t.Error("sleeping threads want no core")
	}
	if !threadsWant([]byte(hdr+proc+thread("S")+thread("R"))) || !threadsWant([]byte(hdr+proc+thread("U"))) {
		t.Error("a runnable thread, or one waiting on the disk, wants a core")
	}
	if threadsWant([]byte("R\n")) {
		t.Error("the header line is no thread")
	}
	if _, _, ok := processActivity(os.Getpid()); !ok {
		t.Error("this process's activity")
	}
}

func TestIdleBootIsEnded(t *testing.T) {
	stallTimes(t, 150*time.Millisecond)
	h := newHarness(t, 1)
	h.hang.Store(true) // the guest never lets SSH in, yet writes a little all along
	h.idle.Store(true)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() {
		for ctx.Err() == nil {
			time.Sleep(20 * time.Millisecond)
			h.progress.Add(1)
		}
	}()
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: stats(1)})
	h.eventually("an idle boot ended, its VM destroyed", func() bool { return h.destroyed.Load() >= 1 })
	logs, _ := filepath.Glob(filepath.Join(h.c.cfg.LogDir, "jobs", "*.log"))
	said := false
	for _, l := range logs {
		b, _ := os.ReadFile(l)
		said = said || strings.Contains(string(b), "sat idle")
	}
	if !said {
		t.Error("the job's log must say why its VM was ended")
	}
}

// offlineTimes shortens the connect limit and the offline pauses for one test.
func offlineTimes(t *testing.T, connect, first, most time.Duration) {
	old := [4]time.Duration{connectWait, offlineFirst, offlineMax, listenCheck}
	connectWait, offlineFirst, offlineMax, listenCheck = connect, first, most, 5*time.Millisecond
	t.Cleanup(func() { connectWait, offlineFirst, offlineMax, listenCheck = old[0], old[1], old[2], old[3] })
}

func TestUnreachableRunnerFreesThePlatform(t *testing.T) {
	offlineTimes(t, 100*time.Millisecond, 1500*time.Millisecond, 3*time.Second)
	h := newHarness(t, 2)
	h.unreached.Store(true) // DNS or a VPN keeps the guest from GitHub; it writes all along
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: stats(1)})
	h.eventually("the runner that can't reach GitHub ends", func() bool { return h.destroyed.Load() == 1 })
	if h.c.netOK("macos") {
		t.Fatal("its platform must have no room here for a while")
	}
	// No room: not for GitHub, nor for the pool, and no VM for the job assigned here.
	h.eventually("no room advertised", func() bool { return h.sess.maxCap.Load() == 0 })
	me := h.c.localState(time.Now())
	if me.Free["macos"] != 0 || me.Why["macos"] != "offline" {
		t.Errorf("published room %v, why %v", me.Free, me.Why)
	}
	if w := whyNoRoom([]Peer{me}, "app", "macos"); !strings.Contains(w, "can't reach GitHub") {
		t.Errorf("why no room: %q", w)
	}
	time.Sleep(200 * time.Millisecond)
	if n := h.destroyed.Load(); n != 1 || len(h.runners()) != 0 {
		t.Fatalf("a VM churned while the platform is offline: %d destroyed, %d running", n, len(h.runners()))
	}
	logs, _ := filepath.Glob(filepath.Join(h.c.cfg.LogDir, "jobs", "*.log"))
	said := false
	for _, l := range logs {
		b, _ := os.ReadFile(l)
		said = said || strings.Contains(string(b), "did not reach GitHub")
	}
	if !said {
		t.Error("the job's log must say why its VM was ended")
	}
	h.c.writeStatus()
	st, err := readStatus(h.c.cfg)
	if err != nil || st.Offline["macos"].Tries != 1 {
		t.Fatalf("status: %v %+v", err, st)
	}
	if text, paused := offlineText(st, h.c.cfg, time.Now()); !paused || !strings.Contains(text, "could not reach GitHub") ||
		!strings.Contains(text, "gh run rerun") {
		t.Errorf("while paused, status fails and says how to move the job: %v %q", paused, text)
	}
	// After the pause, the job assigned here tries again at once; its runner reaches
	// GitHub, and all is well.
	h.unreached.Store(false)
	h.eventually("the job tried again, and its runner listens", func() bool {
		for _, r := range h.runners() {
			if r.State == "idle" && h.c.netOK("macos") {
				return true
			}
		}
		return false
	})
	h.eventually("the platform has room again, its offline state gone", func() bool {
		return h.sess.maxCap.Load() > 0 && h.c.offlineNow() == nil
	})
}

// A Mac whose VMs can't start their runner (a Tart that changed under them) must not boot
// one after another for the job it holds, nor keep offering room: its platform pauses, so
// the next jobs go to the pool's other Macs or to GitHub's runners.
func TestVMThatCannotStartItsRunnerFreesThePlatform(t *testing.T) {
	offlineTimes(t, time.Minute, time.Minute, time.Minute)
	old := startFirst
	startFirst = 1500 * time.Millisecond
	t.Cleanup(func() { startFirst = old })
	h := newHarness(t, 2)
	h.broken.Store(true)
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: stats(1)})
	h.eventually("the VM that can't start its runner ends", func() bool { return h.destroyed.Load() == 1 })
	h.eventually("its platform has no room here for a while", func() bool { return !h.c.netOK("macos") })
	h.eventually("no room advertised", func() bool { return h.sess.maxCap.Load() == 0 })
	me := h.c.localState(time.Now())
	if me.Free["macos"] != 0 || me.Why["macos"] != "failing" {
		t.Errorf("published room %v, why %v", me.Free, me.Why)
	}
	if w := whyNoRoom([]Peer{me}, "app", "macos"); !strings.Contains(w, "fail to start") {
		t.Errorf("why no room: %q", w)
	}
	time.Sleep(200 * time.Millisecond)
	if n := h.destroyed.Load(); n != 1 || len(h.runners()) != 0 {
		t.Fatalf("VMs churned while the platform is paused: %d destroyed, %d running", n, len(h.runners()))
	}
	logs, _ := filepath.Glob(filepath.Join(h.c.cfg.LogDir, "jobs", "*.log"))
	said := false
	for _, l := range logs {
		b, _ := os.ReadFile(l)
		said = said || strings.Contains(string(b), "could not start its runner")
	}
	if !said {
		t.Error("the job's log must say that its job waits, and for what")
	}
	h.c.writeStatus()
	st, err := readStatus(h.c.cfg)
	if err != nil || st.Offline["macos"].Tries != 1 {
		t.Fatalf("status: %v %+v", err, st)
	}
	if text, paused := offlineText(st, h.c.cfg, time.Now()); !paused || strings.Contains(text, "reach GitHub") ||
		!strings.Contains(text, "could not start a runner: unpack runner: exit status 1") || !strings.Contains(text, "gh run rerun") {
		t.Errorf("while paused, status fails, says what failed and how to move the job: %v %q", paused, text)
	}
	// After the pause the job assigned here tries again at once; mended, it runs.
	h.broken.Store(false)
	h.eventually("the job tried again, and its runner listens", func() bool {
		for _, r := range h.runners() {
			if r.State == "idle" && h.c.netOK("macos") {
				return true
			}
		}
		return false
	})
	h.eventually("the platform has room again, its paused state gone", func() bool {
		return h.sess.maxCap.Load() > 0 && h.c.offlineNow() == nil
	})
}

func TestOfflinePauseDoubles(t *testing.T) {
	old := [2]time.Duration{offlineFirst, offlineMax}
	offlineFirst, offlineMax = time.Minute, 3*time.Minute
	t.Cleanup(func() { offlineFirst, offlineMax = old[0], old[1] })
	c := &Controller{cfg: defaultConfig(), log: slog.New(slog.DiscardHandler), dirty: make(chan struct{}, 1), pool: NewPool(8, map[string]*Platform{})}
	var pauses []time.Duration
	for range 12 {
		o := c.unreachable("linux", "r", time.Now()) // each started after the last failed
		pauses = append(pauses, time.Until(o.Until).Round(time.Minute))
	}
	if pauses[0] != time.Minute || pauses[1] != 2*time.Minute || pauses[2] != 3*time.Minute || pauses[11] != 3*time.Minute {
		t.Errorf("pauses %v", pauses)
	}
	if c.netOK("linux") || !c.netOK("macos") {
		t.Error("only the platform that failed is offline")
	}
	c.reachable("linux")
	if !c.netOK("linux") || c.offlineNow() != nil {
		t.Error("a runner that reaches GitHub ends it")
	}
}

func TestOutageCountsOnce(t *testing.T) {
	old := [2]time.Duration{offlineFirst, offlineMax}
	offlineFirst, offlineMax = time.Minute, 8*time.Minute
	t.Cleanup(func() { offlineFirst, offlineMax = old[0], old[1] })
	c := &Controller{log: slog.New(slog.DiscardHandler), dirty: make(chan struct{}, 1), pool: NewPool(8, map[string]*Platform{})}
	started := time.Now()
	first := c.unreachable("linux", "a", started)
	// Runners started with it fail with it: the same outage, one try.
	for _, r := range []string{"b", "c"} {
		if o := c.unreachable("linux", r, started); o.Tries != 1 || o.Until != first.Until || o.Runner != "a" {
			t.Errorf("runner %s of the same outage counted: %+v", r, o)
		}
	}
	// One started after the mark is a new try.
	if o := c.unreachable("linux", "d", time.Now()); o.Tries != 2 || o.Runner != "d" ||
		time.Until(o.Until).Round(time.Minute) != 2*time.Minute {
		t.Errorf("a new try: %+v", o)
	}
}

func TestOfflineAfterThePauseWarns(t *testing.T) {
	cfg := defaultConfig()
	now := time.Now()
	o := Offline{Since: now.Add(-time.Hour), Until: now.Add(-time.Minute), Last: now.Add(-11 * time.Minute), Runner: "r", Tries: 2}
	st := &Status{Offline: map[string]Offline{"linux": o}}
	text, paused := offlineText(st, cfg, now)
	if paused || !strings.Contains(text, "trying again with the next job") || !strings.Contains(text, "2 tries") {
		t.Errorf("after the pause, a warning: %v %q", paused, text)
	}
}

func TestWatchConnect(t *testing.T) {
	const every, window = 5 * time.Millisecond, 60 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start, calls := time.Now(), 0
	watchConnect(ctx, every, window, func() bool { return false }, func() { calls++ })
	if took := time.Since(start); calls != 1 || took < window || took > 20*window {
		t.Errorf("a Mac with room: unreached called %d times, after %s", calls, took)
	}
	// A starved Mac: the clock stops, for as long as it is starved.
	c, stop := context.WithTimeout(ctx, 5*window)
	defer stop()
	watchConnect(c, every, window, func() bool { return true }, func() { t.Error("a starved Mac's runner taken for cut off") })
}

// A Mac whose VMs have not reached GitHub yet takes one job at a time until one does, so
// a broken Mac holds no more than one: GitHub is slow to take back a job assigned to it.
func TestFirstRunnerProvesTheNetwork(t *testing.T) {
	offlineTimes(t, time.Minute, time.Minute, time.Minute)
	h := newHarness(t, 3)
	h.unreached.Store(true)
	h.eventually("room for one job advertised", func() bool { return h.sess.maxCap.Load() == 1 })
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: stats(3)})
	h.eventually("one runner", func() bool { return len(h.runners()) == 1 })
	h.eventually("no more room while it tries", func() bool { return h.sess.maxCap.Load() == 1 })
	time.Sleep(100 * time.Millisecond)
	if n := len(h.runners()); n != 1 {
		t.Fatalf("%d runners started before one reached GitHub", n)
	}
	if me := h.c.localState(time.Now()); me.Free["macos"] != 0 {
		t.Errorf("published room %v while its first runner tries", me.Free)
	}
	// It reaches GitHub: the rest start.
	h.c.reachable("macos")
	h.eventually("the other jobs start", func() bool { return len(h.runners()) == 3 })
}

func TestSessionWithoutQueue(t *testing.T) {
	old := sessionRetry
	sessionRetry = 20 * time.Millisecond
	t.Cleanup(func() { sessionRetry = old })
	h := newHarness(t, 1)
	h.eventually("listening", func() bool { return h.sess.polls.Load() > 0 })
	o := h.opens.Load()
	h.sess.noQueue.Store(true) // GitHub's outage: this session, and those opened again, have no queue
	h.eventually("the session reopened", func() bool { return h.opens.Load() >= o+1 })
	p := h.sess.polls.Load()
	h.eventually("again and again, after a backoff", func() bool { return h.opens.Load() >= o+3 })
	if n := h.sess.polls.Load(); n != p {
		t.Fatalf("a session without its queue polled %d times", n-p)
	}
	h.sess.noQueue.Store(false)
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 1, JobAvailableMessages: []*scaleset.JobAvailable{available("app")},
		Statistics: stats(1)})
	h.eventually("once GitHub mends, the job is taken", func() bool { return h.sess.acquired.Load() == 1 })
}

func TestSessionBackoffResets(t *testing.T) {
	old := [2]time.Duration{sessionRetry, sessionHeld}
	sessionRetry, sessionHeld = 40*time.Millisecond, 150*time.Millisecond
	t.Cleanup(func() { sessionRetry, sessionHeld = old[0], old[1] })
	h := newHarness(t, 1)
	h.eventually("listening", func() bool { return h.sess.polls.Load() > 0 })
	var mu sync.Mutex
	var opened []time.Time
	var hold atomic.Bool
	open := func() Session {
		s := &endingSession{fakeSession: &fakeSession{msgs: make(chan *scaleset.RunnerScaleSetMessage, 1)}}
		if hold.Load() { // read before the test can see this session, and clear it for the next
			s.after = time.Now().Add(2 * sessionHeld)
		}
		mu.Lock()
		opened = append(opened, time.Now())
		mu.Unlock()
		return s
	}
	h.openHook.Store(&open)
	h.sess.noQueue.Store(true) // the harness's session ends; failing ones follow
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(opened) }
	h.eventually("failing sessions back off", func() bool { return count() >= 4 }) // after 40, 80, 160 ms
	hold.Store(true)
	n := count()
	h.eventually("one that holds", func() bool { return count() >= n+1 })
	hold.Store(false)
	h.eventually("then fails", func() bool { return count() >= n+2 })
	mu.Lock()
	gap := opened[n+1].Sub(opened[n])
	mu.Unlock()
	// Without the reset, the wait after it would be 640 ms at least.
	if wait := gap - 2*sessionHeld; wait > 8*sessionRetry {
		t.Errorf("after a session that held, the retry waited %s: its backoff was not reset", wait)
	}
}

// endingSession fails its polls: at once, or once after has passed.
type endingSession struct {
	*fakeSession
	after time.Time
}

func (s *endingSession) GetMessage(ctx context.Context, last, maxCap int) (*scaleset.RunnerScaleSetMessage, error) {
	if time.Now().Before(s.after) {
		return s.fakeSession.GetMessage(ctx, last, maxCap)
	}
	return nil, errors.New("broker gone")
}

func TestTunnelOf(t *testing.T) {
	vpn := "   route to: 140.82.112.3\ndestination: 0.0.0.0\n       mask: 128.0.0.0\n  interface: utun7\n      flags: <UP,DONE>\n"
	if got := tunnelOf([]byte(vpn)); got != "utun7" {
		t.Errorf("a VPN's half route (def1): %q", got)
	}
	for _, i := range []string{"ipsec0", "ppp0"} {
		if got := tunnelOf([]byte(strings.Replace(vpn, "utun7", i, 1))); got != i {
			t.Errorf("%s: %q", i, got)
		}
	}
	if got := tunnelOf([]byte(strings.Replace(vpn, "utun7", "en0", 1))); got != "" {
		t.Errorf("the LAN's: %q", got)
	}
	if tunnelNote("") != "" || !strings.Contains(tunnelNote("utun7"), "VPN, utun7") ||
		!strings.Contains(tunnelNote("utun7"), "VPN-safe network") || strings.Contains(tunnelNote("utun7"), "disconnect") {
		t.Error("tunnelNote")
	}
}

func TestStuckBootIsEnded(t *testing.T) {
	stallTimes(t, 150*time.Millisecond) // before the harness: its cleanup runs first
	h := newHarness(t, 1)
	h.hang.Store(true)
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: stats(1)})
	h.eventually("a stuck boot ended, its VM destroyed", func() bool { return h.destroyed.Load() >= 1 })
	logs, _ := filepath.Glob(filepath.Join(h.c.cfg.LogDir, "jobs", "*.log"))
	said := false
	for _, l := range logs {
		b, _ := os.ReadFile(l)
		said = said || strings.Contains(string(b), "made no progress")
	}
	if !said {
		t.Error("the job's log must say why its VM was ended")
	}
}

func TestSlowBootIsNotEnded(t *testing.T) {
	stallTimes(t, 300*time.Millisecond)
	h := newHarness(t, 1)
	h.hang.Store(true) // the guest never answers within the test, but keeps writing
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() {
		for ctx.Err() == nil {
			time.Sleep(50 * time.Millisecond)
			h.progress.Add(1)
		}
	}()
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: stats(1)})
	h.eventually("booting", func() bool { return len(h.runners()) == 1 })
	time.Sleep(1500 * time.Millisecond) // five stall windows
	for _, r := range h.runners() {
		if h.destroyed.Load() != 0 || r.State != "booting" {
			t.Errorf("a slow boot was ended: destroyed %d, runner %+v", h.destroyed.Load(), r)
		}
	}
}

func TestIdleClockStartsWhenListening(t *testing.T) {
	stallTimes(t, 150*time.Millisecond)
	h := newHarness(t, 1)
	h.c.cfg.IdleTimeout.Duration = 300 * time.Millisecond
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: stats(1)})
	h.eventually("idle", func() bool {
		for _, r := range h.runners() {
			return r.State == "idle"
		}
		return false
	})
	// The VM writes nothing while it waits for a job: waiting is not work, so the stall
	// watch is off, and the idle timeout, not the stall window, ends it.
	time.Sleep(200 * time.Millisecond)
	if h.destroyed.Load() != 0 {
		t.Fatal("a listening runner was ended as stuck")
	}
	h.eventually("no job came", func() bool { return h.destroyed.Load() >= 1 })
}

func TestLastError(t *testing.T) {
	cfg := defaultConfig()
	cfg.LogDir = t.TempDir()
	os.WriteFile(filepath.Join(cfg.LogDir, "maintain.err"), []byte(`time=x level=INFO msg=pulling
paddock: base for macos (jobs keep the previous one): provisioning failed (see x.log): exit status 1
windows image: build failed (see w.log): exit status 1
time=y level=INFO msg=later
`), 0o644)
	if e := lastError(cfg, "macos:"); !strings.Contains(e, "provisioning failed") {
		t.Errorf("macos: %q", e)
	}
	if e := lastError(cfg, "windows:"); !strings.Contains(e, "build failed") {
		t.Errorf("windows: %q", e)
	}
	if e := lastError(cfg, "linux:"); e != "" {
		t.Errorf("linux: %q", e)
	}
}

// Tests size the pool for a fixed Mac, not the one they run on.
// diskFull has every Mac of the tests run out of disk.
var diskFull atomic.Bool

func TestMain(m *testing.M) {
	jobTestMain()
	freeDisk = func(string) int {
		if diskFull.Load() {
			return 5
		}
		return 500
	}
	hardware = func() Hardware {
		return Hardware{Name: "studio", MemGB: 48, Cores: 12, PCores: 8, Chip: "Apple M4 Pro"}
	}
	home, _ := os.MkdirTemp("", "paddock-tart-")
	os.Setenv("TART_HOME", home) // no test looks at the person's own VMs
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

func TestSizeFor(t *testing.T) {
	type want struct {
		budget, nice, macos, linux, windows, vcpus, pCores, linuxGB int
		available                                                   bool
	}
	for _, tc := range []struct {
		h    Hardware
		want want
	}{
		{Hardware{Name: "a", MemGB: 48, Cores: 12, PCores: 8}, want{24, 10, 2, 3, 2, 12, 8, 8, true}},                  // a Mac mini, M4 Pro
		{Hardware{Name: "b", MemGB: 24, Cores: 10, PCores: 4}, want{12, 10, 1, 3, 1, 10, 4, 4, true}},                  // a Mac mini, M4
		{Hardware{Name: "c", MemGB: 64, Cores: 16, PCores: 12, Laptop: true}, want{24, 15, 2, 3, 2, 16, 12, 8, false}}, // a MacBook Pro, M4 Max
		{Hardware{Name: "e", MemGB: 16, Cores: 10, PCores: 4}, want{8, 10, 1, 2, 1, 10, 4, 4, true}},                   // a Mac mini, M4, 16 GB
		{Hardware{Name: "f", MemGB: 32, Cores: 10, PCores: 4}, want{16, 10, 2, 4, 2, 10, 4, 4, true}},                  // 8 GB would hold only 2
		{Hardware{Name: "g", MemGB: 128, Cores: 16, PCores: 12}, want{64, 10, 2, 8, 2, 16, 12, 8, true}},               // a Mac Studio
		{Hardware{Name: "d", MemGB: 8, Cores: 8}, want{4, 10, 1, 1, 1, 8, 8, 4, true}},                                 // too small: one of each, the pool's budget decides
	} {
		c := defaultConfigFor(tc.h)
		got := want{c.MemoryBudgetGB, c.Nice, c.Platforms["macos"].Max, c.Platforms["linux"].Max,
			c.Platforms["windows"].Max, c.VCPUs("linux"), c.pCores, c.Platforms["linux"].MemoryGB, c.Available}
		if got != tc.want {
			t.Errorf("%+v: got %+v, want %+v", tc.h, got, tc.want)
		}
		if c.Host != tc.h.Name || c.Pool != "paddock" || c.Label("linux") != "paddock-linux" {
			t.Errorf("%+v: names %s %s", tc.h, c.Host, c.Label("linux"))
		}
	}
}

func TestHostName(t *testing.T) {
	for in, want := range map[string]string{"Jane's Mac-mini 2\n": "jane-s-mac-mini-2", "STUDIO2": "studio2",
		"a very long name for a mac indeed": "a-very-long-name-for-a-m"} {
		if got := hostName(in); got != want {
			t.Errorf("hostName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAppName(t *testing.T) {
	if n := appName("a-very-long-mac-name-that-goes-on", "3fa9c1"); len(n) > 34 || !strings.HasPrefix(n, "paddock-") {
		t.Errorf("appName %q", n)
	}
}

func TestClipCountsVisibleCharacters(t *testing.T) {
	s := green + "✓" + reset + " " + strings.Repeat("x", 50)
	if got := stripANSI(clip(s, 20)); len([]rune(got)) != 19 {
		t.Errorf("clip: %q (%d)", got, len([]rune(got)))
	}
}

func TestHoldSlot(t *testing.T) {
	h := newHarness(t, 1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.c.serveControl(ctx)
	h.eventually("socket up", func() bool { _, err := os.Stat(controlSocket(h.c.cfg)); return err == nil })

	release, err := holdSlot(ctx, h.c.cfg, "macos", func() { t.Error("a free slot must not wait") })
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("held", func() bool { return h.c.pool.Free("macos") == 0 })
	// The only macOS slot is held: a second hold waits, and gives up when told to.
	short, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	waited := false
	if _, err := holdSlot(short, h.c.cfg, "macos", func() { waited = true }); err == nil || !waited {
		t.Errorf("a held slot: err %v, waited %v", err, waited)
	}
	release() // closing the connection gives it back, however maintain ends
	h.eventually("released", func() bool { return h.c.pool.Free("macos") == 1 })

	// No controller: nothing to make room for.
	gone := *h.c.cfg
	gone.StateDir = t.TempDir()
	if release, err := holdSlot(ctx, &gone, "macos", func() { t.Error("no controller: no wait") }); err != nil {
		t.Error(err)
	} else {
		release()
	}
}

func TestCPURoom(t *testing.T) {
	h := newHarness(t, 2)
	h.c.cfg.cores, h.c.cfg.pCores = 10, 10 // with the harness's speed: 10 cores of worth 1
	set := func(other float64) {
		h.c.load.mu.Lock()
		h.c.load.now = hostLoad{Other: other, ok: true}
		h.c.load.mu.Unlock()
	}
	set(9.5) // the owner's work takes nearly all of it
	if !h.c.cpuRoom("macos") {
		t.Fatal("with nothing running, one job may always start")
	}
	if !h.c.pool.TryAcquire("macos") {
		t.Fatal("acquire")
	}
	if h.c.cpuRoom("macos") {
		t.Error("a busy Mac with a job running takes no second one")
	}
	if c := h.s.capacity(); c != 0 {
		t.Errorf("capacity told GitHub %d, want 0 (full by CPU)", c)
	}
	set(2) // 8 cores free: the next job would get 4
	if !h.c.cpuRoom("macos") {
		t.Error("room for a second job once the owner's work eases")
	}
	h.c.load.mu.Lock()
	h.c.load.now = hostLoad{} // not measured yet: the slots decide
	h.c.load.mu.Unlock()
	if !h.c.cpuRoom("macos") {
		t.Error("an unmeasured load must not block")
	}
}

// ------------------------------------------------------------------ GitHub fallback

// fakeActions is GitHub's Actions runs and jobs, and commit statuses, for one repository.
type fakeActions struct {
	mu          sync.Mutex
	runs        []WorkflowRun
	jobs        map[int64][]Job
	statuses    []string       // "state description"
	reruns      []int64        // runs whose failed jobs were rerun
	jobReruns   []int64        // jobs rerun alone
	rejected    bool           // a reviewer rejected a deployment of every run
	prior       []CommitStatus // statuses set before this process: what the commit status read returns
	statusReads int
}

func (f *fakeActions) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/repos/me/app/")
	var run int64
	switch {
	case r.Method == "GET" && path == "actions/runs":
		json.NewEncoder(w).Encode(map[string]any{"workflow_runs": f.runs})
	case r.Method == "GET" && fmt.Sprint(sscan(path, "actions/runs/%d/jobs", &run)) == "1":
		json.NewEncoder(w).Encode(map[string]any{"jobs": f.jobs[run]})
	case r.Method == "POST" && fmt.Sprint(sscan(path, "actions/runs/%d/rerun-failed-jobs", &run)) == "1":
		f.reruns = append(f.reruns, run)
		w.WriteHeader(201)
	case r.Method == "POST" && fmt.Sprint(sscan(path, "actions/jobs/%d/rerun", &run)) == "1":
		f.jobReruns = append(f.jobReruns, run)
		w.WriteHeader(201)
	case r.Method == "GET" && fmt.Sprint(sscan(path, "actions/runs/%d/approvals", &run)) == "1":
		reviews := []map[string]string{}
		if f.rejected {
			reviews = append(reviews, map[string]string{"state": "rejected"})
		}
		json.NewEncoder(w).Encode(reviews)
	case r.Method == "GET" && path == "commits/abc/status":
		f.statusReads++
		json.NewEncoder(w).Encode(map[string]any{"statuses": f.prior})
	case r.Method == "POST" && strings.HasPrefix(path, "statuses/"):
		var st map[string]string
		json.NewDecoder(r.Body).Decode(&st)
		if st["context"] != "paddock (CI)" || path != "statuses/abc" || st["target_url"] == "" {
			w.WriteHeader(422)
			return
		}
		f.statuses = append(f.statuses, st["state"]+" "+st["description"])
		w.WriteHeader(201)
	default:
		w.WriteHeader(404)
	}
}

func sscan(s, format string, v *int64) int {
	n, _ := fmt.Sscanf(s, format, v)
	if fmt.Sprintf(format, *v) != s {
		return 0
	}
	return n
}

func (f *fakeActions) set(run WorkflowRun, jobs ...Job) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs = []WorkflowRun{run}
	f.jobs[run.ID] = jobs
}

func (f *fakeActions) lastStatus() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.statuses) == 0 {
		return ""
	}
	return f.statuses[len(f.statuses)-1]
}

func TestSteward(t *testing.T) {
	now := time.Now()
	macs := []Peer{peer("studio", 0, 500, 1, now), peer("mini", 0, 900, 0, now), peer("aaa", 0, 900, 0, now)}
	macs[2].Repos = []string{"web"}
	if s := steward(macs, "app"); s != "mini" {
		t.Errorf("steward of app: %q, want the first by name of those that serve it", s)
	}
	if s := steward(macs, "web"); s != "aaa" {
		t.Errorf("steward of web: %q", s)
	}
	macs = append(macs, Peer{Host: "abc", Knows: []string{"app", "docs"}}, Peer{Host: "abb", Knows: []string{"docs"}})
	if s := steward(macs, "app"); s != "mini" {
		t.Errorf("steward of app: %q, want one that serves it before one that only knows it", s)
	}
	if s := steward(macs, "docs"); s != "abb" {
		t.Errorf("steward of docs, which none serves: %q", s)
	}
}

func TestWhyNoRoom(t *testing.T) {
	now := time.Now()
	studio, mini, laptop := peer("studio", 0, 0, 0, now), peer("mini", 0, 0, 0, now), Peer{Host: "laptop"}
	studio.Why, studio.Busy = map[string]string{"linux": "cpu"}, 85
	mini.Why = map[string]string{"linux": "full"}
	got := whyNoRoom([]Peer{studio, mini, laptop}, "app", "linux")
	if want := "laptop not available, mini full, studio busy (other work uses 85% of its CPU)"; got != want {
		t.Errorf("why: %q, want %q", got, want)
	}
	if got := whyNoRoom([]Peer{studio}, "app", "windows"); got != "no Mac runs Windows jobs now" {
		t.Errorf("no Windows Mac: %q", got)
	}
}

// A job that waits while no Mac has room sends the next jobs to GitHub, and a Mac with
// room for a minute brings them back; every step says so on the commit.
func TestFallbackOverflowsAndReturns(t *testing.T) {
	h := newHarness(t, 1)
	ctx, now := context.Background(), time.Now()
	fb := newFallback()
	if !h.c.pool.TryAcquire("macos") { // the only macOS slot is taken
		t.Fatal("acquire")
	}
	tick := func(at time.Duration) {
		t.Helper()
		if _, err := h.c.coordTick(ctx, "me/ci", now.Add(at)); err != nil {
			t.Fatal(err)
		}
		h.c.fallbackTick(ctx, fb, now.Add(at))
	}
	run := WorkflowRun{ID: 7, Name: "CI", Status: "queued", HeadSHA: "abc", HTMLURL: "https://github.com/me/app/actions/runs/7"}
	h.actions.set(run, Job{ID: 1, RunID: 7, Status: "queued", Labels: []string{"paddock-macos"}, CreatedAt: now})
	tick(0)
	if h.appVars.get("PADDOCK_MACOS", nil) {
		t.Fatal("a job that just queued stays for the Macs")
	}
	if s := h.actions.lastStatus(); s != "pending 1 job waiting for a Mac: studio full" {
		t.Errorf("status: %q", s)
	}
	var me Peer
	if !h.vars.get("PADDOCK_HOST_STUDIO", &me) {
		t.Fatal("not published")
	}
	tick(10 * time.Second) // publishes what the fallback found
	if h.vars.get("PADDOCK_HOST_STUDIO", &me); me.Waiting["app/macos"] != 1 {
		t.Errorf("the pool hears of the waiting job: %+v", me)
	}
	tick(2*time.Minute + time.Second)
	h.appVars.mu.Lock()
	to := h.appVars.vars["PADDOCK_MACOS"].Value
	h.appVars.mu.Unlock()
	if to != "macos-26" {
		t.Fatalf("after 2 minutes with no room and a job waiting, jobs go to GitHub: %q", to)
	}
	// The waiting job stays queued for the Macs; the next one goes to GitHub.
	h.actions.set(run, Job{ID: 1, RunID: 7, Status: "queued", Labels: []string{"paddock-macos"}, CreatedAt: now},
		Job{ID: 2, RunID: 7, Status: "in_progress", Labels: []string{"macos-26"}, RunnerID: 9, CreatedAt: now.Add(2*time.Minute + 10*time.Second)})
	h.c.pool.Release("macos") // a slot frees up
	tick(3 * time.Minute)
	if !h.appVars.get("PADDOCK_MACOS", nil) {
		t.Error("room for less than a minute: still GitHub's")
	}
	h.actions.set(run, Job{ID: 2, RunID: 7, Status: "in_progress", Labels: []string{"macos-26"}, RunnerID: 9,
		CreatedAt: now.Add(2*time.Minute + 10*time.Second)})
	tick(4*time.Minute + time.Second)
	if h.appVars.get("PADDOCK_MACOS", nil) {
		t.Error("a Mac had room for a minute: back to the Macs")
	}
	if s := h.actions.lastStatus(); s != "success 1 job sent to GitHub's runners: no Mac had room" {
		t.Errorf("status: %q", s)
	}
}

// A repository no live Mac serves is looked after by a live Mac that is not available: its
// jobs go to GitHub, though it takes none itself, and a Mac that serves it again brings
// them back. One Mac writes: the first by name of those that could.
func TestFallbackWithoutAServingMac(t *testing.T) {
	h := newHarness(t, 1)
	ctx, now := context.Background(), time.Now()
	mini := peer("mini", 0, 900, 1, now) // serves app, and has room
	mini.Free = map[string]int{"macos": 1}
	h.vars.set("PADDOCK_HOST_MINI", mini)
	if err := h.c.setAvailable(ctx, false); err != nil {
		t.Fatal(err)
	}
	h.s.draining.Store(true) // what discovery does to its scale sets
	fb := newFallback()
	tick := func(at time.Duration) {
		t.Helper()
		if _, err := h.c.coordTick(ctx, "me/ci", now.Add(at)); err != nil {
			t.Fatal(err)
		}
		h.c.fallbackTick(ctx, fb, now.Add(at))
	}
	run := WorkflowRun{ID: 7, Name: "CI", Status: "queued", HeadSHA: "abc", HTMLURL: "https://github.com/me/app/actions/runs/7"}
	h.actions.set(run, Job{ID: 1, RunID: 7, Status: "queued", Labels: []string{"paddock-macos"}, CreatedAt: now})
	tick(0)
	var me Peer
	if h.vars.get("PADDOCK_HOST_STUDIO", &me); len(me.Repos) != 0 || !slices.Equal(me.Knows, []string{"app"}) {
		t.Errorf("the pool hears what it knows: %+v", me)
	}
	tick(150 * time.Second)
	if _, _, w := h.appVars.count(); w != 0 {
		t.Fatal("a live Mac serves the repository: it alone looks after it")
	}
	tick(181 * time.Second) // mini has gone quiet
	if h.appVars.get("PADDOCK_MACOS", nil) {
		t.Error("nobody serves it for a moment only: not yet")
	}
	if s := h.actions.lastStatus(); s != "pending 1 job waiting for a Mac: studio not available" {
		t.Errorf("status: %q", s)
	}
	tick(181*time.Second + overflowAfter)
	if !h.appVars.get("PADDOCK_MACOS", nil) || !h.appVars.get("PADDOCK_SENT", nil) {
		t.Fatal("no live Mac serves the repository: new jobs go to GitHub")
	}
	if h.appVars.get("PADDOCK_LINUX", nil) {
		t.Error("no Ubuntu job waits: nothing to send")
	}
	if got := h.s.capacity(); got != 0 || h.c.takes("me/app") {
		t.Errorf("a Mac that is not available takes no job: offers %d", got)
	}
	// Mini is back: it serves the repository, so it is the steward again, and studio stops.
	back := now.Add(10 * time.Minute)
	mini.TS = back.Unix()
	h.vars.set("PADDOCK_HOST_MINI", mini)
	_, _, before := h.appVars.count()
	tick(10*time.Minute + time.Second)
	tick(12 * time.Minute)
	if _, _, w := h.appVars.count(); w != before {
		t.Error("two Macs write one repository's variables")
	}
}

// The jobs of a platform whose only Mac went away go to GitHub too, though another Mac
// still serves the repository's other platforms.
func TestFallbackForAPlatformWithoutAMac(t *testing.T) {
	h := newHarness(t, 1)
	ctx, now := context.Background(), time.Now()
	zed := peer("zed", 0, 900, 1, now)
	zed.Free = map[string]int{"windows": 1}
	h.vars.set("PADDOCK_HOST_ZED", zed)
	fb := newFallback()
	tick := func(at time.Duration) {
		t.Helper()
		if _, err := h.c.coordTick(ctx, "me/ci", now.Add(at)); err != nil {
			t.Fatal(err)
		}
		h.c.fallbackTick(ctx, fb, now.Add(at))
	}
	run := WorkflowRun{ID: 7, Name: "CI", Status: "queued", HeadSHA: "abc", HTMLURL: "https://github.com/me/app/actions/runs/7"}
	h.actions.set(run, Job{ID: 1, RunID: 7, Status: "queued", Labels: []string{"paddock-windows"}, CreatedAt: now})
	tick(0)
	tick(181 * time.Second) // zed has gone quiet
	tick(181*time.Second + overflowAfter)
	if !h.appVars.get("PADDOCK_WINDOWS", nil) || h.appVars.get("PADDOCK_MACOS", nil) || h.appVars.get("PADDOCK_LINUX", nil) {
		t.Error("the Windows jobs alone go to GitHub")
	}
	// Another steward's process, which never saw zed, leaves them there until a Mac has room.
	h.c.coord.mu.Lock()
	h.c.coord.ran = nil
	h.c.coord.mu.Unlock()
	fb = newFallback()
	tick(11 * time.Minute)
	tick(13 * time.Minute)
	if !h.appVars.get("PADDOCK_WINDOWS", nil) {
		t.Error("no Mac runs Windows jobs: they stay GitHub's")
	}
	zed.TS = now.Add(14 * time.Minute).Unix()
	h.vars.set("PADDOCK_HOST_ZED", zed)
	tick(14 * time.Minute)
	tick(14*time.Minute + returnAfter)
	if h.appVars.get("PADDOCK_WINDOWS", nil) || h.appVars.get("PADDOCK_SENT", nil) {
		t.Error("zed has room again: back to the Macs")
	}
}

// The last Mac to stop sends the next jobs to GitHub, and an update's restart sends none.
func TestHandOver(t *testing.T) {
	for name, tc := range map[string]struct {
		set  func(h *harness)
		want bool
	}{
		"the last Mac":          {func(h *harness) {}, true},
		"an update or repair":   {func(h *harness) { h.c.paused.Add(1) }, false},
		"another Mac serves it": {func(h *harness) { h.vars.set("PADDOCK_HOST_MINI", peer("mini", 0, 900, 0, time.Now())) }, false},
		"another Mac knows it": {func(h *harness) {
			h.vars.set("PADDOCK_HOST_MINI", Peer{Host: "mini", TS: time.Now().Unix(), Knows: []string{"app"}})
		}, false},
		"another Mac, long quiet": {func(h *harness) { h.vars.set("PADDOCK_HOST_MINI", peer("mini", 5*time.Minute, 900, 1, time.Now())) }, true},
		"after a refusal":         {func(h *harness) { h.c.coord.mu.Lock(); h.c.coord.refused = time.Now(); h.c.coord.mu.Unlock() }, false},
		"without the permissions": {func(h *harness) { h.c.coord.mu.Lock(); h.c.coord.missing = []string{"actions"}; h.c.coord.mu.Unlock() }, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, 1)
			tc.set(h)
			if _, err := h.c.coordTick(context.Background(), "me/ci", time.Now()); err != nil {
				t.Fatal(err)
			}
			h.c.handOver()
			var rec map[string]string
			h.appVars.get("PADDOCK_SENT", &rec)
			if got := h.appVars.get("PADDOCK_MACOS", nil); got != tc.want || (rec["macos"] == "macos-26") != tc.want {
				t.Errorf("sent to GitHub: %v (record %v), want %v", got, rec, tc.want)
			}
		})
	}
	h := newHarness(t, 1)
	h.appVars.mu.Lock()
	h.appVars.vars["PADDOCK_MACOS"] = variable{Name: "PADDOCK_MACOS", Value: "my-runner"}
	h.appVars.mu.Unlock()
	if _, err := h.c.coordTick(context.Background(), "me/ci", time.Now()); err != nil {
		t.Fatal(err)
	}
	h.c.handOver()
	h.appVars.mu.Lock()
	defer h.appVars.mu.Unlock()
	if v := h.appVars.vars["PADDOCK_MACOS"].Value; v != "my-runner" {
		t.Errorf("the owner's own variable is now %q", v)
	}
	if v, ok := h.appVars.vars["PADDOCK_SENT"]; ok {
		t.Errorf("and it is recorded as Paddock's: %s", v.Value)
	}
}

// A job GitHub refused (it never got a runner) sends everything back to the Macs, eases
// the CPU rule, and its run's failed jobs rerun once the run has ended.
func TestFallbackRefusedJobsRerunOnTheMacs(t *testing.T) {
	h := newHarness(t, 1)
	ctx, now := context.Background(), time.Now()
	fb := newFallback()
	h.appVars.mu.Lock()
	h.appVars.vars["PADDOCK_MACOS"] = variable{Name: "PADDOCK_MACOS", Value: "macos-26", UpdatedAt: now.Add(-10 * time.Minute)}
	h.appVars.mu.Unlock()
	h.appVars.set("PADDOCK_SENT", map[string]string{"macos": "macos-26"}) // Paddock's own
	run := WorkflowRun{ID: 7, Name: "CI", Status: "in_progress", HeadSHA: "abc", HTMLURL: "https://github.com/me/app/actions/runs/7"}
	refused := Job{ID: 3, RunID: 7, Status: "completed", Conclusion: "failure", Labels: []string{"macos-26"}, CreatedAt: now.Add(-time.Minute)}
	h.actions.set(run, refused, Job{ID: 4, RunID: 7, Status: "in_progress", Labels: []string{"paddock-linux"}, RunnerID: 5})
	if _, err := h.c.coordTick(ctx, "me/ci", now); err != nil {
		t.Fatal(err)
	}
	if !h.c.githubTakes("macos") {
		t.Fatal("GitHub takes jobs before it refused one")
	}
	h.c.fallbackTick(ctx, fb, now)
	if h.appVars.get("PADDOCK_MACOS", nil) {
		t.Error("a refusal sends the jobs back to the Macs at once")
	}
	if h.c.githubTakes("macos") || h.c.githubTakes("linux") {
		t.Error("after a refusal, no job goes to GitHub")
	}
	if s := h.actions.lastStatus(); !strings.HasPrefix(s, "pending GitHub refused 1 job") {
		t.Errorf("status: %q", s)
	}
	if len(h.actions.reruns) != 0 {
		t.Error("a run is rerun only once it has ended")
	}
	run.Status, run.Conclusion = "completed", "failure"
	h.actions.set(run, refused)
	h.c.fallbackTick(ctx, fb, now.Add(time.Minute))
	h.c.fallbackTick(ctx, fb, now.Add(2*time.Minute))
	if !slices.Equal(h.actions.reruns, []int64{7}) {
		t.Errorf("reruns: %v, want run 7 once", h.actions.reruns)
	}
	if s := h.actions.lastStatus(); s != "success GitHub refused 1 job: rerun on the Macs" {
		t.Errorf("status: %q", s)
	}
	var me Peer
	h.c.coordTick(ctx, "me/ci", now.Add(2*time.Minute))
	if !h.vars.get("PADDOCK_HOST_STUDIO", &me) || me.Refused != now.Unix() {
		t.Errorf("the pool hears of the refusal: %+v", me)
	}
}

// While GitHub can't take a platform's jobs, the first job of each platform starts on
// each Mac whatever the load; a second of the same platform waits for the CPU.
func TestCPURoomWithoutGitHub(t *testing.T) {
	h := newHarness(t, 2)
	h.c.cfg.cores, h.c.cfg.pCores = 10, 10
	h.c.load.mu.Lock()
	h.c.load.now = hostLoad{Other: 9.5, ok: true}
	h.c.load.mu.Unlock()
	if !h.c.pool.TryAcquire("linux") {
		t.Fatal("acquire")
	}
	if h.c.cpuRoom("macos") {
		t.Fatal("GitHub takes the overflow: a busy Mac with a job running takes no other")
	}
	h.c.cfg.GitHubRunners = map[string]string{"linux": "ubuntu-24.04-arm"} // none for macOS
	if !h.c.cpuRoom("macos") {
		t.Error("without GitHub, the first macOS job starts whatever the load")
	}
	if h.c.cpuRoom("linux") {
		t.Error("a second Ubuntu job still waits for the CPU")
	}
	h.c.coord.mu.Lock()
	h.c.coord.refused = time.Now()
	h.c.coord.mu.Unlock()
	if h.c.cpuRoom("linux") || !h.c.cpuRoom("macos") || h.c.githubTakes("linux") {
		t.Error("after a refusal: the same rule for every platform")
	}
}

// GitHub assigns most jobs without offering them first, so the repository is checked before
// every runner registers, not only when a job is offered.
func TestAssignedJobOfAPublicRepository(t *testing.T) {
	h := newHarness(t, 2)
	h.public.Store(true)
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: stats(1)})
	h.eventually("its VM gone again", func() bool { return h.destroyed.Load() > 0 })
	h.jits.Range(func(name, _ any) bool { t.Errorf("%v registered for a public repository", name); return false })
	h.public.Store(false)
	h.eventually("a runner once it is private again", func() bool {
		n := 0
		h.jits.Range(func(_, _ any) bool { n++; return true })
		return n == 1
	})
}

func TestJobNotice(t *testing.T) {
	h := newHarness(t, 2)
	h.c.cfg.cores, h.c.cfg.pCores = 10, 10
	h.c.load.mu.Lock()
	h.c.load.now = hostLoad{Other: 2, ok: true}
	h.c.load.mu.Unlock()
	h.c.coord.mu.Lock()
	h.c.coord.lastFull = map[string]noRoom{"app/macos": {since: time.Now(), why: "mini full"}}
	h.c.coord.mu.Unlock()
	j := available("app")
	j.QueueTime = time.Now().Add(-3 * time.Minute)
	h.send(&scaleset.RunnerScaleSetMessage{MessageID: 1, JobAvailableMessages: []*scaleset.JobAvailable{j}, Statistics: stats(1)})
	var notice string
	h.eventually("the runner got its notice", func() bool {
		h.notices.Range(func(_, v any) bool { notice = v.(string); return false })
		return notice != ""
	})
	for _, want := range []string{"Paddock: this job runs on studio, in a fresh macOS VM of its own.",
		"- Queued 3m0s before it started: 3m0s waiting for a Mac with room (mini full), 0s booting its VM.",
		"- CPU at its start: about 8.0 of studio's 10 cores"} {
		if !strings.Contains(notice, want) {
			t.Errorf("notice lacks %q:\n%s", want, notice)
		}
	}
}

func TestStatusShowsFallback(t *testing.T) {
	now := time.Now()
	mini := peer("mini", 0, 0, 0, now)
	mini.Why, mini.Waiting, mini.Overflow, mini.Refused = map[string]string{"linux": "full"}, map[string]int{"app/linux": 2},
		[]string{"web/linux"}, now.Unix()
	st := &Status{Host: "studio", Me: &Peer{Host: "studio", Free: map[string]int{"linux": 0}, Why: map[string]string{"linux": "disk"},
		Repos: []string{"app"}}, Peers: []Peer{mini}, Missing: []string{"actions", "statuses"}}
	got := fallbackText(st, defaultConfig())
	for _, want := range []string{"lacks actions and statuses (write)", "GitHub refused jobs at " + now.Format("15:04"),
		"Waiting for a Mac: 2 jobs of app (Ubuntu): mini full, studio low on disk",
		"Sent to GitHub's runners (ubuntu-24.04-arm) until a Mac has room: web's Ubuntu jobs"} {
		if !strings.Contains(got, want) {
			t.Errorf("status lacks %q:\n%s", want, got)
		}
	}
}

// Sent to GitHub lately, with a label github_runners no longer names: still Paddock's,
// and brought back. A value Paddock didn't write is the owner's, and never touched.
func TestFallbackOwnsOnlyWhatItSet(t *testing.T) {
	h := newHarness(t, 1)
	ctx, now := context.Background(), time.Now()
	h.appVars.mu.Lock()
	h.appVars.vars["PADDOCK_MACOS"] = variable{Name: "PADDOCK_MACOS", Value: "macos-25", UpdatedAt: now.Add(-time.Hour)}
	h.appVars.vars["PADDOCK_LINUX"] = variable{Name: "PADDOCK_LINUX", Value: "ubuntu-24.04-arm"}
	h.appVars.mu.Unlock()
	h.appVars.set("PADDOCK_SENT", map[string]string{"macos": "macos-25"})
	if _, err := h.c.coordTick(ctx, "me/ci", now); err != nil {
		t.Fatal(err)
	}
	fb := newFallback()
	h.c.fallbackTick(ctx, fb, now)
	h.c.fallbackTick(ctx, fb, now.Add(time.Minute+time.Second)) // a Mac has had room for a minute
	if h.appVars.get("PADDOCK_MACOS", nil) || h.appVars.get("PADDOCK_SENT", nil) {
		t.Error("Paddock's variable, under an old label, goes back to the Macs, and its record with it")
	}
	if !h.appVars.get("PADDOCK_LINUX", nil) {
		t.Error("the owner's own variable is left alone")
	}
}

// A run's refused job reruns alone when the run has a real failure too; a deployment a
// reviewer rejected is no refusal.
func TestFallbackRerunsOnlyRefusedJobs(t *testing.T) {
	h := newHarness(t, 1)
	ctx, now := context.Background(), time.Now()
	h.appVars.set("PADDOCK_MACOS", "x")
	h.appVars.mu.Lock()
	h.appVars.vars["PADDOCK_MACOS"] = variable{Name: "PADDOCK_MACOS", Value: "macos-26", UpdatedAt: now.Add(-10 * time.Minute)}
	h.appVars.mu.Unlock()
	h.appVars.set("PADDOCK_SENT", map[string]string{"macos": "macos-26"})
	run := WorkflowRun{ID: 7, Name: "CI", Status: "completed", Conclusion: "failure", HeadSHA: "abc", UpdatedAt: now,
		HTMLURL: "https://github.com/me/app/actions/runs/7"}
	refused := Job{ID: 3, RunID: 7, Status: "completed", Conclusion: "failure", Labels: []string{"macos-26"}, CreatedAt: now.Add(-time.Minute)}
	failed := Job{ID: 4, RunID: 7, Status: "completed", Conclusion: "failure", Labels: []string{"paddock-linux"}, RunnerID: 5,
		Steps: []json.RawMessage{[]byte("{}")}}
	h.actions.set(run, refused, failed)
	h.actions.rejected = true
	h.c.coordTick(ctx, "me/ci", now)
	fb := newFallback()
	h.c.fallbackTick(ctx, fb, now)
	if !h.c.githubTakes("macos") || len(h.actions.reruns)+len(h.actions.jobReruns) != 0 {
		t.Fatal("a rejected deployment is no refusal")
	}
	h.actions.mu.Lock()
	h.actions.rejected = false
	h.actions.mu.Unlock()
	h.c.fallbackTick(ctx, fb, now.Add(time.Second))
	if !slices.Equal(h.actions.jobReruns, []int64{3}) || len(h.actions.reruns) != 0 {
		t.Errorf("only the refused job reruns: jobs %v, runs %v", h.actions.jobReruns, h.actions.reruns)
	}
}

// A run whose jobs waited and that GitHub then drops from its newest runs still gets a
// final status: none stays pending.
func TestFallbackSettlesPendingStatus(t *testing.T) {
	h := newHarness(t, 1)
	ctx, now := context.Background(), time.Now()
	if !h.c.pool.TryAcquire("macos") {
		t.Fatal("acquire")
	}
	fb := newFallback()
	run := WorkflowRun{ID: 7, Name: "CI", Status: "queued", HeadSHA: "abc", HTMLURL: "https://github.com/me/app/actions/runs/7"}
	h.actions.set(run, Job{ID: 1, RunID: 7, Status: "queued", Labels: []string{"paddock-macos"}, CreatedAt: now})
	h.c.coordTick(ctx, "me/ci", now)
	h.c.fallbackTick(ctx, fb, now)
	if s := h.actions.lastStatus(); !strings.HasPrefix(s, "pending ") {
		t.Fatalf("status: %q", s)
	}
	h.c.pool.Release("macos")
	h.c.coordTick(ctx, "me/ci", now.Add(10*time.Second)) // room again: nothing else would look
	h.actions.mu.Lock()
	h.actions.runs = nil
	h.actions.mu.Unlock()
	h.c.fallbackTick(ctx, fb, now.Add(30*time.Second))
	if s := h.actions.lastStatus(); s != "success No job waits for a Mac now" {
		t.Errorf("status: %q", s)
	}
}

// A pending status that an earlier process set is found again at first sight of the run
// and settled, instead of staying pending for good.
func TestFallbackSettlesPendingStatusOfEarlierProcess(t *testing.T) {
	h := newHarness(t, 1)
	ctx, now := context.Background(), time.Now()
	h.actions.prior = []CommitStatus{{Context: "other", State: "pending", Description: "x"},
		{Context: "paddock (CI)", State: "pending", Description: "1 job waiting for a Mac: studio full"}}
	fb := newFallback() // a new steward: its memory of the run is empty
	run := WorkflowRun{ID: 7, Name: "CI", Status: "in_progress", HeadSHA: "abc", HTMLURL: "https://github.com/me/app/actions/runs/7"}
	h.actions.set(run, Job{ID: 1, RunID: 7, Status: "in_progress", Labels: []string{"paddock-macos"}, RunnerID: 3, CreatedAt: now})
	h.c.coordTick(ctx, "me/ci", now)
	h.c.fallbackTick(ctx, fb, now)
	if s := h.actions.lastStatus(); s != "success No job waits for a Mac now" {
		t.Errorf("status: %q", s)
	}
	h.c.fallbackTick(ctx, fb, now.Add(time.Second))
	if h.actions.statusReads != 1 {
		t.Errorf("the commit status is read once per run, not %d times", h.actions.statusReads)
	}
}

// A restart keeps the hold after a refusal; before the App's permissions are known,
// no job goes to GitHub.
func TestRefusalSurvivesRestart(t *testing.T) {
	h := newHarness(t, 1)
	now := time.Now()
	h.c.coord.mu.Lock()
	h.c.coord.checked = false
	h.c.coord.mu.Unlock()
	if h.c.githubTakes("linux") {
		t.Error("permissions not yet checked: GitHub takes nothing")
	}
	h.c.coord.mu.Lock()
	h.c.coord.checked = true
	h.c.coord.mu.Unlock()
	h.vars.set("PADDOCK_HOST_STUDIO", Peer{Host: "studio", TS: now.Add(-time.Minute).Unix(), Refused: now.Add(-time.Hour).Unix()})
	if _, err := h.c.coordTick(context.Background(), "me/ci", now); err != nil {
		t.Fatal(err)
	}
	if h.c.githubTakes("linux") {
		t.Error("the refusal is read back from this Mac's variable")
	}
}

// Setup shows a maintain run still at work however long ago it last wrote (a Windows
// build is quiet for an hour), but not one a power cut left marked running.
func TestProgressCurrent(t *testing.T) {
	kicked := time.Now()
	yes, no := func() bool { return true }, func() bool { return false }
	quiet := &Progress{Running: true, Started: kicked.Add(-20 * time.Minute), Updated: kicked.Add(-19 * time.Minute)}
	for _, tc := range []struct {
		what    string
		prog    *Progress
		running func() bool
		want    bool
	}{
		{"no progress yet", nil, yes, false},
		{"a quiet run still at work", quiet, yes, true},
		{"a run cut short, still marked running", quiet, no, false},
		{"an earlier run, finished", &Progress{Updated: kicked.Add(-time.Hour)}, no, false},
		{"a run kicked by this install", &Progress{Running: true, Updated: kicked.Add(time.Second)}, no, true},
	} {
		if got := progressCurrent(tc.prog, kicked, tc.running); got != tc.want {
			t.Errorf("%s: %v", tc.what, got)
		}
	}
}

// Setup follows what the service says the App lacks until nothing is missing.
func TestPollPermissions(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "paddock") // a socket path must be short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	cfg := defaultConfig()
	cfg.StateDir = dir
	ln, err := net.Listen("unix", controlSocket(cfg))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	answers := []string{
		`{"app":["actions","statuses"],"installation":["actions","statuses"]}`,
		`{"installation":["actions"]}`,
		`{}`,
	}
	go func() {
		for _, a := range answers {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = bufio.NewReader(conn).ReadString('\n')
			fmt.Fprintln(conn, "ok "+a)
			conn.Close()
		}
	}()
	defer func(d time.Duration) { permissionsEvery = d }(permissionsEvery)
	permissionsEvery = time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out := make(chan permCheck)
	go func() { pollPermissions(ctx, cfg, out); close(out) }()
	var got []permCheck
	for r := range out {
		got = append(got, r)
	}
	if len(got) != 3 || got[0].err != nil || len(got[0].pc.App) != 2 || len(got[1].pc.App) != 0 ||
		len(got[1].pc.Installation) != 1 || len(got[2].pc.Installation) != 0 {
		t.Fatalf("%+v", got)
	}
}

// Each round on GitHub is told once, step by step, and the second is plainly required.
func TestPermissionNotes(t *testing.T) {
	pc := &PermissionsCheck{App: []string{"actions", "statuses"}, AppURL: "https://x/app", InstallURL: "https://x/inst"}
	notes, detail := permissionNotes(pc, "app")
	text := stripANSI(strings.Join(notes, "\n"))
	for _, want := range []string{"Round 1 of 2", "set Actions to Read and write", "set Commit statuses to Read and write",
		"3. Scroll down and click Save changes", "round 2, and it is required", "https://x/app"} {
		if !strings.Contains(text, want) {
			t.Errorf("round 1 lacks %q:\n%s", want, text)
		}
	}
	if !strings.Contains(detail, "round 1 of 2") {
		t.Error(detail)
	}
	pc.App = []string{"statuses"} // only one left to save
	notes, _ = permissionNotes(pc, "app")
	if text = stripANSI(strings.Join(notes, "\n")); strings.Contains(text, "set Actions") || !strings.Contains(text, "2. Scroll down") {
		t.Errorf("only Commit statuses is missing:\n%s", text)
	}
	notes, detail = permissionNotes(pc, "installation")
	text = stripANSI(strings.Join(notes, "\n"))
	for _, want := range []string{"Round 2 of 2", "(required)", "requesting updated permissions", "green Accept new permissions button",
		"keeps waiting", "https://x/inst"} {
		if !strings.Contains(text, want) {
			t.Errorf("round 2 lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Review request") || !strings.Contains(detail, "round 2 of 2") {
		t.Error(text, detail)
	}
}

// A script is replaced, never rewritten in place: a running maintain is executing it.
func TestWriteFileKeepsOpenReaders(t *testing.T) {
	p := filepath.Join(t.TempDir(), "build-image.sh")
	if err := writeFile(p, []byte("old\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := writeFile(p, []byte("new\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(f); string(b) != "old\n" {
		t.Errorf("the open file changed: %q", b)
	}
	if b, _ := os.ReadFile(p); string(b) != "new\n" {
		t.Errorf("the path: %q", b)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o755 {
		t.Errorf("mode %v", fi.Mode())
	}
}

// An update waits for runners with a job, not for VMs still booting or idle.
func TestUpdateWaitsOnlyForJobs(t *testing.T) {
	st := &Status{Sets: []SetStatus{
		{Runners: []Runner{{State: "booting"}, {State: "idle"}}},
		{Runners: []Runner{{State: "busy"}, {State: "finishing"}}},
	}}
	if n := withJobs(st); n != 2 {
		t.Errorf("runners with a job: %d, want 2", n)
	}
}
