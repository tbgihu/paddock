package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// hub is a fake GitHub for `paddock update`: the API's commit and compare answers and the
// source archives, read from a real git repository whose commits a test signs with
// throwaway keys. tamper, when set, changes an archive before it is served.
type hub struct {
	t      *testing.T
	repo   string
	keys   string
	env    []string
	tamper func([]byte) []byte
}

func newHub(t *testing.T) *hub {
	dir := t.TempDir()
	h := &hub{t: t, repo: filepath.Join(dir, "repo"), keys: dir, env: append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=t@e.st", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=t@e.st")}
	for _, k := range []string{"release", "recovery", "stranger"} {
		cmd := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "", "-f", filepath.Join(dir, k))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v: %s", err, out)
		}
	}
	h.git("init", "-q", "-b", "main", h.repo)
	return h
}

func (h *hub) git(args ...string) string {
	h.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", filepath.Dir(h.repo)}, args...)...)
	if len(args) == 0 || args[0] != "init" {
		cmd = exec.Command("git", append([]string{"-C", h.repo}, args...)...)
	}
	cmd.Env = h.env
	out, err := cmd.Output()
	if err != nil {
		h.t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// signer is the allowed signers line of key k.
func (h *hub) signer(k string) string {
	pub, err := os.ReadFile(filepath.Join(h.keys, k+".pub"))
	if err != nil {
		h.t.Fatal(err)
	}
	return k + " " + strings.TrimSpace(string(pub)) + "\n"
}

// pin writes the allowed signers file an install pins: the release and recovery keys.
func (h *hub) pin() string {
	p := filepath.Join(h.keys, "pinned")
	if err := os.WriteFile(p, []byte(h.signer("release")+h.signer("recovery")), 0o644); err != nil {
		h.t.Fatal(err)
	}
	return p
}

// commit commits files on main, signed by key k, or unsigned when k is "": its SHA.
func (h *hub) commit(k string, files map[string]string) string {
	for name, content := range files {
		p := filepath.Join(h.repo, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			h.t.Fatal(err)
		}
	}
	h.git("add", "-A")
	sign := []string{"commit", "-q", "--allow-empty", "--no-gpg-sign", "-m", "change"}
	if k != "" {
		sign = []string{"-c", "gpg.format=ssh", "-c", "user.signingkey=" + filepath.Join(h.keys, k),
			"commit", "-q", "--allow-empty", "-S", "-m", "change"}
	}
	h.git(sign...)
	return h.git("rev-parse", "HEAD")
}

// described is commit sha as GitHub's API describes it: the signed text, the commit less
// its signature, and the signature.
func (h *hub) described(sha string) map[string]any {
	raw := h.git("cat-file", "commit", sha) + "\n"
	var text, sig strings.Builder
	inSig := false
	head, body, _ := strings.Cut(raw, "\n\n")
	for _, line := range strings.Split(head, "\n") {
		switch {
		case strings.HasPrefix(line, "gpgsig "):
			inSig = true
			sig.WriteString(strings.TrimPrefix(line, "gpgsig ") + "\n")
		case inSig && strings.HasPrefix(line, " "):
			sig.WriteString(line[1:] + "\n")
		default:
			inSig = false
			text.WriteString(line + "\n")
		}
	}
	text.WriteString("\n" + body)
	v := map[string]any{"verified": false, "signature": nil, "payload": nil}
	if sig.Len() > 0 {
		v["signature"], v["payload"] = sig.String(), text.String()
	}
	return map[string]any{"sha": sha, "commit": map[string]any{"verification": v}}
}

func (h *hub) serve(w http.ResponseWriter, r *http.Request) {
	api := "/repos/" + paddockRepo + "/"
	switch {
	case r.URL.Path == api+"commits/main":
		_ = json.NewEncoder(w).Encode(map[string]any{"sha": h.git("rev-parse", "main")})
	case strings.HasPrefix(r.URL.Path, api+"compare/"):
		old, new, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, api+"compare/"), "...")
		status := "diverged"
		if exec.Command("git", "-C", h.repo, "merge-base", "--is-ancestor", old, new).Run() == nil {
			status = "ahead"
		}
		var commits []any
		for _, sha := range strings.Fields(h.git("rev-list", "--reverse", old+".."+new)) {
			commits = append(commits, h.described(sha))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": status, "total_commits": len(commits), "commits": commits})
	case strings.HasPrefix(r.URL.Path, "/"+paddockRepo+"/tar.gz/"):
		sha := strings.TrimPrefix(r.URL.Path, "/"+paddockRepo+"/tar.gz/")
		cmd := exec.Command("git", "-C", h.repo, "archive", "--format=tar.gz", "--prefix=paddock-"+sha+"/", sha)
		cmd.Env = h.env
		b, err := cmd.Output()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if h.tamper != nil {
			b = h.tamper(b)
		}
		_, _ = w.Write(b)
	default:
		http.NotFound(w, r)
	}
}

// update runs what `paddock update` checks, from installed to main, against the pinned
// keys: the error, and the folder the source was unpacked in.
func (h *hub) update(installed, pinned string) (string, error) {
	srv := httptest.NewServer(http.HandlerFunc(h.serve))
	defer srv.Close()
	src := source{api: srv.URL, archives: srv.URL, signers: pinned}
	newest, err := src.newest(context.Background())
	if err != nil {
		return "", err
	}
	dir := h.t.TempDir()
	tree, err := src.verify(context.Background(), installed, newest)
	if err == nil {
		err = src.download(context.Background(), newest, tree, dir)
	}
	return dir, err
}

func base(h *hub) string {
	return h.commit("release", map[string]string{"install.sh": "#!/bin/bash\n", "assets/allowed_signers": h.signer("release") + h.signer("recovery")})
}

func TestUpdateTakesCommitsSignedByEitherPinnedKey(t *testing.T) {
	for _, k := range []string{"release", "recovery"} {
		t.Run(k, func(t *testing.T) {
			h := newHub(t)
			installed := base(h)
			h.commit("release", map[string]string{"main.go": "package main\n"})
			h.commit(k, map[string]string{"run/tool.sh": "#!/bin/sh\n", "README.md": "# Paddock\n"})
			dir, err := h.update(installed, h.pin())
			if err != nil {
				t.Fatalf("refused: %v", err)
			}
			if b, _ := os.ReadFile(filepath.Join(dir, "run/tool.sh")); string(b) != "#!/bin/sh\n" {
				t.Fatalf("the source was not unpacked: %q", b)
			}
		})
	}
}

func refused(t *testing.T, err error, why string) {
	t.Helper()
	var u untrusted
	if !errors.As(err, &u) || !strings.HasPrefix(err.Error(), "Update not installed: "+why) {
		t.Fatalf("want %q, got %v", "Update not installed: "+why, err)
	}
}

func TestUpdateRefusesUnsignedAndUnknownSigners(t *testing.T) {
	for name, signers := range map[string][]string{
		"unsigned":                  {""},
		"an unknown key":            {"stranger"},
		"one unsigned among signed": {"release", "", "release"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHub(t)
			installed := base(h)
			for i, k := range signers {
				h.commit(k, map[string]string{fmt.Sprintf("f%d", i): "x"})
			}
			_, err := h.update(installed, h.pin())
			refused(t, err, "not signed by a trusted key.")
		})
	}
}

func TestUpdateRefusesHistoryThatDoesNotFollowTheInstalledCommit(t *testing.T) {
	h := newHub(t)
	base(h)
	installed := h.commit("release", map[string]string{"a": "1"})
	h.git("reset", "-q", "--hard", "HEAD~1")
	h.commit("release", map[string]string{"a": "2"}) // signed, but beside the installed commit

	_, err := h.update(installed, h.pin())
	refused(t, err, "its history does not follow this one (not a fast-forward).")
}

func TestUpdateRefusesACommitThatTrustsItsOwnKey(t *testing.T) {
	h := newHub(t)
	installed := base(h)
	pinned := h.pin()
	before, _ := os.ReadFile(pinned)
	keys := h.signer("release") + h.signer("recovery") + h.signer("stranger")
	h.commit("stranger", map[string]string{"assets/allowed_signers": keys})

	_, err := h.update(installed, pinned)
	refused(t, err, "not signed by a trusted key.")
	if after, _ := os.ReadFile(pinned); !bytes.Equal(before, after) {
		t.Fatal("the pinned keys changed")
	}
}

func TestUpdateRefusesASourceThatIsNotTheSignedCommit(t *testing.T) {
	h := newHub(t)
	installed := base(h)
	h.commit("release", map[string]string{"main.go": "package main\n"})
	h.tamper = func(b []byte) []byte {
		other := exec.Command("git", "-C", h.repo, "archive", "--format=tar.gz", "--prefix=paddock-x/", installed)
		out, _ := other.Output()
		return out
	}

	_, err := h.update(installed, h.pin())
	refused(t, err, "not signed by a trusted key.")
}

func TestUpdateRefusesASignatureMovedToAnotherCommit(t *testing.T) {
	h := newHub(t)
	base(h)
	signed := h.commit("release", map[string]string{"a": "1"})
	c := h.described(signed)
	v := c["commit"].(map[string]any)["verification"].(map[string]any)
	payload := strings.Replace(v["payload"].(string), "change", "changed", 1)
	sig := v["signature"].(string)
	src := source{signers: h.pin()}
	var g ghCommit
	g.SHA, g.Commit.Verification.Payload, g.Commit.Verification.Signature = signed, &payload, &sig

	_, err := src.checkCommit(g)
	refused(t, err, "not signed by a trusted key.")
}

func TestUpdateRefusesWithoutPinnedKeys(t *testing.T) {
	h := newHub(t)
	installed := base(h)
	h.commit("release", map[string]string{"a": "1"})

	_, err := h.update(installed, filepath.Join(h.keys, "none"))
	refused(t, err, "no trusted keys are pinned on this Mac.")
}

func TestTreeHashIsGits(t *testing.T) {
	h := newHub(t)
	sha := h.commit("", map[string]string{"a/b/c.txt": "c\n", "a/b.go": "b\n", "a-b": "x", "z": ""})
	dir := t.TempDir()
	cmd := exec.Command("git", "-C", h.repo, "archive", "--format=tar.gz", "--prefix=p/", sha)
	b, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if err := unpack(bytes.NewReader(b), dir); err != nil {
		t.Fatal(err)
	}
	got, err := treeHash(dir)
	if err != nil {
		t.Fatal(err)
	}
	if want := h.git("rev-parse", sha+"^{tree}"); got != want {
		t.Fatalf("tree %s, git says %s", got, want)
	}
}

func TestCheckSignersRefusesAPlaceholderAndWhatIsNotAKey(t *testing.T) {
	h := newHub(t)
	for name, keys := range map[string]string{
		"a placeholder":            "# PLACEHOLDER\nrelease PLACEHOLDER-release-key\n",
		"no key":                   "# nothing yet\n\n",
		"a line that is not a key": h.signer("release") + "other not-a-key\n",
	} {
		if checkSigners([]byte(keys)) == nil {
			t.Errorf("%s was taken", name)
		}
	}
	if err := checkSigners([]byte("# keys\n" + h.signer("release") + h.signer("recovery"))); err != nil {
		t.Errorf("two keys refused: %v", err)
	}
}
