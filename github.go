package main

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const apiURL = "https://api.github.com"

// GitHub is a small REST client authenticated as the GitHub App installation.
// It is used for discovery, the per-job visibility check, the pool's variables and the
// GitHub fallback (fallback.go); everything about runners goes through the scale set API.
// Responses are cached by ETag, and GitHub does not count a 304 against the rate limit.
type GitHub struct {
	appID  string
	owner  string
	key    *rsa.PrivateKey
	http   *http.Client
	apiURL string

	mu             sync.Mutex
	installationID int64
	token          string
	tokenExpiry    time.Time
	etags          map[string]etagEntry
}

type etagEntry struct {
	etag string
	body []byte
}

type HTTPError struct {
	Status int
	Msg    string
}

func (e *HTTPError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Status, e.Msg) }

// AppRejectedError: GitHub refuses the App's own token (the JWT this Mac signs with the
// private key it holds): the key isn't that App's (another App's, or one deleted on
// GitHub), or the App is gone. Retrying never mends it; a new App does, and setup
// connects one.
type AppRejectedError struct{ AppID, Msg string }

func (e *AppRejectedError) Error() string {
	msg := e.Msg
	if msg == "" {
		msg = "HTTP 401"
	}
	return fmt.Sprintf("GitHub rejects this Mac's App (ID %s: %s): the private key Paddock holds isn't that App's, "+
		"or the App was deleted", e.AppID, msg)
}

func IsNotFound(err error) bool {
	var h *HTTPError
	return errors.As(err, &h) && h.Status == http.StatusNotFound
}

func NewGitHub(appID, owner, keyPath string) (*GitHub, error) {
	pem, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, err
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM(pem)
	if err != nil {
		return nil, fmt.Errorf("app key: %w", err)
	}
	return &GitHub{appID: appID, owner: owner, key: key, apiURL: apiURL,
		http: &http.Client{Timeout: 30 * time.Second}, etags: map[string]etagEntry{}}, nil
}

func (g *GitHub) appJWT() (string, error) {
	now := time.Now()
	return jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.RegisteredClaims{
		IssuedAt:  jwt.NewNumericDate(now.Add(-60 * time.Second)), // tolerate clock skew
		ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute)),
		Issuer:    g.appID,
	}).SignedString(g.key)
}

// InstallationID is the App's installation on the owner's account.
func (g *GitHub) InstallationID(ctx context.Context) (int64, error) {
	g.mu.Lock()
	id := g.installationID
	g.mu.Unlock()
	if id != 0 {
		return id, nil
	}
	tok, err := g.appJWT()
	if err != nil {
		return 0, err
	}
	var inst struct {
		ID int64 `json:"id"`
	}
	if err := g.do(ctx, "GET", "/users/"+g.owner+"/installation", "Bearer "+tok, false, &inst); err != nil {
		var h *HTTPError
		if errors.As(err, &h) && h.Status == http.StatusUnauthorized {
			if strings.Contains(h.Msg, "claim") { // 'iat' or 'exp': the time, not the key
				return 0, fmt.Errorf("GitHub refuses the App's token for its time (%s): check this Mac's date and time", h.Msg)
			}
			return 0, &AppRejectedError{AppID: g.appID, Msg: h.Msg}
		}
		return 0, fmt.Errorf("app installation on %s: %w", g.owner, err)
	}
	g.mu.Lock()
	g.installationID = inst.ID
	g.mu.Unlock()
	return inst.ID, nil
}

func (g *GitHub) installationToken(ctx context.Context) (string, error) {
	g.mu.Lock()
	if g.token != "" && time.Until(g.tokenExpiry) > 5*time.Minute {
		t := g.token
		g.mu.Unlock()
		return t, nil
	}
	g.mu.Unlock()
	id, err := g.InstallationID(ctx)
	if err != nil {
		return "", err
	}
	j, err := g.appJWT()
	if err != nil {
		return "", err
	}
	var t struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := g.do(ctx, "POST", "/app/installations/"+strconv.FormatInt(id, 10)+"/access_tokens", "Bearer "+j, false, &t); err != nil {
		return "", err
	}
	g.mu.Lock()
	g.token, g.tokenExpiry = t.Token, t.ExpiresAt
	g.mu.Unlock()
	return t.Token, nil
}

// Get fetches a REST path as the installation, conditionally when cached.
func (g *GitHub) Get(ctx context.Context, path string, out any) error {
	tok, err := g.installationToken(ctx)
	if err != nil {
		return authError(err)
	}
	return g.do(ctx, "GET", path, "Bearer "+tok, true, out)
}

// Send makes an uncached write request as the installation.
func (g *GitHub) Send(ctx context.Context, method, path string, body any) error {
	tok, err := g.installationToken(ctx)
	if err != nil {
		return authError(err)
	}
	return g.doBody(ctx, method, path, "Bearer "+tok, body)
}

func (g *GitHub) do(ctx context.Context, method, path, auth string, cache bool, out any) error {
	return g.request(ctx, method, path, auth, cache, nil, out)
}

func (g *GitHub) doBody(ctx context.Context, method, path, auth string, body any) error {
	return g.request(ctx, method, path, auth, false, body, nil)
}

func (g *GitHub) request(ctx context.Context, method, path, auth string, cache bool, payload, out any) error {
	var rd io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.apiURL+path, rd)
	if err != nil {
		return err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "paddock")
	req.Header.Set("Authorization", auth)
	g.mu.Lock()
	cached, haveCached := g.etags[path]
	g.mu.Unlock()
	if cache && haveCached {
		req.Header.Set("If-None-Match", cached.etag)
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	switch {
	case resp.StatusCode == http.StatusNotModified && haveCached:
		body = cached.body
	case resp.StatusCode >= 300:
		var m struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(body, &m)
		return &HTTPError{resp.StatusCode, m.Message}
	case cache && resp.Header.Get("ETag") != "":
		g.mu.Lock()
		g.etags[path] = etagEntry{resp.Header.Get("ETag"), body}
		g.mu.Unlock()
	}
	if out == nil || len(body) == 0 {
		return nil
	}
	return json.Unmarshal(body, out)
}

// authError keeps a failure to authenticate from passing for the requested
// resource's own status (a 404 from the token endpoint is not "no such variable").
func authError(err error) error { return fmt.Errorf("GitHub App authentication: %v", err) }

// Repo is the subset of a repository the controller decides on.
type Repo struct {
	Name       string `json:"name"`
	FullName   string `json:"full_name"`
	Private    bool   `json:"private"`
	Visibility string `json:"visibility"`
	Fork       bool   `json:"fork"`
	Archived   bool   `json:"archived"`
	Disabled   bool   `json:"disabled"`
	HTMLURL    string `json:"html_url"`
	PushedAt   string `json:"pushed_at"`
	Owner      struct {
		Login string `json:"login"`
	} `json:"owner"`
}

// Eligible: only the owner's own private, non-fork, live repositories may run on
// this machine. A public repository would let anyone's pull request run here.
func (r *Repo) Eligible(owner string) bool {
	return r.Private && (r.Visibility == "" || r.Visibility == "private") && !r.Fork &&
		!r.Archived && !r.Disabled && strings.EqualFold(r.Owner.Login, owner)
}

func (g *GitHub) Repos(ctx context.Context) ([]Repo, error) {
	var all []Repo
	for page := 1; ; page++ {
		var res struct {
			Repositories []Repo `json:"repositories"`
		}
		if err := g.Get(ctx, fmt.Sprintf("/installation/repositories?per_page=100&page=%d", page), &res); err != nil {
			return nil, err
		}
		all = append(all, res.Repositories...)
		if len(res.Repositories) < 100 {
			return all, nil
		}
	}
}

func (g *GitHub) Repo(ctx context.Context, fullName string) (*Repo, error) {
	var r Repo
	return &r, g.Get(ctx, "/repos/"+fullName, &r)
}

// variable is a repository's Actions variable.
type variable struct {
	Name      string    `json:"name"`
	Value     string    `json:"value"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Variables lists a repository's Actions variables, conditionally: unchanged, they
// cost no rate limit.
func (g *GitHub) Variables(ctx context.Context, repo string) ([]variable, error) {
	var all []variable
	for page := 1; ; page++ {
		var res struct {
			Variables []variable `json:"variables"`
		}
		if err := g.Get(ctx, fmt.Sprintf("/repos/%s/actions/variables?per_page=30&page=%d", repo, page), &res); err != nil {
			return nil, err
		}
		all = append(all, res.Variables...)
		if len(res.Variables) < 30 { // the endpoint's largest page
			return all, nil
		}
	}
}

func (g *GitHub) Variable(ctx context.Context, repo, name string) (*variable, error) {
	var v variable
	err := g.Get(ctx, "/repos/"+repo+"/actions/variables/"+name, &v)
	if IsNotFound(err) {
		return nil, nil
	}
	return &v, err
}

func (g *GitHub) SetVariable(ctx context.Context, repo, name, value string) error {
	body := map[string]string{"name": name, "value": value}
	err := g.Send(ctx, http.MethodPatch, "/repos/"+repo+"/actions/variables/"+name, body)
	if IsNotFound(err) {
		err = g.Send(ctx, http.MethodPost, "/repos/"+repo+"/actions/variables", body)
	}
	return err
}

func (g *GitHub) DeleteVariable(ctx context.Context, repo, name string) error {
	err := g.Send(ctx, http.MethodDelete, "/repos/"+repo+"/actions/variables/"+name, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

// Forget drops the cached responses of the paths that start with prefix, so the cache
// holds only what is still asked for (the jobs of a run no longer watched).
func (g *GitHub) Forget(prefix string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for p := range g.etags {
		if strings.HasPrefix(p, prefix) {
			delete(g.etags, p)
		}
	}
}

// WorkflowRun is the subset of a workflow run the GitHub fallback reads (fallback.go).
type WorkflowRun struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	HeadSHA    string    `json:"head_sha"`
	HTMLURL    string    `json:"html_url"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// Runs lists a repository's newest workflow runs, conditionally: an unchanged list costs
// no rate limit. The fallback looks only at runs active now or ended minutes ago.
func (g *GitHub) Runs(ctx context.Context, repo string) ([]WorkflowRun, error) {
	var res struct {
		Runs []WorkflowRun `json:"workflow_runs"`
	}
	return res.Runs, g.Get(ctx, "/repos/"+repo+"/actions/runs?per_page=50", &res)
}

// Job is the subset of a workflow job the fallback reads. RunnerID is 0 and Steps empty
// for a job that never got a runner.
type Job struct {
	ID         int64             `json:"id"`
	RunID      int64             `json:"run_id"`
	RunAttempt int               `json:"run_attempt"`
	Name       string            `json:"name"`
	Status     string            `json:"status"`
	Conclusion string            `json:"conclusion"`
	Labels     []string          `json:"labels"`
	RunnerID   int64             `json:"runner_id"`
	Steps      []json.RawMessage `json:"steps"`
	CreatedAt  time.Time         `json:"created_at"`
}

// runPath is the prefix of what is read of a run: also what to Forget once it is done.
func runPath(repo string, run int64) string {
	return fmt.Sprintf("/repos/%s/actions/runs/%d/", repo, run)
}

// Jobs lists the jobs of a run's latest attempt, conditionally.
func (g *GitHub) Jobs(ctx context.Context, repo string, run int64) ([]Job, error) {
	var all []Job
	for page := 1; ; page++ {
		var res struct {
			Jobs []Job `json:"jobs"`
		}
		if err := g.Get(ctx, fmt.Sprintf("%sjobs?filter=latest&per_page=100&page=%d", runPath(repo, run), page), &res); err != nil {
			return nil, err
		}
		all = append(all, res.Jobs...)
		if len(res.Jobs) < 100 {
			return all, nil
		}
	}
}

// Rejected reports whether a reviewer rejected a deployment of the run (its review
// history): such a job fails without a runner too, and is no refusal of GitHub's.
func (g *GitHub) Rejected(ctx context.Context, repo string, run int64) (bool, error) {
	var reviews []struct {
		State string `json:"state"`
	}
	err := g.Get(ctx, runPath(repo, run)+"approvals", &reviews)
	for _, r := range reviews {
		if r.State == "rejected" {
			return true, err
		}
	}
	return false, err
}

// RerunFailed re-runs a finished run's failed jobs and the jobs that depend on them, and
// RerunJob one job and those that depend on it (Actions: write). GitHub evaluates their
// runs-on again, with the variables as they are then.
func (g *GitHub) RerunFailed(ctx context.Context, repo string, run int64) error {
	return g.Send(ctx, http.MethodPost, runPath(repo, run)+"rerun-failed-jobs", map[string]any{})
}

func (g *GitHub) RerunJob(ctx context.Context, repo string, job int64) error {
	return g.Send(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/actions/jobs/%d/rerun", repo, job), map[string]any{})
}

// SetCommitStatus sets a commit's status for context (Commit statuses: write). GitHub
// takes at most 140 characters of description.
func (g *GitHub) SetCommitStatus(ctx context.Context, repo, sha, state, context, desc, url string) error {
	if r := []rune(desc); len(r) > 140 {
		desc = string(r[:139]) + "…"
	}
	return g.Send(ctx, http.MethodPost, "/repos/"+repo+"/statuses/"+sha,
		map[string]string{"state": state, "context": context, "description": desc, "target_url": url})
}

// CommitStatus reads a commit's combined status, conditionally, and returns the latest
// status of context, or nil when it has none.
func (g *GitHub) CommitStatus(ctx context.Context, repo, sha, context string) (*CommitStatus, error) {
	var res struct {
		Statuses []CommitStatus `json:"statuses"`
	}
	if err := g.Get(ctx, "/repos/"+repo+"/commits/"+sha+"/status?per_page=100", &res); err != nil {
		return nil, err
	}
	for _, s := range res.Statuses {
		if s.Context == context {
			return &s, nil
		}
	}
	return nil, nil
}

// CommitStatus is one context's latest status of a commit.
type CommitStatus struct {
	Context     string `json:"context"`
	State       string `json:"state"`
	Description string `json:"description"`
}

// Grants are the permissions the App asks for, and those its installation has accepted.
type Grants struct {
	App          map[string]string
	Installation map[string]string
	AppURL       string // the App's permission settings
	InstallURL   string // the installation's settings, where new permissions are accepted
}

// Grants reads both as the App itself (its JWT): GET /app and GET /app/installations/{id}.
func (g *GitHub) Grants(ctx context.Context) (*Grants, error) {
	id, err := g.InstallationID(ctx)
	if err != nil {
		return nil, err
	}
	tok, err := g.appJWT()
	if err != nil {
		return nil, err
	}
	var app struct {
		Slug        string            `json:"slug"`
		Permissions map[string]string `json:"permissions"`
		Owner       struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"owner"`
	}
	var inst struct {
		Permissions map[string]string `json:"permissions"`
		HTMLURL     string            `json:"html_url"`
	}
	if err := g.do(ctx, "GET", "/app", "Bearer "+tok, true, &app); err != nil {
		return nil, err
	}
	if err := g.do(ctx, "GET", "/app/installations/"+strconv.FormatInt(id, 10), "Bearer "+tok, true, &inst); err != nil {
		return nil, err
	}
	settings := "https://github.com/settings/apps/"
	if app.Owner.Type == "Organization" {
		settings = "https://github.com/organizations/" + app.Owner.Login + "/settings/apps/"
	}
	return &Grants{App: app.Permissions, Installation: inst.Permissions, AppURL: settings + app.Slug + "/permissions",
		InstallURL: inst.HTMLURL}, nil
}

// HasWorkflows reports whether the repository has active GitHub Actions workflows
// (Actions API, covered by the App's Actions permission).
func (g *GitHub) HasWorkflows(ctx context.Context, fullName string) (bool, error) {
	var res struct {
		Workflows []struct {
			Path  string `json:"path"`
			State string `json:"state"`
		} `json:"workflows"`
	}
	if err := g.Get(ctx, "/repos/"+fullName+"/actions/workflows?per_page=100", &res); err != nil {
		var h *HTTPError
		if errors.As(err, &h) && (h.Status == http.StatusNotFound || h.Status == http.StatusConflict) {
			return false, nil // Actions disabled, or an empty repository
		}
		return false, err
	}
	for _, w := range res.Workflows {
		// Dynamic entries (Dependabot, CodeQL default setup) are GitHub's own, not the repo's.
		if w.State == "active" && strings.HasPrefix(w.Path, ".github/workflows/") {
			return true, nil
		}
	}
	return false, nil
}
