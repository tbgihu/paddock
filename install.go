package main

// The privileged half of setup: `sudo paddock install` and `sudo paddock uninstall`.
// The rest of setup (the GitHub App, progress, the Windows ISO) runs as the Mac's
// own user and calls these. Everything here is idempotent: re-running it repairs a
// Mac and rolls out a new version.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"text/template"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

//go:embed assets
var assets embed.FS

const (
	serviceUser = "paddock"
	serviceHome = "/Users/" + serviceUser
	prefix      = "/opt/paddock"
	labelPrefix = "io.github.tbgihu.paddock."
	pfAnchor    = "com.apple/paddock"
	// The keys an update must be signed by (update.go): assets/allowed_signers as the
	// Paddock first installed here carried them, root-owned, where no update changes them.
	signersPath = prefix + "/allowed_signers"
)

var configPath = serviceHome + "/config.json"

type installOpts struct {
	AppID, Owner, KeyFile string // a new GitHub App (setup created it)
	WindowsISO            string // moved into place; the Windows image is built from it
	NoWindows             bool   // this Mac runs no Windows jobs
	NoDownloads           bool   // keep the images and runner software as they are (downloads.go)
}

func installCmd(args []string) error {
	var o installOpts
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	fs.StringVar(&o.AppID, "app-id", "", "")
	fs.StringVar(&o.Owner, "owner", "", "")
	fs.StringVar(&o.KeyFile, "app-key", "", "")
	fs.StringVar(&o.WindowsISO, "windows-iso", "", "")
	fs.BoolVar(&o.NoWindows, "no-windows", false, "")
	fs.BoolVar(&o.NoDownloads, "no-downloads", false, "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if (o.AppID == "") != (o.KeyFile == "") || (o.AppID != "") != (o.Owner != "") {
		return errors.New("--app-id, --owner and --app-key go together")
	}
	if os.Geteuid() != 0 {
		return errors.New("install needs root: run `paddock setup` instead")
	}
	// Once begun, an install ends by itself, installed or not: a Ctrl-C or a closed window,
	// which reach it too, stop only setup.
	signal.Ignore(syscall.SIGINT, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGPIPE)
	return install(context.Background(), o)
}

func install(ctx context.Context, o installOpts) error {
	if err := pinSigners(); err != nil {
		return err
	}
	if err := ensureUser(); err != nil {
		return err
	}
	u, err := user.Lookup(serviceUser)
	if err != nil {
		return err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid := staffGID()
	own := func(p string, mode os.FileMode) error {
		if err := os.Chmod(p, mode); err != nil {
			return err
		}
		return os.Chown(p, uid, gid)
	}
	if err := own(serviceHome, 0o750); err != nil { // the Mac's own users may read status and logs
		return err
	}
	for _, d := range []string{"state", "logs", "cache", "cache/runners", "windows", "secrets"} {
		p := filepath.Join(serviceHome, d)
		mode := os.FileMode(0o755)
		if d == "secrets" || d == "windows" { // the App key; Windows' SSH key
			mode = 0o700
		}
		if err := os.MkdirAll(p, mode); err != nil {
			return err
		}
		if err := own(p, mode); err != nil {
			return err
		}
	}

	if err := storeApp(o, filepath.Join(serviceHome, "secrets"), uid, gid); err != nil {
		return err
	}
	if o.WindowsISO != "" {
		dst := filepath.Join(serviceHome, "windows/windows.iso")
		if err := os.Rename(o.WindowsISO, dst); err != nil { // same disk: instant
			if err := copyFile(o.WindowsISO, dst, 0o644); err != nil {
				return err
			}
			_ = os.Remove(o.WindowsISO)
		}
		if err := own(dst, 0o644); err != nil {
			return err
		}
	}

	if o.NoDownloads { // before maintain can start; as the service, whose folder it is, not as root
		off := &Config{StateDir: filepath.Join(serviceHome, "state")}
		if out, err := exec.Command("/usr/bin/sudo", "-u", serviceUser, "/bin/sh", "-c", `mkdir -p "$1" && echo off > "$2"`,
			"sh", off.StateDir, downloadsPath(off)).CombinedOutput(); err != nil {
			return fmt.Errorf("switching downloads off: %w: %s", err, out)
		}
	}

	return replaceInstalled(ctx, o)
}

// replaceInstalled installs this program and its tools, and starts the services with them. If
// a version runs here already, the new one is on trial (trial.go).
func replaceInstalled(ctx context.Context, o installOpts) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cfg, _ := loadConfig(configPath)
	trial := cfg != nil && trialRuns(self, o.AppID != "", controllerWatch(cfg))
	if trial {
		var plists []string
		for _, d := range daemons {
			plists = append(plists, d.Path())
		}
		if err := keepInstalled(prefix, previousPrefix, plists); err != nil {
			return err
		}
		defer os.RemoveAll(previousPrefix)
	}
	err = installProgram(ctx, o, self)
	if !trial {
		if err == nil {
			_ = os.Remove(refusedPath)
		}
		return err
	}
	if err != nil { // half of it: not left so
		if back := restoreInstalled(); back != nil {
			return fmt.Errorf("%w; putting the previous version back failed too: %v", err, back)
		}
		return fmt.Errorf("%w; the previous version is back", err)
	}
	refuse, err := judge(ctx, controllerWatch(cfg), restoreInstalled)
	switch {
	case refuse != "" && sourceCommit != "":
		b, _ := json.Marshal(refusedVersion{installed(), refuse, time.Now()})
		if werr := writeFile(refusedPath, b, 0o644); werr != nil {
			err = errors.Join(err, werr)
		}
	case err == nil:
		_ = os.Remove(refusedPath)
	}
	return err
}

// setuidRoot: Softnet needs it for vmnet (it drops root once set up). Enforced on every run,
// and checked: without it every Tart VM fails to start.
func setuidRoot(softnet string) error {
	if err := os.Chown(softnet, 0, 0); err != nil {
		return err
	}
	if err := os.Chmod(softnet, 0o755|os.ModeSetuid); err != nil {
		return err
	}
	if fi, err := os.Stat(softnet); err != nil || fi.Mode()&os.ModeSetuid == 0 {
		return errors.New("Softnet could not be made setuid root")
	}
	return nil
}

func installProgram(ctx context.Context, o installOpts, self string) error {
	for _, d := range []string{prefix, prefix + "/bin", prefix + "/windows", prefix + "/pf"} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	if err := installTool(ctx, prefix, tartTool, func(dir string) error {
		if err := signedBy(filepath.Join(dir, "tart.app"), tartTeam); err != nil {
			return err
		}
		_ = os.RemoveAll(prefix + "/tart.app")
		if err := os.Rename(filepath.Join(dir, "tart.app"), prefix+"/tart.app"); err != nil {
			return err
		}
		_ = os.Remove(prefix + "/bin/tart")
		return os.Symlink(prefix+"/tart.app/Contents/MacOS/tart", prefix+"/bin/tart") // runs from its signed bundle
	}); err != nil {
		return fmt.Errorf("Tart: %w", err)
	}
	softnet := prefix + "/bin/softnet"
	if err := installTool(ctx, prefix, softnetTool, func(dir string) error {
		return copyFile(filepath.Join(dir, "softnet"), softnet, 0o755)
	}); err != nil {
		return fmt.Errorf("Softnet: %w", err)
	}
	// The VPN-safe network's user-mode stack (relay.go), on every Mac: a VPN may come up
	// at any time.
	if err := installTool(ctx, prefix, gvproxyTool, func(dir string) error {
		return copyFile(filepath.Join(dir, "gvproxy-darwin"), prefix+"/bin/gvproxy", 0o755)
	}); err != nil {
		return fmt.Errorf("gvproxy: %w", err)
	}
	if err := setuidRoot(softnet); err != nil {
		return err
	}

	binChanged := !sameFile(self, prefix+"/bin/paddock")
	if binChanged {
		if err := copyFile(self, prefix+"/bin/paddock.new", 0o755); err != nil {
			return err
		}
		if err := os.Rename(prefix+"/bin/paddock.new", prefix+"/bin/paddock"); err != nil {
			return err
		}
	}
	_ = os.MkdirAll("/usr/local/bin", 0o755)
	_ = os.Remove("/usr/local/bin/paddock")
	if err := os.Symlink(prefix+"/bin/paddock", "/usr/local/bin/paddock"); err != nil {
		return err
	}
	for _, f := range []string{"build-image.sh", "autounattend.xml", "setup.ps1", "update.ps1"} {
		b, _ := assets.ReadFile("assets/windows/" + f)
		mode := os.FileMode(0o644)
		if strings.HasSuffix(f, ".sh") {
			mode = 0o755
		}
		if err := writeFile(filepath.Join(prefix, "windows", f), b, mode); err != nil {
			return err
		}
	}

	pf, _ := assets.ReadFile("assets/pf.conf")
	if err := os.WriteFile(prefix+"/pf/paddock.conf", pf, 0o644); err != nil {
		return err
	}
	// Loaded now, not only by the pf daemon at boot, so changed rules apply at once. A
	// rule set that doesn't parse is refused whole, leaving the anchor as it was.
	if out, err := exec.Command("/sbin/pfctl", "-a", pfAnchor, "-f", prefix+"/pf/paddock.conf").CombinedOutput(); err != nil {
		return fmt.Errorf("firewall rules: %s", out)
	}
	if err := os.WriteFile("/etc/newsyslog.d/paddock.conf", []byte(newsyslogConf), 0o644); err != nil {
		return err
	}
	// Every job's VM takes a DHCP lease from macOS's own server, which hands out about
	// 250 addresses: with its default lease of a day, a busy Mac would run out.
	_ = exec.Command("/usr/bin/defaults", "write",
		"/Library/Preferences/SystemConfiguration/com.apple.InternetSharing.default.plist",
		"bootpd", "-dict-add", "DHCPLeaseTimeSecs", "-int", "600").Run()
	// Always on: never sleep, restart after a power cut or a freeze.
	_ = exec.Command("/usr/bin/pmset", "-a", "sleep", "0", "disksleep", "0", "autorestart", "1", "womp", "1").Run()
	_ = exec.Command("/usr/sbin/systemsetup", "-setrestartfreeze", "on").Run()

	for _, d := range daemons {
		if err := installDaemon(d, binChanged); err != nil {
			return fmt.Errorf("%s: %w", d.Name, err)
		}
	}
	if o.AppID != "" {
		// A new App: a controller still running has the old one's credentials. It runs no
		// job (a Mac gets a new App only when new, or when GitHub rejects the old one).
		_ = exec.Command("/bin/launchctl", "kickstart", "-k", "system/"+labelPrefix+"controller").Run()
	}
	// The first run fetches everything; later runs only what is missing or new.
	_ = exec.Command("/bin/launchctl", "kickstart", "system/"+labelPrefix+"maintain").Run()
	return nil
}

func staffGID() int {
	g, err := user.LookupGroup("staff")
	if err != nil {
		return 20
	}
	n, _ := strconv.Atoi(g.Gid)
	return n
}

// ensureUser creates the service account: standard (never admin), hidden, no login
// shell, so nobody can log in or SSH in as it. macOS requires a password; a random one
// nobody knows.
func ensureUser() error {
	if _, err := user.Lookup(serviceUser); err != nil {
		b := make([]byte, 33)
		_, _ = rand.Read(b)
		cmd := exec.Command("/usr/sbin/sysadminctl", "-addUser", serviceUser, "-fullName", "Paddock",
			"-shell", "/usr/bin/false", "-home", serviceHome, "-password", "-")
		cmd.Stdin = strings.NewReader(base64.StdEncoding.EncodeToString(b) + "\n")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("creating the %s user: %v: %s", serviceUser, err, out)
		}
		if _, err := user.Lookup(serviceUser); err != nil {
			return fmt.Errorf("creating the %s user failed", serviceUser)
		}
		_ = exec.Command("/usr/sbin/createhomedir", "-c", "-u", serviceUser).Run()
		_ = exec.Command("/usr/bin/dscl", ".", "-create", "/Users/"+serviceUser, "IsHidden", "1").Run()
	}
	if exec.Command("/usr/sbin/dseditgroup", "-o", "checkmember", "-m", serviceUser, "admin").Run() == nil {
		return fmt.Errorf("the %s user must not be an administrator", serviceUser)
	}
	return exec.Command("/usr/bin/dscl", ".", "-create", "/Users/"+serviceUser, "UserShell", "/usr/bin/false").Run()
}

var appIDRe = regexp.MustCompile(`^[A-Za-z0-9]{1,40}$`)

// storeApp puts a new GitHub App's credentials in place as one, or not at all: the key
// first, under a name of that App's own, which nothing uses yet; then config.json, whose
// one rename switches the App's ID, its owner and the key's path together, once the
// new file is known to load. Only then are other Apps' keys removed. However it is cut
// short, the service finds one App's ID with that same App's key. Without a new App, it
// only writes config.json.
func storeApp(o installOpts, secrets string, uid, gid int) error {
	if o.AppID == "" {
		return writeConfig(o, uid, gid)
	}
	if !appIDRe.MatchString(o.AppID) {
		return fmt.Errorf("%q isn't a GitHub App ID", o.AppID)
	}
	b, err := os.ReadFile(o.KeyFile)
	if err != nil {
		return err
	}
	if _, err := jwt.ParseRSAPrivateKeyFromPEM(b); err != nil {
		return fmt.Errorf("the new App's private key: %w", err)
	}
	name := "app-" + o.AppID + ".pem"
	key := filepath.Join(secrets, name)
	if err := writeFile(key, b, 0o600); err != nil {
		return err
	}
	if err := os.Chown(key, uid, gid); err != nil {
		return err
	}
	if err := writeConfig(o, uid, gid); err != nil {
		return err
	}
	old, _ := filepath.Glob(filepath.Join(secrets, "*.pem"))
	for _, p := range old {
		if filepath.Base(p) != name {
			_ = os.Remove(p)
		}
	}
	_ = os.Remove(o.KeyFile)
	return nil
}

// decodeObject reads a JSON object keeping its numbers as written, so that rewriting it
// changes nothing but what the caller changes.
func decodeObject(b []byte) (map[string]any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var m map[string]any
	if err := d.Decode(&m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, errors.New("not a JSON object")
	}
	return m, nil
}

// writeConfig keeps whatever the owner set in config.json and adds what setup knows. The
// new file replaces the old only once it loads: a file that doesn't is left as it was.
func writeConfig(o installOpts, uid, gid int) error {
	m := map[string]any{}
	if b, err := os.ReadFile(configPath); err == nil {
		if m, err = decodeObject(b); err != nil {
			return fmt.Errorf("%s: %w", configPath, err)
		}
	}
	if o.AppID != "" {
		m["app_id"], m["owner"], m["app_key"] = o.AppID, o.Owner, "~/secrets/app-"+o.AppID+".pem"
	}
	if o.NoWindows {
		p, _ := m["platforms"].(map[string]any)
		if p == nil {
			p = map[string]any{}
		}
		p["windows"] = nil
		m["platforms"] = p
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	tmp := configPath + ".new"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	defer os.Remove(tmp)
	if err := os.Chmod(tmp, 0o644); err != nil {
		return err
	}
	if err := os.Chown(tmp, uid, gid); err != nil {
		return err
	}
	if m["app_id"] != nil { // without a GitHub App yet, setup creates it next
		if _, err := loadConfig(tmp); err != nil { // a broken file fails here, not in the service
			return errors.New(strings.ReplaceAll(err.Error(), tmp, configPath))
		}
	}
	return os.Rename(tmp, configPath) // whole: the service may be reading it
}

// tool is a program Paddock installs from its publisher's releases: one file, at one
// version, with the SHA-256 it must have. Both are part of Paddock's own signed source, so
// whoever takes over a publisher's account can't change what a Mac installs.
type tool struct{ url, sha256 string }

// The tools every Mac gets. To move one to a newer version, take the SHA-256 from its
// release's checksum file, compare it with the digest GitHub's API gives for the file (and,
// for Tart and Softnet, with their Homebrew formulas), and change both here.
var (
	tartTool    = tool{"https://github.com/openai/tart/releases/download/2.43.0/tart.tar.gz", "5816bc7d7c292bea1255a0f6a394d3765b07fe776ed899cf8e8de4459a2c1411"}
	softnetTool = tool{"https://github.com/openai/softnet/releases/download/0.26.0/softnet.tar.gz", "8469759f9cdfaaba52a150b629877985129308461702bc074c3ad7727837db82"}
	gvproxyTool = tool{"https://github.com/containers/gvisor-tap-vsock/releases/download/v0.9.1/gvproxy-darwin", "25d14c07b1aa04a99ceca014be7fb723be045a8884320b59e5b14dbe58e1eff3"}
)

// tartTeam is the Apple developer team that signs Tart (Cirrus Labs, Inc.). Softnet and
// gvproxy are signed by no team.
const tartTeam = "9M2P8L4D89"

// installTool downloads t, refuses it unless it has its SHA-256, and installs it with put,
// from a folder that holds the file, unpacked if it is a .tar.gz. What is in place is
// recorded under stamps, by address and SHA-256: exactly t is left alone, and anything
// else, older or newer, is replaced by t, once.
func installTool(ctx context.Context, stamps string, t tool, put func(dir string) error) error {
	asset := path.Base(t.url)
	name := strings.TrimSuffix(asset, ".tar.gz")
	stamp := filepath.Join(stamps, "."+name+".version")
	want := t.url + " " + t.sha256
	if have, _ := os.ReadFile(stamp); string(have) == want {
		return nil
	}
	dir, err := os.MkdirTemp("", "paddock-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, asset)
	if err := download(ctx, t.url, file, t.sha256); err != nil {
		return err
	}
	if name != asset {
		if out, err := exec.Command("/usr/bin/tar", "-xzf", file, "-C", dir).CombinedOutput(); err != nil {
			return fmt.Errorf("unpacking %s: %s", asset, out)
		}
	}
	if err := put(dir); err != nil {
		return err
	}
	return os.WriteFile(stamp, []byte(want), 0o644)
}

// signedBy refuses a program whose code signature is not whole, or not made with a
// Developer ID of Apple's developer team.
func signedBy(program, team string) error {
	// Developer ID Application: TN3127, Inside Code Signing: Requirements.
	req := `=anchor apple generic and certificate 1[field.1.2.840.113635.100.6.2.6] and ` +
		`certificate leaf[field.1.2.840.113635.100.6.1.13] and certificate leaf[subject.OU] = "` + team + `"`
	if out, err := exec.Command("/usr/bin/codesign", "--verify", "--strict", "-R", req, program).CombinedOutput(); err != nil {
		return fmt.Errorf("not signed by its developer (team %s): %s", team, bytes.TrimSpace(out))
	}
	return nil
}

func fetch(ctx context.Context, url string, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "paddock")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	_, err = io.Copy(w, resp.Body)
	return err
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// writeFile replaces dst with a new file, never rewriting it in place: a running
// maintain may be executing it (bash reads a script as it goes, and a Windows build
// lasts an hour), and keeps reading the file it opened.
func writeFile(dst string, b []byte, mode os.FileMode) error {
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func sameFile(a, b string) bool {
	h := func(p string) []byte {
		f, err := os.Open(p)
		if err != nil {
			return nil
		}
		defer f.Close()
		s := sha256.New()
		_, _ = io.Copy(s, f)
		return s.Sum(nil)
	}
	x, y := h(a), h(b)
	return x != nil && bytes.Equal(x, y)
}

// ------------------------------------------------------------------ launchd

type daemon struct {
	Name, Comment     string
	Args              []string
	AsService         bool // runs as the paddock user, in a security session of its own
	KeepAlive, AtLoad bool
	Weekly            bool // Sundays at 04:17
	LowPriority       bool
	// Interactive lifts launchd's default throttling (launchd.plist(5), ProcessType),
	// which its children inherit as the utility QoS clamp. A Windows guest of all the
	// Mac's cores, clamped so, took 644 to 691 s to boot on a busy Mac against 23 to 39 s
	// unclamped (4 vCPUs: 51 to 60 s against 21 to 23 s), past the minutes GitHub waits
	// before it hands the job to another scale set. The VMs keep their nice, so the
	// owner's own work still comes first.
	Interactive bool
	ExitTimeOut int
	Log         string
}

var daemons = []daemon{
	{Name: "pf", Comment: "Loads the paddock user's firewall rules at boot and keeps pf on.",
		Args:   []string{"/bin/sh", "-c", "/sbin/pfctl -a " + pfAnchor + " -f " + prefix + "/pf/paddock.conf && /sbin/pfctl -E"},
		AtLoad: true, Log: "/var/log/paddock-pf.log"},
	{Name: "maintain", Comment: "Fresh VM images and runner packages, weekly.",
		Args: []string{prefix + "/bin/paddock", "maintain"}, AsService: true, Weekly: true, LowPriority: true,
		Log: serviceHome + "/logs/maintain.log"},
	{Name: "controller", Comment: "Takes GitHub Actions jobs and runs each in a throwaway VM.",
		Args: []string{prefix + "/bin/paddock", "run"}, AsService: true, KeepAlive: true, AtLoad: true,
		Interactive: true, ExitTimeOut: 90, Log: serviceHome + "/logs/controller.log"}, // on SIGTERM it destroys its VMs
}

var plistTmpl = template.Must(template.New("plist").Parse(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>{{.Label}}</string>
  <!-- {{.Comment}} -->
  <key>ProgramArguments</key>
  <array>{{range .Args}}
    <string>{{.}}</string>{{end}}
  </array>{{if .AsService}}
  <key>UserName</key><string>paddock</string>
  <key>GroupName</key><string>staff</string>
  <key>InitGroups</key><true/>
  <!-- A security session of its own, where the login keychain Virtualization.framework
       needs can be unlocked without anyone logging in. -->
  <key>SessionCreate</key><true/>
  <key>WorkingDirectory</key><string>/Users/paddock</string>
  <key>EnvironmentVariables</key>
  <dict>
    <key>HOME</key><string>/Users/paddock</string>
    <key>PATH</key><string>/opt/paddock/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
  </dict>
  <key>ProcessType</key><string>{{if .Interactive}}Interactive{{else}}Standard{{end}}</string>{{end}}{{if .AtLoad}}
  <key>RunAtLoad</key><true/>{{end}}{{if .KeepAlive}}
  <key>KeepAlive</key><true/>
  <key>ThrottleInterval</key><integer>30</integer>{{end}}{{if .ExitTimeOut}}
  <key>ExitTimeOut</key><integer>{{.ExitTimeOut}}</integer>{{end}}{{if .Weekly}}
  <key>StartCalendarInterval</key>
  <dict>
    <key>Weekday</key><integer>0</integer>
    <key>Hour</key><integer>4</integer>
    <key>Minute</key><integer>17</integer>
  </dict>{{end}}{{if .LowPriority}}
  <key>LowPriorityIO</key><true/>
  <key>Nice</key><integer>15</integer>{{end}}
  <key>StandardOutPath</key><string>{{.Log}}</string>
  <key>StandardErrorPath</key><string>{{.Log}}</string>
</dict>
</plist>
`))

func (d daemon) Label() string { return labelPrefix + d.Name }
func (d daemon) Path() string  { return "/Library/LaunchDaemons/" + d.Label() + ".plist" }

func (d daemon) render() []byte {
	var b bytes.Buffer
	_ = plistTmpl.Execute(&b, struct {
		daemon
		Label string
	}{d, d.Label()})
	return b.Bytes()
}

// disabled reports whether launchd keeps the system daemon label switched off.
func disabled(label string) bool {
	out, _ := exec.Command("/bin/launchctl", "print-disabled", "system").Output()
	return bytes.Contains(out, []byte(`"`+label+`" => disabled`))
}

// switchedOff is the services whose owner switched them off on this Mac.
func switchedOff() (off []daemon) {
	for _, d := range daemons {
		if disabled(d.Label()) {
			off = append(off, d)
		}
	}
	return off
}

func running(label string) bool {
	out, _ := exec.Command("/bin/launchctl", "print", "system/"+label).Output()
	return bytes.Contains(out, []byte("state = running"))
}

// installDaemon (re)loads a daemon whose definition or program changed. A running
// maintain is never interrupted: it is downloading or building images, and picks up
// a new program on its next run.
func installDaemon(d daemon, binChanged bool) error {
	want := d.render()
	have, _ := os.ReadFile(d.Path())
	loaded := exec.Command("/bin/launchctl", "print", "system/"+d.Label()).Run() == nil
	if bytes.Equal(want, have) && loaded && (!binChanged || d.Name == "pf") {
		return nil
	}
	if d.Name == "maintain" && loaded && running(d.Label()) {
		return nil
	}
	return d.load(want, false)
}

// load starts d as plist defines it, in place of the one that runs. keepRunning: a maintain
// at work goes on, and the next one is by the new definition.
func (d daemon) load(plist []byte, keepRunning bool) error {
	if keepRunning && d.Name == "maintain" && running(d.Label()) {
		return os.WriteFile(d.Path(), plist, 0o644)
	}
	// Switched off on this Mac by its owner (`launchctl disable`): launchd would refuse to load
	// it, so the new definition is put in place for when it is switched on again, and left off.
	if disabled(d.Label()) {
		return os.WriteFile(d.Path(), plist, 0o644)
	}
	_ = exec.Command("/bin/launchctl", "bootout", "system/"+d.Label()).Run()
	// bootout returns before the job is gone: launchd gives it up to its ExitTimeOut (a
	// few seconds unless set) to stop, and bootstrapping before then fails with "5:
	// Input/output error". A controller with jobs to clean up can take that long.
	for end := time.Now().Add(time.Duration(cmp.Or(d.ExitTimeOut, 20)+5) * time.Second); time.Now().Before(end) &&
		exec.Command("/bin/launchctl", "print", "system/"+d.Label()).Run() == nil; {
		time.Sleep(200 * time.Millisecond)
	}
	if err := os.WriteFile(d.Path(), plist, 0o644); err != nil {
		return err
	}
	if out, err := exec.Command("/bin/launchctl", "bootstrap", "system", d.Path()).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl bootstrap: %s", bytes.TrimSpace(out))
	}
	return nil
}

const newsyslogConf = `# Rotation for Paddock's service logs (launchd never rotates them).
# logfile                          owner:group     mode count size(KB) when flags
/Users/paddock/logs/controller.log paddock:staff   644  7     10240    *    J
/Users/paddock/logs/maintain.log   paddock:staff   644  4     10240    *    J
`

// pinSigners puts the keys this Paddock carries (assets/allowed_signers) in signersPath
// when none are there, root-owned and read-only to everyone else, and keeps them as they
// are when they are: an update never changes them, and an uninstall removes them, so new
// keys reach a Mac when Paddock is installed again. Refuses a placeholder, a line that is
// not a key, and a file with no key, before anything changes.
func pinSigners() error {
	b, _ := assets.ReadFile("assets/allowed_signers")
	if err := checkSigners(b); err != nil {
		return err
	}
	if err := os.MkdirAll(prefix, 0o755); err != nil {
		return err
	}
	// What an update trusts is root's alone: the folder and the file, wherever they came from.
	for p, mode := range map[string]os.FileMode{prefix: 0o755, signersPath: 0o644} {
		if !fileExists(p) {
			continue
		}
		if err := os.Chown(p, 0, 0); err != nil {
			return err
		}
		if err := os.Chmod(p, mode); err != nil {
			return err
		}
	}
	if fileExists(signersPath) {
		return nil
	}
	return writeFile(signersPath, b, 0o644)
}

// checkSigners refuses an allowed signers file that holds its placeholder, a line that is
// not a key, or no key.
func checkSigners(b []byte) error {
	if bytes.Contains(b, []byte("PLACEHOLDER")) {
		return errors.New("assets/allowed_signers holds a placeholder, not the keys updates are signed by: nothing installed")
	}
	keys := 0
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !signerLine.MatchString(line) {
			return errors.New("assets/allowed_signers has a line that is not a key: nothing installed")
		}
		keys++
	}
	if keys == 0 {
		return errors.New("assets/allowed_signers has no key: nothing installed")
	}
	return nil
}

// signerLine is a line of an allowed signers file: who, then a public key.
var signerLine = regexp.MustCompile(`^\S+\s+(?:\S+\s+)?(?:ssh-ed25519|ssh-rsa|ecdsa-sha2-nistp\d+|sk-\S+) AAAA\S+`)

// ------------------------------------------------------------------ uninstall

// uninstall removes Paddock from this Mac: its scale sets on GitHub first (so no
// workflow waits on this Mac forever), then the services, VMs, firewall rules and
// programs; with all, also the paddock user and everything it holds (images, keys).
func uninstall(ctx context.Context, all bool) error {
	if os.Geteuid() != 0 {
		return errors.New("uninstall needs root: run `paddock uninstall`")
	}
	for i := len(daemons) - 1; i >= 0; i-- {
		d := daemons[i]
		_ = exec.Command("/bin/launchctl", "bootout", "system/"+d.Label()).Run()
		_ = os.Remove(d.Path())
	}
	// A job's process outlives the controller, unless that ended it as it stopped.
	jobs := []string{"-u", serviceUser, "-f", prefix + "/bin/paddock job "}
	_ = exec.Command("/usr/bin/pkill", append([]string{"-TERM"}, jobs...)...).Run()
	for end := time.Now().Add(jobStop); time.Now().Before(end) && exec.Command("/usr/bin/pgrep", jobs...).Run() == nil; {
		time.Sleep(time.Second)
	}
	_ = exec.Command("/usr/bin/pkill", append([]string{"-KILL"}, jobs...)...).Run()
	asService := func(args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "/usr/bin/sudo", append([]string{"-u", serviceUser, "-H"}, args...)...)
	}
	if fileExists(prefix + "/bin/paddock") {
		_ = asService(prefix+"/bin/paddock", "teardown").Run()
	}
	if out, err := asService(prefix+"/bin/tart", "list", "--source", "local", "--quiet").Output(); err == nil {
		for _, vm := range strings.Fields(string(out)) {
			if strings.HasPrefix(vm, "paddock-") {
				_ = asService(prefix+"/bin/tart", "stop", vm).Run()
				_ = asService(prefix+"/bin/tart", "delete", vm).Run()
			}
		}
	}
	_ = exec.Command("/usr/bin/pkill", "-KILL", "-u", serviceUser, "-x", "gvproxy").Run() // their VMs are gone
	_ = exec.Command("/sbin/pfctl", "-a", pfAnchor, "-F", "all").Run()
	for _, p := range []string{prefix, previousPrefix, "/usr/local/bin/paddock", "/etc/newsyslog.d/paddock.conf", "/var/log/paddock-pf.log"} {
		_ = os.RemoveAll(p)
	}
	if all {
		if out, err := exec.Command("/usr/sbin/sysadminctl", "-deleteUser", serviceUser).CombinedOutput(); err != nil {
			return fmt.Errorf("deleting the %s user: %s", serviceUser, out)
		}
		_ = os.RemoveAll(serviceHome)
	}
	return nil
}
