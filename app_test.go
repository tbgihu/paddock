package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ------------------------------------------------------------------ the GitHub App's credentials

// A new App is stored whole or not at all: never one App's ID with another's key.
func TestStoreApp(t *testing.T) {
	dir := t.TempDir()
	secrets := filepath.Join(dir, "secrets")
	os.Mkdir(secrets, 0o700)
	defer func(p string) { configPath = p }(configPath)
	configPath = filepath.Join(dir, "config.json")
	old := `{"owner":"me","app_id":"1","host":"laptop","idle_timeout":"3m","exclude_repos":["x"],"platforms":{"windows":null}}`
	os.WriteFile(configPath, []byte(old), 0o644)
	os.WriteFile(filepath.Join(secrets, "app.pem"), []byte("the old App's key"), 0o600)
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	newKey := filepath.Join(dir, "new.pem")
	uid, gid := os.Getuid(), os.Getgid()
	o := installOpts{AppID: "2", Owner: "me", KeyFile: newKey}
	unchanged := func(what, want string) {
		t.Helper()
		if b, _ := os.ReadFile(configPath); string(b) != want {
			t.Errorf("%s: config.json changed: %s", what, b)
		}
		if b, _ := os.ReadFile(filepath.Join(secrets, "app.pem")); string(b) != "the old App's key" {
			t.Errorf("%s: the old key is gone", what)
		}
		if storedAppID(configPath) == "2" {
			t.Errorf("%s: config.json names the new App", what)
		}
	}

	os.WriteFile(newKey, []byte("not a key"), 0o600)
	if err := storeApp(o, secrets, uid, gid); err == nil {
		t.Error("a key that isn't one must be refused")
	}
	unchanged("bad key", old)

	os.WriteFile(newKey, pemBytes, 0o600)
	broken := `{"owner":"me","app_id":"1","no_such_key":1}`
	os.WriteFile(configPath, []byte(broken), 0o644)
	if err := storeApp(o, secrets, uid, gid); err == nil || !strings.Contains(err.Error(), configPath+":") ||
		strings.Contains(err.Error(), ".new") {
		t.Errorf("a config that wouldn't load must be refused, naming config.json: %v", err)
	}
	unchanged("config that doesn't load", broken)

	if err := storeApp(installOpts{AppID: "../x", Owner: "me", KeyFile: newKey}, secrets, uid, gid); err == nil {
		t.Error("an App ID that is a path must be refused")
	}

	os.WriteFile(configPath, []byte(old), 0o644)
	if err := storeApp(o, secrets, uid, gid); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(configPath)
	m, err := decodeObject(b)
	if err != nil || m["app_id"] != "2" || m["owner"] != "me" || m["app_key"] != "~/secrets/app-2.pem" ||
		m["host"] != "laptop" || m["idle_timeout"] != "3m" || len(m["exclude_repos"].([]any)) != 1 ||
		m["platforms"].(map[string]any)["windows"] != nil {
		t.Errorf("config.json: %s", b)
	}
	entries, _ := os.ReadDir(secrets)
	if len(entries) != 1 || entries[0].Name() != "app-2.pem" {
		t.Errorf("secrets hold %v, want only the new App's key", entries)
	}
	if k, _ := os.ReadFile(filepath.Join(secrets, "app-2.pem")); string(k) != string(pemBytes) {
		t.Error("the new App's key isn't in place")
	}
	if fileExists(newKey) || fileExists(configPath+".new") {
		t.Error("left behind: the handed key or the new config")
	}
	if c, err := loadConfig(configPath); err != nil || c.AppID != "2" || !strings.HasSuffix(c.AppKey, "/secrets/app-2.pem") {
		t.Errorf("the service's view: %v", err)
	}
}

// GitHub rejecting the App's own token is said in words, where setup and `paddock status`
// look, and is told from a clock that is off.
func TestAppRejected(t *testing.T) {
	h := newHarness(t, 1)
	h.c.gh.appID, h.c.cfg.AppID = "2", "2" // the fake GitHub knows App 1 only: 401, as for another App's key
	defer func(d time.Duration) { rejectedRetry = d }(rejectedRetry)
	rejectedRetry = time.Millisecond
	before := time.Now().Add(-time.Second)
	err := h.c.Run(context.Background())
	var rej *AppRejectedError
	if !errors.As(err, &rej) || rej.AppID != "2" || !strings.Contains(err.Error(), "private key") {
		t.Fatalf("Run: %v", err)
	}
	cfg := h.c.cfg
	if why, rejected := serviceProblem(cfg, before); !rejected || !strings.Contains(why, "GitHub rejects this Mac's App (ID 2") {
		t.Errorf("setup must see the rejection: %q %v", why, rejected)
	}
	other := *cfg
	other.AppID = "3" // a rejection of an App since replaced is no longer this Mac's
	if _, rejected := serviceProblem(&other, before); rejected {
		t.Error("a rejection of another App counts")
	}
	if status(cfg) == 0 {
		t.Error("paddock status must report the rejection")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		io.WriteString(w, `{"message":"'Expiration time' claim ('exp') is too far in the future"}`)
	}))
	defer srv.Close()
	g := &GitHub{appID: "1", owner: "me", key: h.c.gh.key, apiURL: srv.URL, http: srv.Client(), etags: map[string]etagEntry{}}
	if _, err := g.InstallationID(context.Background()); errors.As(err, &rej) || !strings.Contains(err.Error(), "date and time") {
		t.Errorf("a clock that is off isn't a rejected App: %v", err)
	}
}

// Setup says the Mac is ready only once the service reported, since the install, that it
// runs connected to GitHub.
func TestServiceProblem(t *testing.T) {
	cfg := defaultConfig()
	cfg.AppID, cfg.StateDir = "1", t.TempDir()
	installed := time.Now()
	write := func(st Status) {
		b, _ := json.Marshal(st)
		os.WriteFile(filepath.Join(cfg.StateDir, "status.json"), b, 0o644)
	}
	if p, rejected := serviceProblem(cfg, installed); p == "" || rejected {
		t.Error("no status: not running")
	}
	write(Status{Updated: installed.Add(-time.Minute)})
	if p, _ := serviceProblem(cfg, installed); p == "" {
		t.Error("a status from before the install: not running")
	}
	write(Status{Updated: installed.Add(time.Second)})
	if p, _ := serviceProblem(cfg, installed); p != "" {
		t.Errorf("reported since: running, %q", p)
	}
	write(Status{Updated: installed.Add(-time.Hour), AppID: "1", AppRejected: "GitHub rejects this Mac's App"})
	if _, rejected := serviceProblem(cfg, time.Time{}); !rejected {
		t.Error("before installing, an earlier rejection of this App counts")
	}
	if p, rejected := serviceProblem(cfg, installed); rejected || p == "" {
		t.Error("after installing, only a rejection since counts; meanwhile it isn't running")
	}
}

// The repair makes the new App where the old one was, and says which to delete, where.
func TestReplacingApps(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/users/acme":
			io.WriteString(w, `{"login":"acme","type":"Organization"}`)
		case "/users/me":
			io.WriteString(w, `{"login":"me","type":"User"}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	if org, err := accountIsOrg(ctx, srv.URL, "acme"); err != nil || !org {
		t.Errorf("acme: %v %v", org, err)
	}
	if org, err := accountIsOrg(ctx, srv.URL, "me"); err != nil || org {
		t.Errorf("me: %v %v", org, err)
	}
	if _, err := accountIsOrg(ctx, srv.URL, "gone"); err == nil {
		t.Error("an unknown account must be an error, not a user")
	}
	if appsURL("") != "https://github.com/settings/apps" || appsURL("acme") != "https://github.com/organizations/acme/settings/apps" {
		t.Error("apps pages")
	}
	note := strings.Join(oldAppsNote(appsURL(""), "laptop", "paddock-laptop-ab42bf"), "\n")
	for _, want := range []string{"https://github.com/settings/apps", "paddock-laptop-", "other than paddock-laptop-ab42bf", "Delete GitHub App"} {
		if !strings.Contains(note, want) {
			t.Errorf("note lacks %q:\n%s", want, note)
		}
	}
}
