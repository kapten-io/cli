package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

const testSandbox = "/project/p/environment/e/sandbox-template/t/sandboxes/s"

// fakeSandbox answers the requests of one sandbox, each stream of an output with the next
// of outputs (the last one repeats).
type fakeSandbox struct {
	t       *testing.T
	mu      sync.Mutex
	start   http.HandlerFunc
	outputs []http.HandlerFunc
	file    http.HandlerFunc
	// ran are the commands that were started, asked the offsets of each stream.
	ran     []string
	asked   []string
	stopped int
}

func (f *fakeSandbox) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer wait-token" {
		f.t.Errorf("%s %s has the authorization %q", r.Method, r.URL, r.Header.Get("Authorization"))
	}
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	count := func(change func()) {
		f.mu.Lock()
		defer f.mu.Unlock()
		change()
	}
	switch r.Method + " " + r.URL.Path {
	case "POST " + testSandbox + "/commands":
		count(func() { f.ran = append(f.ran, string(body)) })
		if f.start != nil {
			f.start(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"id":"proc-1","status":"running","started_at":"2026-12-28T10:00:00Z"}`))
	case "GET " + testSandbox + "/commands/proc-1/output":
		var output http.HandlerFunc
		count(func() {
			f.asked = append(f.asked, r.URL.RawQuery)
			output = f.outputs[min(len(f.asked), len(f.outputs))-1]
		})
		output(w, r)
	case "POST " + testSandbox + "/commands/proc-1/stop":
		count(func() { f.stopped++ })
		w.WriteHeader(http.StatusNoContent)
	case "PUT " + testSandbox + "/file", "GET " + testSandbox + "/file":
		f.file(w, r)
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}
}

func refuse(status int, message string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": status, "message": message})
	}
}

// says streams events, which each end with their line.
func says(events ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join(events, "\n\n")+"\n\n")
	}
}

func wrote(kind, text string) string {
	data, _ := json.Marshal(map[string]any{"type": kind, "data": []byte(text)})
	return "data: " + string(data)
}

func exited(code int) string { return fmt.Sprintf(`data: {"type":"exited","exit_code":%d}`, code) }

func sandboxSetup(t *testing.T, sandbox *fakeSandbox) {
	t.Helper()
	sandbox.t = t
	server := httptest.NewServer(sandbox)
	t.Cleanup(server.Close)
	loginTo(t, server.URL)
	wait, idle, has := outputRetryWait, outputIdle, hasSandboxes
	outputRetryWait, hasSandboxes = time.Microsecond, func() bool { return true }
	t.Cleanup(func() { outputRetryWait, outputIdle, hasSandboxes = wait, idle, has })
}

func runSandbox(t *testing.T, command string, args ...string) (string, string, error) {
	t.Helper()
	var out, stderr bytes.Buffer
	err := New(&out, &stderr).Run(append([]string{"kapten", "sandboxes", command, "p", "e", "t", "s"}, args...))
	return out.String(), stderr.String(), err
}

func TestExecShowsTheOutputAndReturnsTheExitCode(t *testing.T) {
	sandbox := &fakeSandbox{outputs: []http.HandlerFunc{says(": keep-alive", wrote("stdout", "one\n\xff"), wrote("stderr", "oops"), exited(3))}}
	sandboxSetup(t, sandbox)
	out, stderr, err := runSandbox(t, "exec", "-e", "MODE=a=b", "--env", "EMPTY=", "--workdir", "/tmp", "--timeout", "10m", "--", "python", "main.py", "--version", "--", "-e")
	if out != "one\n\xff" || stderr != "oops" {
		t.Errorf("output %q and %q", out, stderr)
	}
	if ExitCode(err) != 3 || !IsRenderedAPIError(err) {
		t.Errorf("err = %v, want the code 3 and nothing more to print", err)
	}
	var ran map[string]any
	if err := json.Unmarshal([]byte(sandbox.ran[0]), &ran); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"command": []any{"python", "main.py", "--version", "--", "-e"}, "working_directory": "/tmp", "timeout_seconds": 600.0, "variables": map[string]any{"MODE": "a=b", "EMPTY": ""}}
	if !reflect.DeepEqual(ran, want) {
		t.Errorf("ran %v, want %v", ran, want)
	}

	sandbox.outputs = []http.HandlerFunc{says(exited(0))}
	if _, _, err := runSandbox(t, "exec", "--", "ls"); err != nil {
		t.Errorf("a command that succeeds: %v", err)
	}
	if sandbox.ran[1] != `{"command":["ls"],"timeout_seconds":3600}` {
		t.Errorf("without options, ran %s", sandbox.ran[1])
	}
}

// signalWriter tells when something is written.
type signalWriter chan struct{}

func (w signalWriter) Write(data []byte) (int, error) {
	close(w)
	return len(data), nil
}

func TestExecShowsTheOutputAsItComes(t *testing.T) {
	shown := make(signalWriter)
	sandboxSetup(t, &fakeSandbox{outputs: []http.HandlerFunc{func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, wrote("stdout", "one")+"\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-shown:
		case <-time.After(5 * time.Second):
			t.Error("the first output is not shown while the command runs")
		}
		_, _ = io.WriteString(w, exited(0)+"\n\n")
	}}})
	if err := New(shown, io.Discard).Run([]string{"kapten", "sandboxes", "exec", "p", "e", "t", "s", "--", "ls"}); err != nil {
		t.Fatal(err)
	}
}

func TestExecFollowsAnOutputThatBreaksOff(t *testing.T) {
	sandbox := &fakeSandbox{outputs: []http.HandlerFunc{
		says(wrote("stdout", "one"), wrote("stderr", "oops")),
		refuse(http.StatusServiceUnavailable, "the cluster is away"),
		refuse(http.StatusTooManyRequests, "slow down"),
		says(wrote("stdout", "two"), `data: {"type":"error","message":"the sandbox does not answer"}`),
		says(`data: {"type":"later"}`, exited(0)),
	}}
	sandboxSetup(t, sandbox)
	out, stderr, err := runSandbox(t, "exec", "--", "ls")
	if err != nil || out != "onetwo" {
		t.Errorf("output %q, %v", out, err)
	}
	want := []string{"stdout_offset=0&stderr_offset=0", "stdout_offset=3&stderr_offset=4", "stdout_offset=3&stderr_offset=4", "stdout_offset=3&stderr_offset=4", "stdout_offset=6&stderr_offset=4"}
	if !reflect.DeepEqual(sandbox.asked, want) {
		t.Errorf("asked for %v, want %v", sandbox.asked, want)
	}
	if len(sandbox.ran) != 1 || strings.Count(stderr, "trying again in") != 4 || !strings.Contains(stderr, "the cluster is away") {
		t.Errorf("ran %d times, and says %q", len(sandbox.ran), stderr)
	}
}

func TestExecSaysWhenItDoesNotKnowTheEnd(t *testing.T) {
	for name, test := range map[string]struct {
		sandbox *fakeSandbox
		says    []string
		streams int
	}{
		"a refused start":        {&fakeSandbox{start: refuse(http.StatusConflict, "the sandbox is suspended")}, []string{"the sandbox is suspended (HTTP 409 Conflict)"}, 0},
		"a start without answer": {&fakeSandbox{start: func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }}, []string{"no answer", "may run"}, 0},
		"half an answer":         {&fakeSandbox{start: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"id":`)) }}, []string{"no answer", "may run"}, 0},
		"a command that is gone": {&fakeSandbox{outputs: []http.HandlerFunc{refuse(http.StatusNotFound, "no such command")}}, []string{"proc-1", "may still run", "no such command"}, 1},
		"a cluster that is away": {&fakeSandbox{outputs: []http.HandlerFunc{refuse(http.StatusServiceUnavailable, "away")}}, []string{"proc-1", "may still run", "away"}, 1 + outputRetries},
		"a cluster that goes":    {&fakeSandbox{outputs: []http.HandlerFunc{says(": keep-alive", `data: {"type":"error","message":"away"}`)}}, []string{"proc-1", "may still run", "away"}, 1 + outputRetries},
		"a dead connection":      {&fakeSandbox{outputs: []http.HandlerFunc{silent}}, []string{"proc-1", "may still run", "says nothing"}, 1 + outputRetries},
	} {
		t.Run(name, func(t *testing.T) {
			sandboxSetup(t, test.sandbox)
			outputIdle = 50 * time.Millisecond
			_, _, err := runSandbox(t, "exec", "--", "ls")
			if ExitCode(err) != exitNotRun || IsRenderedAPIError(err) {
				t.Fatalf("err = %v with %d, want %d and a reason", err, ExitCode(err), exitNotRun)
			}
			for _, want := range test.says {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want %q in it", err, want)
				}
			}
			test.sandbox.mu.Lock()
			defer test.sandbox.mu.Unlock()
			if len(test.sandbox.ran) != 1 || len(test.sandbox.asked) != test.streams {
				t.Errorf("%d starts and %d streams, want 1 and %d", len(test.sandbox.ran), len(test.sandbox.asked), test.streams)
			}
		})
	}
}

// silent opens an output and says nothing.
func silent(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	w.(http.Flusher).Flush()
	<-r.Context().Done()
}

func TestAnInterruptedExecStopsTheCommand(t *testing.T) {
	var interrupt func()
	during := func(answer http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			interrupt()
			time.Sleep(20 * time.Millisecond)
			answer(w, r)
		}
	}
	for name, test := range map[string]struct {
		sandbox *fakeSandbox
		stopped int
		says    string
	}{
		"while it runs":         {&fakeSandbox{outputs: []http.HandlerFunc{during(silent)}}, 1, "is stopped"},
		"while it starts":       {&fakeSandbox{start: during(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"id":"proc-1"}`)) })}, 1, "is stopped"},
		"before a refusal":      {&fakeSandbox{start: during(refuse(http.StatusConflict, "suspended"))}, 0, "suspended"},
		"before a lost command": {&fakeSandbox{start: during(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })}, 0, "may run"},
	} {
		t.Run(name, func(t *testing.T) {
			sandboxSetup(t, test.sandbox)
			ctx, cancel := context.WithCancel(context.Background())
			interrupt = cancel
			err := New(io.Discard, io.Discard).RunContext(ctx, []string{"kapten", "sandboxes", "exec", "p", "e", "t", "s", "--", "sleep", "100"})
			test.sandbox.mu.Lock()
			defer test.sandbox.mu.Unlock()
			if ExitCode(err) != exitInterrupted || test.sandbox.stopped != test.stopped || !strings.Contains(err.Error(), test.says) {
				t.Errorf("err = %v, stopped %d times", err, test.sandbox.stopped)
			}
		})
	}
}

// writerFunc is who reads the output.
type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(data []byte) (int, error) { return w(data) }

func TestExecAndWhoReadsItsOutput(t *testing.T) {
	sandbox := &fakeSandbox{outputs: []http.HandlerFunc{says(wrote("stdout", "one"), ": keep-alive", wrote("stdout", "two"), exited(0))}}
	sandboxSetup(t, sandbox)
	outputIdle = 100 * time.Millisecond
	exec := func(out writerFunc) error {
		return New(out, io.Discard).Run([]string{"kapten", "sandboxes", "exec", "p", "e", "t", "s", "--", "ls"})
	}
	read := ""
	if err := exec(func(data []byte) (int, error) {
		time.Sleep(2 * outputIdle)
		read += string(data)
		return len(data), nil
	}); err != nil || read != "onetwo" || len(sandbox.asked) != 1 {
		t.Errorf("a slow reader gets %q from %d streams, %v", read, len(sandbox.asked), err)
	}
	err := exec(func([]byte) (int, error) { return 0, errors.New("broken pipe") })
	if ExitCode(err) != exitNotRun || sandbox.stopped != 1 || !strings.Contains(err.Error(), "broken pipe") {
		t.Errorf("a reader that leaves: %v, stopped %d times", err, sandbox.stopped)
	}
}

func TestExecSaysThatAnOutputIsCut(t *testing.T) {
	for size, cut := range map[int]bool{maxSandboxOutput: false, maxSandboxOutput + 1: true} {
		sandboxSetup(t, &fakeSandbox{outputs: []http.HandlerFunc{says(wrote("stdout", strings.Repeat("a", size)), exited(4))}})
		out, stderr, err := runSandbox(t, "exec", "--", "ls")
		if len(out) != size || ExitCode(err) != 4 || strings.Contains(stderr, "output is cut") != cut {
			t.Errorf("%d bytes: shows %d, says %q, %v", size, len(out), stderr, err)
		}
	}
}

func TestSandboxRequestsWaitOutTheRateLimit(t *testing.T) {
	limited := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "1")
		refuse(http.StatusTooManyRequests, "slow down")(w, r)
	}
	sandbox := &fakeSandbox{outputs: []http.HandlerFunc{limited, says(exited(0))}}
	sandboxSetup(t, sandbox)
	if _, stderr, err := runSandbox(t, "exec", "--", "ls"); err != nil || stderr != "kapten: too many requests, trying again in 1s\n" {
		t.Errorf("%v, says %q", err, stderr)
	}
}

func TestExecIsRefusedBeforeARequest(t *testing.T) {
	sandbox := &fakeSandbox{}
	sandboxSetup(t, sandbox)
	for want, args := range map[string][]string{
		"then -- and the command": {"ls"},
		"needs the four IDs":      {"--"},
		"such as MODE=fast":       {"--env", "MODE", "--", "ls"},
		"less than a second":      {"--timeout", "0", "--", "ls"},
		"unknown flag":            {"--detach", "--", "ls"},
	} {
		if _, _, err := runSandbox(t, "exec", args...); err == nil || !strings.Contains(err.Error(), want) || ExitCode(err) != exitNotRun {
			t.Errorf("exec %v: %v, want %q", args, err, want)
		}
	}
	if len(sandbox.ran) != 0 {
		t.Errorf("ran %v", sandbox.ran)
	}
}

func TestFilesGoInAndOutOfASandbox(t *testing.T) {
	files := map[string]string{}
	sandbox := &fakeSandbox{file: func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("path")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, files[name])
			return
		}
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Length") == "" && r.ContentLength != int64(len(body)) || r.Header.Get("Content-Type") != "application/octet-stream" {
			t.Errorf("upload of %d bytes with %v", r.ContentLength, r.Header)
		}
		files[name] = string(body)
		w.WriteHeader(http.StatusNoContent)
	}}
	sandboxSetup(t, sandbox)
	t.Chdir(t.TempDir())
	for name, content := range map[string]string{"a b.bin": "\x00\xff", "empty": ""} {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"a b.bin"}, {"a b.bin", "/data/workspace/x&y"}, {"empty"}} {
		if out, stderr, err := runSandbox(t, "upload", args...); err != nil || out+stderr != "" {
			t.Fatalf("upload %v: %v, %q", args, err, out+stderr)
		}
	}
	if want := map[string]string{"a b.bin": "\x00\xff", "/data/workspace/x&y": "\x00\xff", "empty": ""}; !reflect.DeepEqual(files, want) {
		t.Errorf("the sandbox has %q, want %q", files, want)
	}

	if out, _, err := runSandbox(t, "download", "a b.bin", "-"); err != nil || out != "\x00\xff" {
		t.Errorf("download to the output: %q, %v", out, err)
	}
	for file, args := range map[string][]string{"x&y": {"/data/workspace/x&y"}, "copy": {"a b.bin", "copy"}} {
		if _, _, err := runSandbox(t, "download", args...); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(file); err != nil || string(got) != "\x00\xff" {
			t.Errorf("%s has %q, %v", file, got, err)
		}
	}

	sandbox.file = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "half")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	if _, _, err := runSandbox(t, "download", "a b.bin", "copy"); err == nil || !strings.Contains(err.Error(), "broke off after 4 bytes") {
		t.Errorf("a download that breaks off: %v", err)
	}
	if got, _ := os.ReadFile("copy"); string(got) != "\x00\xff" {
		t.Errorf("it replaced the file with %q", got)
	}
	sandbox.file = func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusMovedPermanently)
	}
	if _, _, err := runSandbox(t, "upload", "a b.bin"); err == nil || !strings.Contains(err.Error(), "HTTP 301") {
		t.Errorf("an upload that is sent elsewhere: %v", err)
	}
	sandbox.file = refuse(http.StatusNotFound, "no such file")
	if _, _, err := runSandbox(t, "download", "none"); err == nil || err.Error() != "no such file (HTTP 404 Not Found)" {
		t.Errorf("a missing file: %v", err)
	}
	if _, err := os.Stat("none"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused download leaves a file: %v", err)
	}

	sandbox.file = nil
	if err := os.WriteFile("large", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate("large", maxSandboxFile+1); err != nil {
		t.Fatal(err)
	}
	for want, file := range map[string]string{"more than 64 MiB": "large", "no such file": "missing"} {
		if _, _, err := runSandbox(t, "upload", file); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("upload %s: %v, want %q", file, err, want)
		}
	}
}

func TestTheListOfSandboxesShowsEveryPage(t *testing.T) {
	if !hasSandboxes() {
		t.Skip("the embedded API has no sandboxes yet")
	}
	const id = "00000000-0000-4000-8000-000000000001"
	var asked []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Query().Get("page_token"))
		w.Header().Set("Content-Type", "application/json")
		name, next := "last-box", ""
		if len(asked) == 1 {
			name, next = "first-box", `,"next_page_token":"a+"`
			w.Header().Set("Link", `<?page_token=a%2B>; rel="next"`)
		}
		_, _ = fmt.Fprintf(w, `{"records":[{"id":%q,"name":%q,"status":"running"}]%s}`, id, name, next)
	}))
	defer server.Close()
	loginTo(t, server.URL)
	list := func(args ...string) string {
		asked = nil
		var out, stderr bytes.Buffer
		if err := New(&out, &stderr).Run(append([]string{"kapten", "sandboxes", "list", id, id, id, "--rsh-no-cache"}, args...)); err != nil {
			t.Fatalf("%v; %s", err, &stderr)
		}
		return out.String()
	}
	table := list()
	if !strings.Contains(table, "first-box") || !strings.Contains(table, "last-box") || strings.Contains(table, "records") || !reflect.DeepEqual(asked, []string{"", "a+"}) {
		t.Errorf("asked for the pages %q, and shows\n%s", asked, table)
	}
	if envelope := list("-o", "json"); !strings.Contains(envelope, "last-box") || strings.Contains(envelope, "next_page_token") {
		t.Errorf("as JSON: %s", envelope)
	}
	if capped := list("-o", "json", "--page-limit", "1", "--rsh-max-pages", "1"); !strings.Contains(capped, "next_page_token") {
		t.Errorf("the first page only: %s", capped)
	}
	if page := list("-o", "json", "--page-token", "a+"); len(asked) != 1 || asked[0] != "a+" || !strings.Contains(page, "next_page_token") {
		t.Errorf("one page: asked for %q, shows %s", asked, page)
	}
}

func TestSandboxCommandsAreListed(t *testing.T) {
	isolateCommandFilesystem(t)
	if !hasSandboxes() {
		t.Skip("the embedded API has no sandboxes yet")
	}
	run := func(args ...string) string {
		var out, stderr bytes.Buffer
		if err := New(&out, &stderr).Run(append([]string{"kapten"}, args...)); err != nil {
			t.Fatalf("%v: %v; %s", args, err, &stderr)
		}
		return out.String()
	}
	group, completion, dir := run("sandboxes", "--help"), run("__complete", "sandboxes", ""), t.TempDir()
	if bare := run("sandboxes"); bare != group {
		t.Errorf("without --help:\n%s", bare)
	}
	if help := run("help", "sandboxes", "create"); !strings.Contains(help, "idempotency-key") {
		t.Errorf("help of create:\n%s", help)
	}
	if err := New(io.Discard, io.Discard).WriteReference(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	page, err := os.ReadFile(filepath.Join(dir, "sandboxes.mdx"))
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"create", "download", "exec", "upload"} {
		if !strings.Contains(group, "\n  "+command+" ") || !strings.Contains(completion, command+"\t") || !strings.Contains(string(page), "\n## kapten sandboxes "+command+"\n") {
			t.Errorf("%s is not in the help, the completion or the reference", command)
		}
	}
	if help := run("help", "sandboxes", "exec"); help != run("sandboxes", "exec", "--help") || !strings.Contains(help, "[flags] -- <program>") {
		t.Errorf("help of exec:\n%s", help)
	}
	if flags := run("__complete", "sandboxes", "exec", "--w"); !strings.HasPrefix(flags, "--workdir") {
		t.Errorf("completion of a flag: %s", flags)
	}
}

func TestSandboxCommandsNeedTheAPI(t *testing.T) {
	sandboxSetup(t, &fakeSandbox{})
	hasSandboxes = func() bool { return false }
	if _, ok := New(io.Discard, io.Discard).sandboxCommand("exec"); ok {
		t.Error("exec exists without the API of sandboxes")
	}
}
