package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kapten-io/cli/internal/contextstore"
	"github.com/kapten-io/cli/internal/credentialstore"
)

const waitRunPath = "/project/p/environment/e/application/a"

// fakeRuns answers the deploy of application a with run r, then each read
// of r with the next status of statuses (the last one repeats).
type fakeRuns struct {
	mu       sync.Mutex
	statuses []string
	reads    int
	deploys  int
	logs     int
}

func (f *fakeRuns) run(status string) map[string]any {
	return map[string]any{"id": "r", "project_id": "p", "environment_id": "e", "component_id": "a", "component_kind": "APPLICATION",
		"component_name": "web", "action": "DEPLOY", "trigger": "MANUAL", "status": status, "message": "exit status 1"}
}

func (f *fakeRuns) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == waitRunPath+"/deploy":
		f.deploys++
		_ = json.NewEncoder(w).Encode(f.run("QUEUED"))
	case r.Method == http.MethodGet && r.URL.Path == waitRunPath+"/runs/r":
		status := f.statuses[min(f.reads, len(f.statuses)-1)]
		f.reads++
		_ = json.NewEncoder(w).Encode(f.run(status))
	case r.Method == http.MethodPost && r.URL.Path == waitRunPath+"/runs/r/logs":
		f.logs++
		_ = json.NewEncoder(w).Encode(map[string]any{
			"timeline": []map[string]any{{"time": "2026-12-18T10:00:00Z", "message": "Build started"}},
			"logs":     []map[string]any{{"time": "2026-12-18T10:00:01Z", "msg": "migrate: done"}},
			"meta":     map[string]any{},
		})
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":404,"message":"not found"}`))
	}
}

func waitSetup(t *testing.T, statuses ...string) *fakeRuns {
	t.Helper()
	runs := &fakeRuns{statuses: statuses}
	server := httptest.NewServer(runs)
	t.Cleanup(server.Close)
	loginTo(t, server.URL)
	previous := pollInterval
	pollInterval = time.Millisecond
	t.Cleanup(func() { pollInterval = previous })
	return runs
}

// loginTo saves a login whose API is at url.
func loginTo(t *testing.T, url string) {
	t.Helper()
	t.Setenv("KAPTEN_CONFIG_DIR", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("KAPTEN_API_URL", url)
	if err := contextstore.Save(contextstore.Config{Version: 1, Active: "wait", Contexts: []contextstore.Context{{Name: "wait", APIURL: url, CredentialKey: "wait"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := credentialstore.New("kapten", contextstore.CredentialsPath()).Set("wait", keyed(t, credentialstore.Token{AccessToken: "wait-token", TokenType: "Bearer"})); err != nil {
		t.Fatal(err)
	}
}

func runWait(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	var out, stderr bytes.Buffer
	err := New(&out, &stderr).Run(append([]string{"kapten", "applications", "deploy", "p", "e", "a"}, args...))
	return out.String(), stderr.String(), err
}

func TestDeployFollowsTheRunUntilItSucceeds(t *testing.T) {
	runs := waitSetup(t, "RUNNING", "SUCCEEDED")
	out, stderr, err := runWait(t, "-o", "json")
	if err != nil {
		t.Fatalf("deploy: %v\nstderr=%s", err, stderr)
	}
	var final map[string]any
	if err := json.Unmarshal([]byte(out), &final); err != nil || final["status"] != "SUCCEEDED" {
		t.Fatalf("stdout = %q, want the final run as JSON", out)
	}
	for _, want := range []string{"Run r queued", "Run r running", "Run r succeeded", "Build started", "migrate: done"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
	if strings.Count(stderr, "migrate: done") != 1 {
		t.Errorf("a log line is printed once:\n%s", stderr)
	}
	if runs.deploys != 1 || runs.logs == 0 {
		t.Errorf("deploys=%d logs=%d", runs.deploys, runs.logs)
	}
}

func TestDeployFailsWithTheRun(t *testing.T) {
	waitSetup(t, "FAILED")
	_, _, err := runWait(t)
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != exitRunFailed || !strings.Contains(exit.Message, "exit status 1") {
		t.Fatalf("err = %v, want exit 1 with the run's message", err)
	}
}

func TestDeployWaitingForApprovalExits3(t *testing.T) {
	waitSetup(t, "NEEDS_APPROVAL")
	_, _, err := runWait(t)
	if ExitCode(err) != exitNeedsApproval {
		t.Fatalf("err = %v, want exit 3", err)
	}
}

func TestDeployTimeoutLeavesTheRunGoing(t *testing.T) {
	waitSetup(t, "RUNNING")
	_, _, err := runWait(t, "--timeout", "20ms")
	if ExitCode(err) != exitWaitTimeout || !strings.Contains(err.Error(), "goes on") {
		t.Fatalf("err = %v, want exit 124", err)
	}
}

func TestDeployDetachReturnsTheQueuedRun(t *testing.T) {
	runs := waitSetup(t, "SUCCEEDED")
	out, stderr, err := runWait(t, "--detach", "-o", "json")
	if err != nil {
		t.Fatalf("deploy --detach: %v\nstderr=%s", err, stderr)
	}
	if !strings.Contains(out, "QUEUED") || runs.reads != 0 || runs.logs != 0 {
		t.Fatalf("stdout=%q reads=%d logs=%d, want the queued run and no follow-up request", out, runs.reads, runs.logs)
	}
}

func TestWaitHelp(t *testing.T) {
	var out bytes.Buffer
	if err := New(&out, &bytes.Buffer{}).Run([]string{"kapten", "applications", "deploy", "--help"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--detach", "--timeout duration", "124 when --timeout expired"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("help lacks %q", want)
		}
	}
}

func TestWaitArguments(t *testing.T) {
	opts, rest, err := waitArguments([]string{"applications", "deploy", "p", "--timeout=5m", "--detach", "--", "--detach"})
	if err != nil || !opts.detach || opts.timeout != 5*time.Minute || strings.Join(rest, " ") != "applications deploy p -- --detach" {
		t.Fatalf("opts=%+v rest=%q err=%v", opts, rest, err)
	}
	if _, _, err := waitArguments([]string{"--timeout", "soon"}); err == nil {
		t.Fatal("an invalid --timeout is refused")
	}
}
