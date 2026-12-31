package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// guardCases are events as GitHub sends them, cut to what the guard reads; the job's
// repository has the ID 1.
var guardCases = []struct {
	what, name, event string
	runs              bool
}{
	{"a push", "push", `{"repository":{"id":1}}`, true},
	{"a schedule", "schedule", `{"schedule":"0 4 * * *","repository":{"id":1}}`, true},
	{"a run by hand", "workflow_dispatch", `{"inputs":{"pull_request":"7"},"repository":{"id":1}}`, true},
	{"a pull request of a branch", "pull_request", `{"pull_request":{"head":{"repo":{"id":1,"full_name":"a/app"}}}}`, true},
	{"a fork's pull request", "pull_request", `{"pull_request":{"head":{"repo":{"id":2,"full_name":"evil/app"}}}}`, false},
	{"a fork's, with the base's secrets", "pull_request_target", `{"pull_request":{"head":{"repo":{"id":2,"full_name":"evil/app"}}}}`, false},
	{"a review of a fork's", "pull_request_review", `{"pull_request":{"head":{"repo":{"id":2,"full_name":"evil/app"}}}}`, false},
	{"a deleted fork's", "pull_request", `{"pull_request":{"head":{"repo":null}}}`, false},
	{"a pull request that is missing", "pull_request", `{"repository":{"id":1}}`, false},
	{"after a run here", "workflow_run", `{"workflow_run":{"head_repository":{"id":1,"full_name":"a/app"}}}`, true},
	{"after a fork's run", "workflow_run", `{"workflow_run":{"head_repository":{"id":2,"full_name":"evil/app"}}}`, false},
	{"a comment on a pull request", "issue_comment", `{"issue":{"pull_request":{"url":"x"}},"repository":{"id":1}}`, true},
	{"an event cut short", "push", `{"repository":`, false},
	{"an event that is nothing", "push", `null`, false},
	{"an empty event", "push", ``, false},
	{"no name", "", `{}`, false},
}

func TestJobHookRefusesForks(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		home, _ := os.UserHomeDir() // CI: the job's own runner
		found, _ := filepath.Glob(filepath.Join(home, "*runner*/externals/node[0-9][0-9]/bin/node"))
		if len(found) == 0 {
			t.Skip("no Node on this Mac")
		}
		node = found[0]
	}
	d := t.TempDir()
	bin := filepath.Join(d, "externals/node24/bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// Beside it, what a job must not be checked with: Alpine's Node can't run here.
	_ = os.MkdirAll(filepath.Join(d, "externals/node24_alpine/bin"), 0o755)
	if err := os.Symlink(node, filepath.Join(bin, "node")); err != nil {
		t.Fatal(err)
	}
	// The files as a guest writes them, from what the controller sends.
	input, _ := io.ReadAll(runnerInput("hook.sh", "JIT", "Paddock runs this\n$(touch x)"))
	write := exec.Command("/bin/bash", "-c", strings.Replace(strings.Replace(startRunnerScript, `cd "$HOME/paddock-runner"`, "cd "+d, 1),
		"exec ./run.sh", "echo", 1))
	write.Stdin = bytes.NewReader(input)
	if out, err := write.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "--jitconfig JIT" {
		t.Fatalf("%v %s", err, out)
	}
	event, summary := filepath.Join(d, "event.json"), filepath.Join(d, "summary.md")
	for _, c := range guardCases {
		_ = os.WriteFile(event, []byte(c.event), 0o644)
		_ = os.Remove(summary)
		hook := exec.Command("/bin/bash", "-e", filepath.Join(d, "paddock-hook.sh"))
		hook.Env = []string{"PATH=/usr/bin:/bin", "GITHUB_EVENT_PATH=" + event, "GITHUB_EVENT_NAME=" + c.name,
			"GITHUB_REPOSITORY_ID=1", "GITHUB_STEP_SUMMARY=" + summary}
		out, err := hook.CombinedOutput()
		s, _ := os.ReadFile(summary)
		if (err == nil) != c.runs {
			t.Errorf("%s: runs %v, want %v: %s", c.what, err == nil, c.runs, out)
		}
		if refused := strings.Contains(string(out), "::error title=Paddock::Paddock refused this job"); refused == c.runs ||
			strings.Contains(string(s), "Paddock runs this") != c.runs {
			t.Errorf("%s: log %q, summary %q", c.what, out, s)
		}
	}
	// Neither an event file nor a Node: refused.
	for _, take := range []string{event, filepath.Join(bin, "node")} {
		_ = os.WriteFile(event, []byte(guardCases[0].event), 0o644)
		_ = os.Remove(take)
		hook := exec.Command("/bin/bash", "-e", filepath.Join(d, "paddock-hook.sh"))
		hook.Env = []string{"PATH=/usr/bin:/bin", "GITHUB_EVENT_PATH=" + event, "GITHUB_EVENT_NAME=push", "GITHUB_REPOSITORY_ID=1"}
		if out, err := hook.CombinedOutput(); err == nil {
			t.Errorf("without %s the job runs: %s", filepath.Base(take), out)
		}
	}
}

func TestRunnerPackageHasNode(t *testing.T) {
	d := t.TempDir()
	for name, want := range map[string]bool{"externals/node24/bin/node": true, "externals/node24_alpine/bin/node": false, "bin/node": false} {
		src := filepath.Join(d, strings.ReplaceAll(name, "/", "-"))
		_ = os.MkdirAll(filepath.Join(src, filepath.Dir(name)), 0o755)
		_ = os.WriteFile(filepath.Join(src, name), nil, 0o755)
		pkg := src + ".tar.gz"
		if out, err := exec.Command("/usr/bin/tar", "-czf", pkg, "-C", src, ".").CombinedOutput(); err != nil {
			t.Fatal(string(out))
		}
		if err := hasNode(pkg); (err == nil) != want {
			t.Errorf("%s: %v", name, err)
		}
	}
}
