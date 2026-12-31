package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Platform is one kind of throwaway VM a job can ask for with `runs-on: <host>-<name>`.
type Platform struct {
	Driver    string `json:"driver"`    // "tart" or "qemu"
	Image     string `json:"image"`     // tart: OCI image the base VM is derived from
	Provision string `json:"provision"` // tart: script baked into the base VM by `maintain`
	BaseDisk  string `json:"base_disk"` // qemu: read-only qcow2 every job overlays
	EFIVars   string `json:"efi_vars"`  // qemu: UEFI variable store template
	SSHKey    string `json:"ssh_key"`   // qemu: key for the guest's `runner` account
	SSHUser   string `json:"ssh_user"`  // qemu
	CPU       int    `json:"cpu"`       // vCPUs per VM; 0 (the default): all of the Mac's cores
	MemoryGB  int    `json:"memory_gb"` // guest RAM per VM
	Max       int    `json:"max"`       // concurrent VMs of this platform
	RunnerOS  string `json:"runner_os"` // actions/runner package: osx, linux, win
}

type Duration struct{ time.Duration }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	d.Duration = v
	return err
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

type Config struct {
	Owner  string `json:"owner"`  // the GitHub user whose private repos are served
	AppID  string `json:"app_id"` // GitHub App ID or client ID
	AppKey string `json:"app_key"`
	Host   string `json:"host"` // this Mac: names its scale sets, e.g. studio-linux (default: its name)
	// Pool is the label prefix workflows target, shared by every Mac of the pool:
	// runs-on: paddock-linux reaches whichever Mac has room.
	Pool string `json:"pool"`
	// ControlRepo holds the pool's shared state: each Mac's PADDOCK_HOST_* variable and the
	// PADDOCK_ROUTE_* routes (coord.go). Default: the first repository, by name, that the
	// pool serves, which every Mac of the pool works out the same way.
	ControlRepo string `json:"control_repo"`
	// Available: this Mac takes jobs, until `paddock available off` says otherwise
	// (availableNow). Default: yes on a desktop, no on a laptop (sizeFor).
	Available      bool     `json:"available"`
	ExcludeRepos   []string `json:"exclude_repos"`
	MemoryBudgetGB int      `json:"memory_budget_gb"` // guest RAM across all VMs
	MinFreeDiskGB  int      `json:"min_free_disk_gb"` // no new VM or image pull below this
	Nice           int      `json:"nice"`
	Softnet        bool     `json:"softnet"`       // isolate Tart VMs from the LAN and this host
	SoftnetAllow   string   `json:"softnet_allow"` // Softnet rules: what to let through anyway (softnetArgs)

	DiscoveryInterval Duration `json:"discovery_interval"`
	// IdleTimeout: a runner listening for a job that gets none is torn down. Waiting
	// for GitHub is not work, so this is no limit on anything slow (stall.go).
	IdleTimeout Duration `json:"idle_timeout"`
	// JobTimeout: a job still running after this is ended. It mirrors GitHub's own
	// limit for a job on a self-hosted runner (5 days), so it never ends a job GitHub
	// would let run; GitHub ends the job first, and this only frees the VM.
	JobTimeout Duration `json:"job_timeout"`
	// GitHubRunners are the GitHub-hosted runner labels each platform's jobs go to while no
	// Mac of the pool can start them (fallback.go). "" keeps a platform on the Macs.
	GitHubRunners map[string]string `json:"github_runners"`

	StateDir    string `json:"state_dir"`
	LogDir      string `json:"log_dir"`
	RunnerCache string `json:"runner_cache"`
	BinDir      string `json:"bin_dir"`
	QemuPrefix  string `json:"qemu_prefix"`

	Platforms map[string]*Platform `json:"platforms"`

	cores, pCores int // this Mac's logical CPUs, and its performance cores among them (sizeFor)
	laptop        bool
}

// provision adds what GitHub's hosted images have and Cirrus's lack: PowerShell, from its
// official release (SHA-256-verified), the same way on Ubuntu and macOS, so no package
// manager's renames can break it; and on Ubuntu, 4 GB of swap, as GitHub's Ubuntu runners
// have (runner-images, configure-environment.sh), so a job whose peak passes the VM's
// memory is slowed instead of killed. fallocate writes no data: the swap costs the Mac's
// disk only what a job pages out.
const provision = `set -euo pipefail
# A VM just booted may not resolve names yet, and the network may drop: wait, then retry.
# The network is an outside event, not work that may be slow: 900 tries, 2 s apart (30
# minutes or more), and then the steps below try anyway.
for i in $(seq 900); do curl -fsS -o /dev/null https://api.github.com && break; sleep 2; done
get() { curl -fsSL --retry 5 --retry-all-errors --retry-delay 3 "$@"; }
os=$(uname -s | tr A-Z a-z); [ "$os" = darwin ] && os=osx
if [ "$os" = linux ] && [ -z "$(swapon --noheadings)" ]; then
  sudo fallocate -l 4G /swapfile && sudo chmod 600 /swapfile && sudo mkswap /swapfile >/dev/null
  echo '/swapfile none swap sw 0 0' | sudo tee -a /etc/fstab >/dev/null && sudo swapon /swapfile
fi
v=$(get https://api.github.com/repos/PowerShell/PowerShell/releases/latest | sed -n 's/.*"tag_name": *"v\([^"]*\)".*/\1/p')
f=powershell-$v-$os-arm64.tar.gz
cd "$(mktemp -d)"
get -O "https://github.com/PowerShell/PowerShell/releases/download/v$v/$f"
get "https://github.com/PowerShell/PowerShell/releases/download/v$v/hashes.sha256" |
  iconv -f UTF-16LE -t UTF-8 | tr -d '\r' | grep " \*$f$" | sed 's/ \*/  /' | shasum -a 256 -c -  # UTF-16, CRLF
d=/usr/local/microsoft/powershell/7
sudo mkdir -p "$d" /usr/local/bin && sudo tar -xzf "$f" -C "$d" && sudo chmod +x "$d/pwsh"
sudo ln -sf "$d/pwsh" /usr/local/bin/pwsh
pwsh -v`

var hardware = sync.OnceValue(detectHardware) // a variable: tests size a fixed Mac

func defaultConfig() *Config { return defaultConfigFor(hardware()) }

// defaultConfigFor is the configuration a Mac needs no file for: everything but the
// GitHub App, sized from the hardware (sizeFor).
func defaultConfigFor(h Hardware) *Config {
	c := &Config{
		AppKey:            "~/secrets/app.pem",
		Pool:              "paddock",
		MinFreeDiskGB:     40,
		Softnet:           true,
		DiscoveryInterval: Duration{5 * time.Minute},
		IdleTimeout:       Duration{10 * time.Minute},
		JobTimeout:        Duration{5*24*time.Hour + 10*time.Minute},
		// GitHub's standard arm64 runners, which private repositories may use: the same
		// systems as Paddock's VMs (Ubuntu 24.04, macOS 26, Windows 11, all on arm64).
		GitHubRunners: map[string]string{"linux": "ubuntu-24.04-arm", "macos": "macos-26", "windows": "windows-11-arm"},
		StateDir:      "~/state",
		LogDir:        "~/logs",
		RunnerCache:   "~/cache/runners",
		BinDir:        "/opt/paddock/bin",
		QemuPrefix:    "/opt/homebrew",
		Platforms: map[string]*Platform{
			"macos": {Driver: "tart", Image: "ghcr.io/cirruslabs/macos-tahoe-xcode:latest",
				Provision: provision, RunnerOS: "osx"},
			"linux": {Driver: "tart", Image: "ghcr.io/cirruslabs/ubuntu-runner-arm64:24.04",
				Provision: provision, RunnerOS: "linux"},
			"windows": {Driver: "qemu", BaseDisk: "~/windows/base.qcow2",
				EFIVars: "~/windows/efi-vars.fd", SSHKey: "~/windows/id_ed25519",
				SSHUser: "runner", RunnerOS: "win"},
		},
	}
	sizeFor(h, c)
	return c
}

func expand(p string) string {
	home, _ := os.UserHomeDir()
	return expandIn(p, home)
}

func expandIn(p, home string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		p = filepath.Join(home, strings.TrimPrefix(p, "~"))
	}
	return p
}

// ownerHome is the home of the account owning path: in a config file, `~` means
// the service account's home even when an admin reads it (`paddock status`).
func ownerHome(path string) string {
	if info, err := os.Stat(path); err == nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			if u, err := user.LookupId(strconv.Itoa(int(st.Uid))); err == nil {
				return u.HomeDir
			}
		}
	}
	home, _ := os.UserHomeDir()
	return home
}

func loadConfig(path string) (*Config, error) {
	cfg := defaultConfig()
	path = expand(path)
	home := ownerHome(path)
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// Platforms given in the file are merged field by field over the defaults.
	var raw struct {
		Platforms map[string]json.RawMessage `json:"platforms"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	// Decoding into the map would replace each default platform wholesale.
	defaults := cfg.Platforms
	cfg.Platforms = nil
	if err := strictUnmarshal(b, cfg); err != nil { // a typo must not silently fall back to a default
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	cfg.Platforms = defaults
	if raw.Platforms != nil {
		merged := map[string]*Platform{}
		for name, p := range defaults {
			merged[name] = p
		}
		for name, msg := range raw.Platforms {
			p := merged[name]
			if p == nil {
				p = &Platform{}
			}
			if string(msg) == "null" { // "windows": null switches a platform off
				delete(merged, name)
				continue
			}
			if err := strictUnmarshal(msg, p); err != nil {
				return nil, fmt.Errorf("%s: platform %s: %w", path, name, err)
			}
			merged[name] = p
		}
		cfg.Platforms = merged
	}
	for _, s := range []*string{&cfg.AppKey, &cfg.StateDir, &cfg.LogDir, &cfg.RunnerCache, &cfg.BinDir} {
		*s = expandIn(*s, home)
	}
	for _, p := range cfg.Platforms {
		p.BaseDisk, p.EFIVars, p.SSHKey = expandIn(p.BaseDisk, home), expandIn(p.EFIVars, home), expandIn(p.SSHKey, home)
	}
	return cfg, cfg.validate()
}

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,30}$`)

// labelRe is a GitHub-hosted runner label, or "" for none.
var labelRe = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]{0,99})?$`)

func strictUnmarshal(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

func (c *Config) validate() error {
	var errs []error
	if c.Owner == "" || c.AppID == "" {
		errs = append(errs, errors.New("`owner` and `app_id` are required"))
	}
	if !nameRe.MatchString(c.Host) || !nameRe.MatchString(c.Pool) {
		errs = append(errs, errors.New("`host` and `pool` must be lowercase letters, digits and dashes"))
	}
	for name, l := range c.GitHubRunners {
		if !labelRe.MatchString(l) {
			errs = append(errs, fmt.Errorf("github_runners %s: %q isn't a runner label", name, l))
		}
	}
	for name, p := range c.Platforms {
		switch {
		case p.Driver != "tart" && p.Driver != "qemu":
			errs = append(errs, fmt.Errorf("platform %s: driver must be tart or qemu", name))
		case p.MemoryGB < 1 || p.Max < 1:
			errs = append(errs, fmt.Errorf("platform %s: memory_gb and max must be ≥ 1", name))
		case p.CPU < 0 || p.CPU > c.cores:
			errs = append(errs, fmt.Errorf("platform %s: cpu must be 0 (all cores) to %d", name, c.cores))
		case p.MemoryGB > c.MemoryBudgetGB:
			errs = append(errs, fmt.Errorf("platform %s: memory_gb exceeds memory_budget_gb", name))
		case p.RunnerOS != "osx" && p.RunnerOS != "linux" && p.RunnerOS != "win":
			errs = append(errs, fmt.Errorf("platform %s: runner_os must be osx, linux or win", name))
		}
	}
	return errors.Join(errs...)
}

// VCPUs is how many vCPUs a VM of this platform gets: all of the Mac's cores unless
// config.json says fewer. More would not run faster (Virtualization.framework allows up to
// 64, well past the cores), only make the guest's threads queue on the host's.
func (c *Config) VCPUs(platform string) int {
	if p := c.Platforms[platform]; p != nil && p.CPU > 0 {
		return min(p.CPU, c.cores)
	}
	return c.cores
}

// Label is what workflows write in `runs-on`: the pool's, shared across machines.
func (c *Config) Label(platform string) string { return c.Pool + "-" + platform }

// ScaleSetName is this machine's scale set for a platform, labeled Label: unique per
// repository. A scale set's name is not a label of its own once it has labels.
func (c *Config) ScaleSetName(platform string) string { return c.Host + "-" + platform }

// PinLabel is what pins a job to this machine, `runs-on: studio-linux`: the only label
// of its pin scale set, PinSetName, which takes those jobs whichever Mac leads.
func (c *Config) PinLabel(platform string) string { return c.Host + "-" + platform }

// PinSetName is this machine's pin scale set for a platform (PinLabel).
func (c *Config) PinSetName(platform string) string { return c.PinLabel(platform) + "-pin" }

func (c *Config) PlatformNames() []string {
	names := make([]string, 0, len(c.Platforms))
	for n := range c.Platforms {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func (c *Config) Excluded(repo string) bool {
	for _, r := range c.ExcludeRepos {
		if strings.EqualFold(r, repo) {
			return true
		}
	}
	return false
}
