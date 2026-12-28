package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kapten-io/cli/internal/contextstore"
	"github.com/kapten-io/cli/internal/credentialstore"
	"github.com/rest-sh/restish/v2/auth"
	"github.com/spf13/cobra"
)

// The group "sandboxes" has commands of the API, and these of Kapten's own: the
// embedded runtime takes and shows JSON, and cannot follow an output or copy a file.
const sandboxGroup = "sandboxes"

const (
	// maxSandboxFile is what the API takes and gives at most.
	maxSandboxFile = 64 << 20
	// outputIdle is how long an output can be silent: the API says something every
	// 15 seconds.
	outputIdle = time.Minute
	// outputRetries is how often an output that broke off is asked for again without
	// anything new, with a wait that doubles.
	outputRetries = 5
)

// Exit codes of `sandboxes exec` that are not the command's, as ssh and shells have them.
const (
	exitNotRun      = 255
	exitInterrupted = 130
)

var outputRetryWait = time.Second

// hasSandboxes reports whether the API of this CLI has sandboxes.
var hasSandboxes = func() bool {
	_, ok := specGroupDescriptions()[sandboxGroup]
	return ok
}

// sandboxCommand is Kapten's own command of the group with this name, if it is one.
func (a *App) sandboxCommand(name string) (*cobra.Command, bool) {
	if !hasSandboxes() {
		return nil, false
	}
	commands := a.sandboxCommands().Commands()
	i := slices.IndexFunc(commands, func(command *cobra.Command) bool { return command.Name() == name })
	if i < 0 {
		return nil, false
	}
	return commands[i], true
}

// isSandboxGroupHelp reports whether args ask for the help of the group, and not of one of
// its commands.
func isSandboxGroupHelp(args []string) bool {
	words := slices.DeleteFunc(slices.Clone(beforeDelimiter(args)), func(arg string) bool { return arg == "help" || strings.HasPrefix(arg, "-") })
	return hasSandboxes() && len(words) == 1 && words[0] == sandboxGroup
}

func (a *App) sandboxContext(ctx context.Context, args []string) error {
	root := a.sandboxCommands()
	root.SetArgs(args)
	err := root.ExecuteContext(ctx)
	var exit *ExitError
	if err != nil && args[0] == "exec" && !errors.As(err, &exit) {
		return &ExitError{Code: exitNotRun, Message: err.Error()}
	}
	return err
}

func (a *App) sandboxCommands() *cobra.Command {
	const sandbox = " <project-id> <environment-id> <sandbox-template-id> <sandbox-id> "
	root := &cobra.Command{Use: "kapten", Annotations: map[string]string{cobra.CommandDisplayNameAnnotation: "kapten " + sandboxGroup}, SilenceErrors: true, SilenceUsage: true,
		CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true}}
	root.SetHelpCommand(&cobra.Command{Hidden: true})
	root.SetOut(a.Out)
	root.SetErr(a.Err)

	var variables []string
	var directory string
	var timeout time.Duration
	exec := &cobra.Command{Use: "exec" + sandbox + "[flags] -- <program> [argument...]", Short: "Run a command in a sandbox and show its output", DisableFlagsInUseLine: true,
		Long: "Run a command in a sandbox, print what it writes as it comes, and exit with its exit code.\n\n" +
			"No shell reads the command: for a pipe or a variable, run `sh -c '...'`. It has no input. " +
			"When the connection breaks, the command goes on and its output is followed again. " +
			"Ctrl+C stops the command.\n\n" +
			"Exits 255 when the command did not start or its end is not known, 130 after Ctrl+C, and 137 when the command was stopped or took too long.",
		Example: "  kapten sandboxes exec <project-id> <environment-id> <sandbox-template-id> <sandbox-id> -- python main.py\n" +
			"  kapten sandboxes exec <project-id> <environment-id> <sandbox-template-id> <sandbox-id> --env MODE=fast --timeout 10m -- sh -c 'pytest | tail -20'",
		Args: func(cmd *cobra.Command, args []string) error {
			if cmd.ArgsLenAtDash() != 4 || len(args) == 4 {
				return errors.New("exec needs the four IDs of a sandbox, then -- and the command to run")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if timeout < time.Second {
				return fmt.Errorf("--timeout %s is less than a second", timeout)
			}
			wanted := map[string]any{"command": args[4:], "timeout_seconds": int(timeout.Seconds())}
			if directory != "" {
				wanted["working_directory"] = directory
			}
			values := map[string]string{}
			for _, variable := range variables {
				name, value, ok := strings.Cut(variable, "=")
				if !ok {
					return errors.New("--env needs a name and a value, such as MODE=fast")
				}
				values[name] = value
			}
			if len(values) > 0 {
				wanted["variables"] = values
			}
			api, err := a.api()
			if err != nil {
				return err
			}
			return a.execInSandbox(cmd.Context(), api, sandboxPath(args), wanted)
		}}
	exec.Flags().StringArrayVarP(&variables, "env", "e", nil, "Set an environment variable of the command, as `NAME=value` (repeatable)")
	exec.Flags().StringVarP(&directory, "workdir", "w", "", "Start the command in this `directory` (default /data/workspace)")
	exec.Flags().DurationVar(&timeout, "timeout", time.Hour, "Stop the command after this time, up to 24h")

	upload := &cobra.Command{Use: "upload" + sandbox + "<file> [path]", Short: "Copy a file into a sandbox", Args: cobra.RangeArgs(5, 6), DisableFlagsInUseLine: true,
		Long:    "Copy a file of this machine, up to 64 MiB, into `/data/workspace` of a sandbox. The path is in that directory, absolute or relative to it, and is the name of the file by default. Missing directories are created, and an existing file is replaced.",
		Example: "  kapten sandboxes upload <project-id> <environment-id> <sandbox-template-id> <sandbox-id> main.py src/main.py",
		RunE: func(cmd *cobra.Command, args []string) error {
			file, target := args[4], filepath.Base(args[4])
			if len(args) == 6 {
				target = args[5]
			}
			if info, err := os.Stat(file); err != nil {
				return err
			} else if info.Size() > maxSandboxFile {
				return fmt.Errorf("%s has more than 64 MiB", file)
			}
			content, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			api, err := a.api()
			if err != nil {
				return err
			}
			response, err := api.send(cmd.Context(), http.MethodPut, sandboxPath(args)+"/file?path="+url.QueryEscape(target), "application/octet-stream", content)
			if err != nil {
				return err
			}
			return response.Body.Close()
		}}
	download := &cobra.Command{Use: "download" + sandbox + "<path> [file]", Short: "Copy a file out of a sandbox", Args: cobra.RangeArgs(5, 6), DisableFlagsInUseLine: true,
		Long:    "Copy a file of `/data/workspace` of a sandbox, up to 64 MiB, to this machine. The path is in that directory, absolute or relative to it. The file is written to the current directory by default, and to the output when the file is `-`. An existing file is replaced.",
		Example: "  kapten sandboxes download <project-id> <environment-id> <sandbox-template-id> <sandbox-id> out/report.csv",
		RunE: func(cmd *cobra.Command, args []string) error {
			file := path.Base(args[4])
			if len(args) == 6 {
				file = args[5]
			}
			api, err := a.api()
			if err != nil {
				return err
			}
			response, err := api.send(cmd.Context(), http.MethodGet, sandboxPath(args)+"/file?path="+url.QueryEscape(args[4]), "", nil)
			if err != nil {
				return err
			}
			defer response.Body.Close()
			// Whole in memory, so that a download that breaks off replaces nothing.
			content, err := io.ReadAll(response.Body)
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return fmt.Errorf("the download broke off after %d bytes: a file of more than 64 MiB does, else try again", len(content))
			}
			if err != nil {
				return err
			}
			if file == "-" {
				_, err = a.Out.Write(content)
				return err
			}
			return os.WriteFile(file, content, 0o666)
		}}
	root.AddCommand(download, exec, upload)
	return root
}

// sandboxPath is the API's path of the sandbox that the first four arguments name.
func sandboxPath(ids []string) string {
	return fmt.Sprintf("/project/%s/environment/%s/sandbox-template/%s/sandboxes/%s",
		url.PathEscape(ids[0]), url.PathEscape(ids[1]), url.PathEscape(ids[2]), url.PathEscape(ids[3]))
}

// execInSandbox runs a command and prints its output. A command that ends with another
// code than 0 is an ExitError with that code, and says nothing more.
func (a *App) execInSandbox(ctx context.Context, api *apiClient, sandbox string, wanted map[string]any) error {
	body, err := json.Marshal(wanted)
	if err != nil {
		return err
	}
	var started struct {
		ID string `json:"id"`
	}
	response, err := api.send(ctx, http.MethodPost, sandbox+"/commands", "application/json", body)
	if err == nil {
		err = json.NewDecoder(response.Body).Decode(&started)
		_ = response.Body.Close()
		if err != nil || started.ID == "" {
			err = fmt.Errorf("%w: %v", errNoAnswer, err)
		}
	}
	if errors.Is(err, errNoAnswer) {
		// Never sent again: it would run twice.
		return fmt.Errorf("%w; the command may run all the same", err)
	}
	if err != nil {
		return err
	}
	command := sandbox + "/commands/" + url.PathEscape(started.ID)
	code, err := a.followInSandbox(ctx, api, command)
	if err != nil && ctx.Err() != nil {
		stopping, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		response, err := api.send(stopping, http.MethodPost, command+"/stop", "", nil)
		if err != nil {
			return &ExitError{Code: exitInterrupted, Message: fmt.Sprintf("interrupted, but command %s is not stopped: %v", started.ID, err)}
		}
		_ = response.Body.Close()
		return &ExitError{Code: exitInterrupted, Message: "interrupted: the command is stopped"}
	}
	if err != nil {
		return fmt.Errorf("the end of command %s is not known, and it may still run: %w", started.ID, err)
	}
	if code != 0 {
		return renderedAPIError{cause: &ExitError{Code: code, Message: fmt.Sprintf("the command exited with %d", code)}}
	}
	return nil
}

// followInSandbox prints the output of a command until it ends, and returns its exit
// code. It asks again from where it was when the output breaks off.
func (a *App) followInSandbox(ctx context.Context, api *apiClient, command string) (int, error) {
	var stdout, stderr int64
	for failures := 0; ; failures++ {
		before, began := stdout+stderr, time.Now()
		code, err := a.printOutput(ctx, api, command, &stdout, &stderr)
		if err == nil {
			return code, nil
		}
		var refused *apiError
		if ctx.Err() != nil || errors.Is(err, errNotPrinted) || errors.As(err, &refused) && refused.status < http.StatusInternalServerError && refused.status != http.StatusTooManyRequests {
			return 0, err
		}
		if stdout+stderr > before || time.Since(began) > outputIdle {
			failures = 0
		}
		if failures == outputRetries {
			return 0, err
		}
		wait := outputRetryWait << failures
		fmt.Fprintf(a.Err, "kapten: the output broke off (%v), trying again in %s\n", err, wait)
		if err := sleepContext(ctx, wait); err != nil {
			return 0, err
		}
	}
}

// errNotPrinted means that this machine takes no more output.
var errNotPrinted = errors.New("the output cannot be written")

// printOutput prints one stream of the output after the offsets, and moves them. It
// returns the exit code of the command, or an error for a stream without its end.
func (a *App) printOutput(ctx context.Context, api *apiClient, command string, stdout, stderr *int64) (int, error) {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	idle := time.AfterFunc(outputIdle, func() { stop(errors.New("the API says nothing")) })
	defer idle.Stop()
	response, err := api.send(ctx, http.MethodGet, fmt.Sprintf("%s/output?stdout_offset=%d&stderr_offset=%d", command, *stdout, *stderr), "", nil)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	for lines := bufio.NewReader(response.Body); ; {
		line, err := lines.ReadBytes('\n')
		if cause := context.Cause(ctx); cause != nil {
			return 0, cause
		}
		if err != nil {
			return 0, err
		}
		idle.Reset(outputIdle)
		// Other lines are empty, or keep the connection alive.
		data, ok := bytes.CutPrefix(line, []byte("data: "))
		if !ok {
			continue
		}
		var event struct {
			Type     string `json:"type"`
			Data     []byte `json:"data"`
			ExitCode *int   `json:"exit_code"`
			Message  string `json:"message"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return 0, fmt.Errorf("read an event of the output: %w", err)
		}
		out, offset := a.Out, stdout
		switch event.Type {
		case "stdout":
		case "stderr":
			out, offset = a.Err, stderr
		case "exited":
			if event.ExitCode == nil {
				return 0, errors.New("the command ended without an exit code")
			}
			return *event.ExitCode, nil
		case "error":
			return 0, errors.New(event.Message)
		default:
			continue
		}
		written, err := out.Write(event.Data)
		*offset += int64(written)
		if err != nil {
			return 0, fmt.Errorf("%w: %w", errNotPrinted, err)
		}
	}
}

// apiClient sends the requests of Kapten's own commands to the API.
type apiClient struct {
	url  string
	auth *contextAuth
}

func (a *App) api() (*apiClient, error) {
	selected, err := resourceContext(a.contextName)
	if err != nil {
		return nil, err
	}
	return &apiClient{
		url:  strings.TrimRight(selected.APIURL, "/"),
		auth: &contextAuth{app: a, selected: selected, store: credentialstore.New("kapten", contextstore.CredentialsPath())},
	}, nil
}

// errNoAnswer means that a request may have reached the API.
var errNoAnswer = errors.New("no answer of the API")

// send makes a request, and once more with a new token when the first one is refused.
// Any other refusal is an apiError. The caller closes the body of the answer.
func (c *apiClient) send(ctx context.Context, method, path, contentType string, body []byte) (*http.Response, error) {
	for retry := false; ; retry = true {
		request, err := http.NewRequestWithContext(ctx, method, c.url+path, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		if contentType != "" {
			request.Header.Set("Content-Type", contentType)
		}
		if err := c.auth.Authenticate(ctx, request, auth.AuthContext{Force: retry}); err != nil {
			return nil, err
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errNoAnswer, err)
		}
		if response.StatusCode < http.StatusMultipleChoices {
			return response, nil
		}
		answer, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		_ = response.Body.Close()
		if response.StatusCode == http.StatusUnauthorized && !retry {
			continue
		}
		refused := &apiError{status: response.StatusCode}
		var said struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(answer, &said) == nil {
			refused.message = said.Message
		}
		return nil, refused
	}
}

// apiError is a request that the API refused.
type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string {
	text := fmt.Sprintf("HTTP %d %s", e.status, http.StatusText(e.status))
	if e.message != "" {
		text = fmt.Sprintf("%s (%s)", e.message, text)
	}
	if e.status == http.StatusUnauthorized {
		text += ": your session is no longer valid, run `kapten login` again"
	}
	return text
}
