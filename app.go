package main

// Creating this Mac's GitHub App, through GitHub's manifest flow: a page on
// 127.0.0.1 hands GitHub the App's description; the owner clicks "Create GitHub App"
// and then "Install"; GitHub sends the browser back here, with a one-time code that
// buys the App's ID and private key. The key never passes through anything but this
// process and GitHub, and is never shown.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

type AppCreds struct {
	ID    string // the App's ID
	Slug  string
	Owner string // the account it belongs to, whose private repositories it serves
	Key   string // PEM
}

// appName: App names are unique across all of GitHub (at most 34 characters), and the
// signed-in account isn't known before the App exists, so the Mac's name gets a random
// suffix.
func appName(host, suffix string) string {
	if len(host) > 19 { // "paddock-" + 19 + "-" + 6 = 34
		host = strings.TrimRight(host[:19], "-")
	}
	return "paddock-" + host + "-" + suffix
}

// createApp runs the manifest flow and returns once the App is created and installed.
// org, if given, creates the App for that organization instead of the signed-in user.
func createApp(ctx context.Context, host, org string, waiting func(url string)) (*AppCreds, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer ln.Close()
	base := "http://" + ln.Addr().String()
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	state := hex.EncodeToString(b)

	manifest, _ := json.Marshal(map[string]any{
		"name":         appName(host, state[:6]),
		"url":          "https://github.com/tbgihu/paddock",
		"description":  "Paddock on " + host + ": runs this account's private GitHub Actions jobs in throwaway VMs.",
		"public":       false,
		"redirect_url": base + "/created",
		"setup_url":    base + "/installed",
		// No webhooks: the Mac holds an outbound long poll, so nothing has to reach it.
		"hook_attributes": map[string]any{"url": "https://github.com/tbgihu/paddock", "active": false},
		"default_permissions": map[string]string{
			"administration":    "write", // register and remove runner scale sets
			"actions":           "write", // which repositories have workflows; rerun jobs GitHub refused
			"actions_variables": "write", // the pool's shared state, and where each platform's jobs go
			"statuses":          "write", // say on a commit why its jobs wait, or where they went
			"metadata":          "read",
		},
		"default_events": []string{},
	})
	target := "https://github.com/settings/apps/new?state=" + state
	if org != "" {
		target = "https://github.com/organizations/" + org + "/settings/apps/new?state=" + state
	}

	type result struct {
		creds *AppCreds
		err   error
	}
	done := make(chan result, 1)
	var creds *AppCreds
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		page(w, "Connect Paddock to GitHub", `<p>Next, GitHub asks you to create Paddock's App for this Mac. Click
<b>Create GitHub App</b> there, then <b>Install</b>.</p>
<form id=f action="`+html.EscapeString(target)+`" method=post>
<input type=hidden name=manifest value="`+html.EscapeString(string(manifest))+`">
<button>Continue to GitHub</button></form>
<script>document.getElementById('f').submit()</script>`)
	})
	mux.HandleFunc("/created", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("state") != state || q.Get("code") == "" {
			http.Error(w, "This link isn't from this setup.", http.StatusBadRequest)
			return
		}
		c, err := convertManifest(r.Context(), q.Get("code"))
		if err != nil {
			page(w, "Something went wrong", "<p>"+html.EscapeString(err.Error())+"</p><p>Run the setup again.</p>")
			done <- result{err: err}
			return
		}
		creds = c
		http.Redirect(w, r, "https://github.com/apps/"+c.Slug+"/installations/new", http.StatusFound)
	})
	mux.HandleFunc("/installed", func(w http.ResponseWriter, r *http.Request) {
		if creds == nil || r.URL.Query().Get("installation_id") == "" {
			http.Error(w, "This link isn't from this setup.", http.StatusBadRequest)
			return
		}
		page(w, "Paddock is connected", `<p>You can close this tab and go back to Terminal.</p>`)
		select {
		case done <- result{creds: creds}:
		default:
		}
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	_ = exec.Command("/usr/bin/open", base+"/").Run()
	waiting(base + "/")
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-done:
		time.Sleep(500 * time.Millisecond) // let the last page reach the browser
		return r.creds, r.err
	}
}

func convertManifest(ctx context.Context, code string) (*AppCreds, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, apiURL+"/app-manifests/"+code+"/conversions", nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "paddock")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var app struct {
		ID    int64  `json:"id"`
		Slug  string `json:"slug"`
		PEM   string `json:"pem"`
		Owner struct {
			Login string `json:"login"`
		} `json:"owner"`
		Message string `json:"message"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&app); err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusCreated || app.PEM == "" {
		return nil, fmt.Errorf("GitHub did not create the App: %s %s", resp.Status, app.Message)
	}
	if app.Owner.Login == "" {
		return nil, errors.New("GitHub did not say whose App this is")
	}
	return &AppCreds{ID: strconv.FormatInt(app.ID, 10), Slug: app.Slug, Owner: app.Owner.Login, Key: app.PEM}, nil
}

// accountIsOrg says whether a GitHub account is an organization (GET /users/{login}, which
// needs no sign-in): an App for an organization is created in its settings.
func accountIsOrg(ctx context.Context, base, login string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/users/"+url.PathEscape(login), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "paddock")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	var a struct {
		Type string `json:"type"`
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("GitHub account %s: %s", login, resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
		return false, err
	}
	return a.Type == "Organization", nil
}

func page(w http.ResponseWriter, title, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, `<!doctype html><meta charset=utf-8><meta name=viewport content="width=device-width">
<title>%s</title><style>body{font:17px/1.5 -apple-system,system-ui;max-width:34em;margin:5em auto;padding:0 1em;color:#222}
@media(prefers-color-scheme:dark){body{background:#1c1c1e;color:#eee}}button{font:inherit;padding:.5em 1.2em}</style>
<h1>%s</h1>%s`, html.EscapeString(title), html.EscapeString(title), body)
}
