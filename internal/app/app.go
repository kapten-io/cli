package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kapten-io/cli/internal/contextstore"
)

// clientID is the kapten CLI's public client in auth,
// which may use the device authorization grant.
const clientID = "cli_9811a064-0835-43f4-a478-9ff95d92bc28"

// Production endpoints. A login saves the endpoints it used in its context;
// --issuer-url and --api-url, or KAPTEN_ISSUER_URL and KAPTEN_API_URL, point
// a new login or server mode at staging or a local stack.
const defaultIssuerURL = "https://auth.kapten.io"
const defaultAPIURL = "https://api.kapten.io"

// Kapten's staging, for the hidden --staging option: it stands for
// --context staging and these endpoints, which KAPTEN_ISSUER_URL and
// KAPTEN_API_URL still override.
const stagingIssuerURL = "https://auth-staging.kapten.io"
const stagingAPIURL = "https://api-staging.kapten.io"
const stagingContext = "staging"
const paginatedRecordsFilter = `.body | if type == "object" and has("records") then .records else . end`

type App struct {
	In              io.Reader
	Out, Err        io.Writer
	Version, Commit string
	BuildDate       string
	warnedFile      bool
	// contextName is the --context option, which Kapten consumes anywhere.
	contextName string
	// staging is the hidden --staging option.
	staging bool
	// OpenBrowser overrides the browser launcher for embedding/headless flows.
	// A nil value uses the operating-system launcher when a browser can open.
	OpenBrowser func(context.Context, string) error
	// Sleep overrides the wait between device login polls in tests.
	Sleep func(context.Context, time.Duration) error
}

func New(out, err io.Writer) *App {
	return &App{In: os.Stdin, Out: out, Err: err, Version: "dev", Commit: "none", BuildDate: "unknown"}
}
func (a *App) Run(argv []string) error {
	return a.RunContext(context.Background(), argv)
}

func (a *App) RunContext(runCtx context.Context, argv []string) error {
	a.warnedFile = false
	args := []string{}
	if len(argv) > 1 {
		args = argv[1:]
	}
	if isCompletionRequest(args) {
		return a.complete(runCtx, args)
	}
	opts, args, err := parseKaptenArgs(args)
	if err != nil {
		return err
	}
	if opts.Staging {
		for name, url := range map[string]string{"KAPTEN_ISSUER_URL": stagingIssuerURL, "KAPTEN_API_URL": stagingAPIURL} {
			if os.Getenv(name) == "" {
				if err := os.Setenv(name, url); err != nil {
					return err
				}
			}
		}
		if opts.Context == "" {
			opts.Context = stagingContext
		}
	}
	a.contextName, a.staging = opts.Context, opts.Staging
	if opts.Version && !opts.Help {
		fmt.Fprintf(a.Out, "kapten %s (commit %s, built %s)\n", a.Version, a.Commit, a.BuildDate)
		return nil
	}
	if len(args) >= 2 && args[0] == "help" && args[1] == "skills" {
		return a.skillsContext(runCtx, append(append([]string{}, args[2:]...), "--help"))
	}
	for i, arg := range beforeDelimiter(args) {
		if arg == "skills" {
			return a.skillsContext(runCtx, append(append([]string{}, args[:i]...), args[i+1:]...))
		}
		if arg != "--help" && !strings.HasPrefix(arg, "--help=") && arg != "-h" && !strings.HasPrefix(arg, "-h=") {
			break
		}
	}
	// login, logout and whoami are shortcuts for the auth commands.
	if len(args) > 0 && (args[0] == "login" || args[0] == "logout" || args[0] == "whoami") {
		return a.authContext(runCtx, args)
	}
	if len(args) >= 2 && args[0] == "help" && args[1] == "auth" {
		return a.authContext(runCtx, append(append([]string{}, args[2:]...), "--help"))
	}
	// Only leading Kapten help flags may precede the owned auth tree.
	for i, arg := range beforeDelimiter(args) {
		if arg == "auth" {
			return a.authContext(runCtx, append(append([]string{}, args[:i]...), args[i+1:]...))
		}
		if arg != "--help" && !strings.HasPrefix(arg, "--help=") && arg != "-h" && !strings.HasPrefix(arg, "-h=") {
			break
		}
	}
	own := args
	if len(args) > 2 && args[0] == "help" {
		own = []string{args[1], args[2], "--help"}
	}
	if len(own) > 1 && own[0] == sandboxGroup {
		if _, ok := a.sandboxCommand(own[1]); ok {
			return a.sandboxContext(runCtx, own[1:])
		}
	}
	return a.resourceWithContext(runCtx, args, opts.Context, opts.Help || isSandboxGroupHelp(args))
}

func (a *App) resourceWithContext(runCtx context.Context, args []string, name string, showHelp bool) error {
	runCtx, cancel := context.WithCancel(runCtx)
	defer cancel()
	showHelp = showHelp || len(args) == 0 || args[0] == "help" || args[0] == "completion" || optionSet(args, "--help-all")
	ctx := contextstore.Context{APIURL: env("KAPTEN_API_URL", defaultAPIURL)}
	if !showHelp {
		var err error
		ctx, err = resourceContext(name)
		if err != nil {
			return err
		}
	}

	if !showHelp && !isCompletionRequest(args) && len(args) >= 2 && waitCommands()[args[0]+" "+args[1]] {
		opts, rest, err := waitArguments(args)
		if err != nil {
			return err
		}
		if !opts.detach {
			return a.deployAndWait(runCtx, ctx, rest, opts)
		}
		args = rest
	}

	cli, err := a.newResourceRuntime(runCtx, ctx)
	if err != nil {
		return err
	}
	rootHelp := showHelp && isRootHelp(args) && !optionSet(args, "--help-all")
	groupHelp := showHelp && isSandboxGroupHelp(args)
	if !isCompletionRequest(args) {
		args = withPaginatedOutputDefaults(args)
		args = withHumanOutputDefault(args)
	}
	call := append([]string{"kapten", "--rsh-profile", "default"}, args...)
	var help *bytes.Buffer
	if showHelp && !isCompletionRequest(args) && (len(args) == 0 || args[0] != "completion") {
		help = &bytes.Buffer{}
		cli.Stdout = help
		waits := len(args) >= 2 && waitCommands()[args[0]+" "+args[1]]
		defer func() {
			text := withWaitHelp(rewriteHelp(help.String(), rootHelp), waits)
			if groupHelp {
				text = withCommands(text, a.sandboxCommands().Commands())
			}
			fmt.Fprint(a.Out, text)
		}()
	}
	if err := cli.Run(call); err != nil {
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

func restishExitDescription(err error) string {
	switch err.Error() {
	case "exit code 3":
		return "API request returned a redirect response"
	case "exit code 4":
		return "API request returned a client, authentication, or validation error"
	case "exit code 5":
		return "API request returned a server error"
	default:
		return ""
	}
}

// Retain the empty config: Restish emits first-run shell-setup hints using its
// own command name when this file is missing, which is misleading for Kapten.
func ensureRestishConfig() (string, error) {
	path := filepath.Join(contextstore.Dir(), "restish.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("create Kapten config directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return path, nil
	}
	if err != nil {
		return "", fmt.Errorf("create embedded CLI config: %w", err)
	}
	if _, err = file.WriteString("{}\n"); err != nil {
		_ = file.Close()
		return "", fmt.Errorf("initialize embedded CLI config: %w", err)
	}
	if err = file.Close(); err != nil {
		return "", fmt.Errorf("close embedded CLI config: %w", err)
	}
	return path, nil
}

func withPaginatedOutputDefaults(args []string) []string {
	// A page asked for is the only one fetched, wherever the flag stands.
	if (optionSet(args, "--page-number") || optionSet(args, "--page-token")) && !optionSet(args, "--rsh-no-paginate") {
		args = addDefaults(args, "--rsh-no-paginate")
	}
	words := commandWords(args)
	if len(words) < 2 || !paginatedListCommands()[words[0]+" "+words[1]] {
		return args
	}
	group, command := words[0], words[1]
	// A list shows every page, unless a page was asked for.
	collect := !optionSet(args, "--rsh-no-paginate")
	// Without a page cap of the caller's, the collected answer holds every page.
	every := collect && !optionSet(args, "--rsh-max-pages")
	if collect {
		args = addDefaults(args, "--rsh-collect")
	}
	if every {
		args = addDefaults(args, "--rsh-max-pages", "0")
	}
	if outputOptionsSet(args) || os.Getenv("RSH_OUTPUT_FORMAT") != "" || os.Getenv("RSH_FILTER") != "" {
		// The collected answer names the page after the last one it holds.
		if collect && !filterSet(args) && os.Getenv("RSH_FILTER") == "" && !rawOutputSet(args) {
			args = addDefaults(args, "--rsh-filter", collectedPagesFilter(pageLimit(args), every))
		}
		return args
	}
	args = addDefaults(args,
		"--rsh-filter", paginatedRecordsFilter,
		"--rsh-output-format", "table",
	)
	if !optionSet(args, "--rsh-columns") && os.Getenv("RSH_COLUMNS") == "" {
		if columns := defaultTableColumns(group, command); columns != "" {
			args = addDefaults(args, "--rsh-columns", columns)
		}
	}
	return args
}

// collectedPagesFilter keeps the collected envelope, whose pagination is the
// first page's, and sets next_page to the page that holds the first record left
// out, for pages of limit records. The envelope of a list with page tokens holds
// the token of the second page, which is only right when it holds one page: it goes
// with every page, or with more records than a page has.
func collectedPagesFilter(limit int, every bool) string {
	return fmt.Sprintf(`.body | if type == "object" and (.pagination | type) == "object" and (.records | type) == "array" then .pagination.next_page = (if (.records | length) >= .pagination.total_records then null else .pagination.current_page + ((.records | length) / %d | floor) end) elif type == "object" and (%t or (.records | type) == "array" and (.records | length) > %d) then del(.next_page_token) else . end`, limit, every, limit)
}

// defaultPageLimit is the Engine's page size when the caller sets none.
const defaultPageLimit = 10

// pageLimit returns the page size of the request: the last one asked for with
// --page-limit or with page[limit] in -q/--rsh-query, as Restish applies it.
func pageLimit(args []string) int {
	limit := defaultPageLimit
	args = beforeDelimiter(args)
	for i, arg := range args {
		name, value, inline := strings.Cut(arg, "=")
		if !inline {
			if i+1 >= len(args) {
				continue
			}
			value = args[i+1]
		}
		var candidate string
		switch name {
		case "--page-limit":
			candidate = value
		case "-q", "--rsh-query":
			query, err := url.ParseQuery(value)
			if err != nil || !query.Has("page[limit]") {
				continue
			}
			candidate = query.Get("page[limit]")
		default:
			continue
		}
		if parsed, err := strconv.Atoi(candidate); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	return limit
}

// commandWords returns the command's words, after any leading flag and its value.
func commandWords(args []string) []string {
	args = beforeDelimiter(args)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") {
			return args[i:]
		}
		if !strings.Contains(arg, "=") && valueFlags[arg] {
			i++
		}
	}
	return nil
}

// valueFlags are the global flags whose value is the next argument.
var valueFlags = map[string]bool{
	"-H": true, "--rsh-header": true, "-q": true, "--rsh-query": true, "-s": true, "--rsh-server": true,
	"-o": true, "--rsh-output-format": true, "--rsh-print": true, "--rsh-columns": true, "--rsh-sort-by": true,
	"-c": true, "--rsh-content-type": true, "-f": true, "--rsh-filter": true, "--rsh-filter-lang": true,
	"--rsh-client-cert": true, "--rsh-client-key": true, "--rsh-tls-signer": true, "--rsh-tls-signer-param": true,
	"--rsh-ca-cert": true, "--rsh-tls-min-version": true, "-t": true, "--rsh-timeout": true,
	"-p": true, "--rsh-profile": true, "--rsh-auth": true, "--rsh-retry": true, "--rsh-retry-max-wait": true,
	"--rsh-max-pages": true, "--rsh-max-items": true, "--rsh-max-body-size": true, "--rsh-config": true,
	"--context": true,
}

func filterSet(args []string) bool {
	for _, arg := range beforeDelimiter(args) {
		if (strings.HasPrefix(arg, "-f") && !strings.HasPrefix(arg, "--")) || arg == "--rsh-filter" || strings.HasPrefix(arg, "--rsh-filter=") {
			return true
		}
	}
	return false
}

func rawOutputSet(args []string) bool {
	return optionSet(args, "--rsh-headers") || optionSet(args, "--rsh-status") || optionSet(args, "--rsh-silent") ||
		optionSet(args, "-S")
}

func defaultTableColumns(group, command string) string {
	if command == "list-runs" {
		if group == "pipelines" {
			return "id,status,started_at,finished_at,message"
		}
		return "component_name,id,status,action,trigger,started_at,finished_at,message"
	}
	switch group {
	case "projects":
		return "name,id,description"
	case "environments":
		return "name,id,type,cluster_id"
	case "components":
		return "name,id,s_id,kind,subtype,resource_state,last_run_status"
	case "clusters":
		return "name,id,cloud_provider,state"
	case "pipelines":
		return "name,id,is_active,last_run_status,description"
	case sandboxGroup:
		return "name,id,status,created_at,expires_at"
	default:
		return ""
	}
}

func outputOptionsSet(args []string) bool {
	if optionSet(args, "--rsh-headers") || optionSet(args, "--rsh-status") || optionSet(args, "--rsh-silent") || optionSet(args, "-S") {
		return true
	}
	for _, arg := range beforeDelimiter(args) {
		switch {
		case strings.HasPrefix(arg, "-o") && !strings.HasPrefix(arg, "--"), arg == "--rsh-output-format", strings.HasPrefix(arg, "--rsh-output-format="),
			strings.HasPrefix(arg, "-f") && !strings.HasPrefix(arg, "--"), arg == "--rsh-filter", strings.HasPrefix(arg, "--rsh-filter="):
			return true
		}
	}
	return false
}

func optionSet(args []string, name string) bool {
	for _, arg := range beforeDelimiter(args) {
		if arg == name || strings.HasPrefix(arg, name+"=") {
			return true
		}
	}
	return false
}

func (a *App) list(jsonOutput bool) error {
	c, e := contextstore.Load()
	if e != nil {
		return e
	}
	if jsonOutput {
		if c.Contexts == nil {
			c.Contexts = []contextstore.Context{}
		}
		return json.NewEncoder(a.Out).Encode(struct {
			Active   string                 `json:"active"`
			Contexts []contextstore.Context `json:"contexts"`
		}{c.Active, c.Contexts})
	}
	if len(c.Contexts) == 0 {
		fmt.Fprintln(a.Out, "No Kapten contexts. Run `kapten login`.")
		return nil
	}
	for _, x := range c.Contexts {
		mark := " "
		if x.Name == c.Active {
			mark = "*"
		}
		fmt.Fprintf(a.Out, "%s %-20s org=%s user=%s storage=%s\n", mark, x.Name, x.OrganizationID, emailOr(x.Subject, x.Email), x.Storage)
	}
	return nil
}
func (a *App) use(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: kapten auth use <context>")
	}
	c, e := contextstore.Load()
	if e != nil {
		return e
	}
	if _, ok := c.Find(args[0]); !ok {
		return fmt.Errorf("context %q was not found", args[0])
	}
	c.Active = args[0]
	return contextstore.Save(c)
}
func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
func emailOr(s, e string) string {
	if e != "" {
		return e
	}
	return s
}
