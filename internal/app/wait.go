package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/kapten-io/cli/internal/contextstore"
	"github.com/kapten-io/cli/internal/spec"
)

// A deploy command returns the run it started. Without --detach, the CLI
// follows that run until it ends: it prints the run's log lines on stderr as
// they arrive, then the final run as the command's output, and fails when
// the run did not succeed.
const defaultWaitTimeout = 30 * time.Minute

// Exit codes of a followed run that did not succeed.
const (
	exitRunFailed     = 1
	exitNeedsApproval = 3
	exitWaitTimeout   = 124
)

// ExitError carries the exit code of a command whose request succeeded but
// whose followed run did not.
type ExitError struct {
	Code    int
	Message string
}

func (e *ExitError) Error() string { return e.Message }

// ExitCode is the process exit code for an error RunContext returned.
func ExitCode(err error) int {
	var exit *ExitError
	if errors.As(err, &exit) {
		return exit.Code
	}
	return 1
}

// waitCommands holds "<group> <command>" for every command whose operation
// answers with the run it started (a component run, or a Terraform run,
// which extends it), and whose group has get-run to read it again.
var waitCommands = sync.OnceValue(func() map[string]bool {
	commands := map[string]bool{}
	doc, err := openapi3.NewLoader().LoadFromData(spec.OpenAPI)
	if err != nil {
		return commands
	}
	hasGetRun := map[string]bool{}
	starts := map[string]bool{}
	for _, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			if op.Extensions["x-cli-ignore"] == true {
				continue
			}
			name, _ := op.Extensions["x-cli-name"].(string)
			for _, group := range op.Tags {
				if name == "get-run" {
					hasGetRun[group] = true
				}
				// A rejected plan ends its run on purpose: nothing to follow
				if method != "GET" && name != "reject" && returnsRun(op) {
					starts[group+" "+name] = true
				}
			}
		}
	}
	for command := range starts {
		group, _, _ := strings.Cut(command, " ")
		if hasGetRun[group] {
			commands[command] = true
		}
	}
	return commands
})

func returnsRun(op *openapi3.Operation) bool {
	if op.Responses == nil {
		return false
	}
	for code, response := range op.Responses.Map() {
		if !strings.HasPrefix(code, "2") || response.Value == nil {
			continue
		}
		media := response.Value.Content.Get("application/json")
		if media == nil || media.Schema == nil {
			continue
		}
		ref := media.Schema.Ref
		if strings.HasSuffix(ref, "/component_run") || strings.HasSuffix(ref, "/terraform_run") {
			return true
		}
	}
	return false
}

type waitOptions struct {
	detach  bool
	timeout time.Duration
}

const waitHelp = `Wait Options
      --detach             Return the started run at once instead of following it
      --timeout duration   How long to follow the run before giving up; the run goes on (default 30m0s)
`

// withWaitHelp adds the wait options to the help page of a command that
// follows the run it starts, and says what it prints and how it exits.
func withWaitHelp(help string, waits bool) string {
	if !waits {
		return help
	}
	help = strings.Replace(help, "Flags:\n", "Flags:\n"+waitHelp, 1)
	return help + `
Follows the run it starts until it ends: the run's logs on stderr, then the
final run. Exits 0 when the run succeeded, 1 when it failed, was canceled or
timed out, 3 when it waits for approval, 124 when --timeout expired.
`
}

// waitArguments takes --detach and --timeout out of a command's arguments.
func waitArguments(args []string) (waitOptions, []string, error) {
	opts := waitOptions{timeout: defaultWaitTimeout}
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return opts, append(rest, args[i:]...), nil
		case arg == "--detach":
			opts.detach = true
		case arg == "--detach=true":
			opts.detach = true
		case arg == "--detach=false":
			opts.detach = false
		case arg == "--timeout" || strings.HasPrefix(arg, "--timeout="):
			value, ok := strings.CutPrefix(arg, "--timeout=")
			if !ok {
				if i+1 >= len(args) {
					return opts, nil, errors.New("--timeout needs a duration, such as 30m")
				}
				i++
				value = args[i]
			}
			timeout, err := time.ParseDuration(value)
			if err != nil || timeout <= 0 {
				return opts, nil, fmt.Errorf("--timeout %q is not a positive duration, such as 30m", value)
			}
			opts.timeout = timeout
		default:
			rest = append(rest, arg)
		}
	}
	return opts, rest, nil
}

// outputArguments splits the output options a person gave (format, filter,
// headers) from the others: the deploy request is read as JSON, and the
// options shape the final run instead.
func outputArguments(args []string) (output, rest []string) {
	head := beforeDelimiter(args)
	for i := 0; i < len(head); i++ {
		arg := head[i]
		switch {
		case arg == "-o" || arg == "--rsh-output-format" || arg == "-f" || arg == "--rsh-filter":
			output = append(output, arg)
			if i+1 < len(head) {
				i++
				output = append(output, head[i])
			}
		case strings.HasPrefix(arg, "--rsh-output-format="), strings.HasPrefix(arg, "--rsh-filter="),
			strings.HasPrefix(arg, "-o") && !strings.HasPrefix(arg, "--"),
			strings.HasPrefix(arg, "-f") && !strings.HasPrefix(arg, "--"),
			arg == "--rsh-headers" || strings.HasPrefix(arg, "--rsh-headers="),
			arg == "--rsh-status" || strings.HasPrefix(arg, "--rsh-status="),
			arg == "--rsh-silent" || strings.HasPrefix(arg, "--rsh-silent=") || arg == "-S":
			output = append(output, arg)
		default:
			rest = append(rest, arg)
		}
	}
	return output, append(rest, args[len(head):]...)
}

type followedRun struct {
	ID            string `json:"id"`
	ProjectID     string `json:"project_id"`
	EnvironmentID string `json:"environment_id"`
	ComponentID   string `json:"component_id"`
	Status        string `json:"status"`
	Message       string `json:"message"`
}

func (r followedRun) ended() bool {
	switch r.Status {
	case "SUCCEEDED", "SKIPPED", "FAILED", "CANCELED", "TIMED_OUT", "NEEDS_APPROVAL":
		return true
	}
	return false
}

// pollInterval is the wait between two reads of a followed run.
// FollowsRun reports whether "kapten <group> <command>" follows the run it
// starts until it ends, unless --detach is given.
func FollowsRun(group, command string) bool {
	return waitCommands()[group+" "+command]
}

var pollInterval = 2 * time.Second

// deployAndWait runs a command that starts a run, then follows the run.
func (a *App) deployAndWait(runCtx context.Context, selected contextstore.Context, args []string, opts waitOptions) error {
	group := args[0]
	output, request := outputArguments(args)
	body, err := a.call(runCtx, selected, append(request, "--rsh-output-format", "json", "--rsh-filter", ".body"))
	if err != nil {
		return err
	}
	var run followedRun
	if err := json.Unmarshal(body, &run); err != nil || run.ID == "" || run.ProjectID == "" || run.EnvironmentID == "" || run.ComponentID == "" {
		return fmt.Errorf("read the run %s %s started: %s", args[0], args[1], strings.TrimSpace(string(body)))
	}
	target := []string{run.ProjectID, run.EnvironmentID, run.ComponentID, run.ID}
	fmt.Fprintf(a.Err, "Run %s %s (--detach returns at once)\n", run.ID, strings.ToLower(run.Status))

	deadline := time.Now().Add(opts.timeout)
	logs := newRunLogPrinter(a.Err)
	for !run.ended() {
		if time.Now().After(deadline) {
			return &ExitError{Code: exitWaitTimeout, Message: fmt.Sprintf("run %s is still %s after %s; it goes on (kapten %s get-run %s)", run.ID, strings.ToLower(run.Status), opts.timeout, group, strings.Join(target, " "))}
		}
		if err := sleepContext(runCtx, pollInterval); err != nil {
			return err
		}
		logs.print(a, runCtx, selected, group, target)
		body, err := a.call(runCtx, selected, append([]string{group, "get-run"}, append(target, "--rsh-output-format", "json", "--rsh-filter", ".body")...))
		if err != nil {
			return err
		}
		previous := run.Status
		if err := json.Unmarshal(body, &run); err != nil {
			return fmt.Errorf("read run %s: %w", run.ID, err)
		}
		if run.Status != previous {
			fmt.Fprintf(a.Err, "Run %s %s\n", run.ID, strings.ToLower(run.Status))
		}
	}
	logs.print(a, runCtx, selected, group, target)

	// The final run, in the output the person asked for.
	final := append([]string{group, "get-run"}, target...)
	if len(output) == 0 {
		final = withHumanOutputDefault(final)
	} else {
		final = append(final, output...)
	}
	if err := a.resource(runCtx, selected, final); err != nil {
		return err
	}
	switch run.Status {
	case "SUCCEEDED", "SKIPPED":
		return nil
	case "NEEDS_APPROVAL":
		return &ExitError{Code: exitNeedsApproval, Message: fmt.Sprintf("run %s waits for approval", run.ID)}
	default:
		message := fmt.Sprintf("run %s %s", run.ID, strings.ToLower(run.Status))
		if run.Message != "" {
			message += ": " + run.Message
		}
		return &ExitError{Code: exitRunFailed, Message: message}
	}
}

// call runs a resource command and returns what it printed.
func (a *App) call(runCtx context.Context, selected contextstore.Context, args []string) ([]byte, error) {
	var out bytes.Buffer
	cli, err := a.newResourceRuntime(runCtx, selected)
	if err != nil {
		return nil, err
	}
	cli.Stdout = &out
	if err := cli.Run(append([]string{"kapten", "--rsh-profile", "default"}, args...)); err != nil {
		if runCtx.Err() != nil {
			return nil, runCtx.Err()
		}
		if description := restishExitDescription(err); description != "" {
			return nil, fmt.Errorf("%s: %w", description, err)
		}
		return nil, err
	}
	return out.Bytes(), nil
}

// resource runs a resource command that prints to the command's output.
func (a *App) resource(runCtx context.Context, selected contextstore.Context, args []string) error {
	cli, err := a.newResourceRuntime(runCtx, selected)
	if err != nil {
		return err
	}
	if err := cli.Run(append([]string{"kapten", "--rsh-profile", "default"}, args...)); err != nil {
		if runCtx.Err() != nil {
			return runCtx.Err()
		}
		if description := restishExitDescription(err); description != "" {
			if usesHumanOutput(args) {
				return renderedAPIError{cause: err}
			}
			return fmt.Errorf("%s: %w", description, err)
		}
		return err
	}
	return nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// runLogPrinter prints the timeline events and log lines of a run that it
// has not printed yet.
type runLogPrinter struct {
	out    io.Writer
	seen   map[string]bool
	failed bool
}

func newRunLogPrinter(out io.Writer) *runLogPrinter {
	return &runLogPrinter{out: out, seen: map[string]bool{}}
}

type runLogLine struct {
	Time    string          `json:"time"`
	Level   string          `json:"level"`
	Step    string          `json:"step"`
	Message string          `json:"message"`
	Msg     json.RawMessage `json:"msg"`
}

func (l runLogLine) text() string {
	if l.Message != "" {
		return l.Message
	}
	var s string
	if json.Unmarshal(l.Msg, &s) == nil {
		return s
	}
	return strings.TrimSpace(string(l.Msg))
}

// print reads the run's logs once. Logs are a convenience while waiting: a
// failure to read them is reported once and never stops the wait.
func (p *runLogPrinter) print(a *App, ctx context.Context, selected contextstore.Context, group string, target []string) {
	args := append([]string{group, "query-run-logs"}, target...)
	args = append(args, "--rsh-output-format", "json", "--rsh-filter", ".body", `{"view":"both","limit":1000}`)
	body, err := a.call(ctx, selected, args)
	if err != nil {
		if !p.failed && ctx.Err() == nil {
			fmt.Fprintf(p.out, "(the run's logs cannot be read: %v)\n", err)
		}
		p.failed = true
		return
	}
	var logs struct {
		Timeline []runLogLine `json:"timeline"`
		Logs     []runLogLine `json:"logs"`
	}
	if json.Unmarshal(body, &logs) != nil {
		return
	}
	lines := append(logs.Timeline, logs.Logs...)
	sortLines(lines)
	for _, line := range lines {
		text := line.text()
		key := line.Time + "\x00" + text
		if text == "" || p.seen[key] {
			continue
		}
		p.seen[key] = true
		stamp := line.Time
		if t, err := time.Parse(time.RFC3339Nano, line.Time); err == nil {
			stamp = t.Local().Format("15:04:05")
		}
		fmt.Fprintf(p.out, "%s %s\n", stamp, text)
	}
}

func sortLines(lines []runLogLine) {
	// Insertion sort keeps equal times in the order the Engine gave them.
	for i := 1; i < len(lines); i++ {
		for j := i; j > 0 && lines[j].Time < lines[j-1].Time; j-- {
			lines[j], lines[j-1] = lines[j-1], lines[j]
		}
	}
}
