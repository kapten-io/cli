package app

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/kapten-io/cli/internal/spec"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

// groupDescription replaces the generic "Operations tagged …" summary the
// embedded runtime gives a resource group: the Engine document's
// x-cli-groups names each group's, so a group the API adds arrives with its
// description. Every generated group needs one
// (TestEveryResourceGroupHasADescription).
func groupDescription(group string) (string, bool) {
	if description, ok := specGroupDescriptions()[group]; ok {
		return description, true
	}
	description, ok := groupDescriptions[group]
	return description, ok
}

var specGroupDescriptions = sync.OnceValue(func() map[string]string {
	var document struct {
		Groups map[string]string `yaml:"x-cli-groups"`
	}
	if err := yaml.Unmarshal(spec.OpenAPI, &document); err != nil {
		return nil
	}
	return document.Groups
})

// groupDescriptions describes the groups of an Engine document without
// x-cli-groups.
var groupDescriptions = map[string]string{
	"applications":      "Deploy and run long-running applications",
	"caches":            "Create and manage caches",
	"cloud-credentials": "Manage cloud provider credentials",
	"clusters":          "Connect and manage Kubernetes clusters",
	"components":        "List the components of an environment",
	"databases":         "Create and manage databases",
	"environments":      "Create and manage the environments of a project",
	"jobs":              "Run and schedule jobs",
	"pipelines":         "Build and run deployment pipelines",
	"projects":          "Create and manage projects",
	"usage":             "Show environment usage for billing",
}

var taggedSummary = regexp.MustCompile(`Operations tagged ([A-Za-z0-9 _-]+)`)

// rootHelp is the root page: Kapten's own commands, then the resource groups
// the embedded runtime generated from the Engine API.
const rootHelp = `Manage Kapten from your terminal, CI jobs and coding agents.

Usage:
  kapten <command> [flags]

Get started:
  login        Log in with a code approved in a browser
  whoami       Show who commands run as
  logout       Remove saved credentials
  auth         List, select and remove saved logins (contexts)

Resources:
%s
Coding agents:
  skills       Install the agent skill and MCP servers for coding agents

Other:
  completion   Generate the autocompletion script for a shell
  help         Help about any command

Flags:
      --context string   Saved login to use for this command (see kapten auth list)
  -h, --help             Show help
      --help-all         Show every flag of the embedded runtime
  -v, --rsh-verbose      Show request and response headers (-vv adds TLS details)
      --version          Show the version

Examples:
  kapten login
  kapten projects list
  kapten environments list <project-id>
  kapten --context staging projects list
  KAPTEN_CLIENT_ID=… KAPTEN_CLIENT_SECRET=… kapten projects list

Use "kapten <command> --help" for more information about a command.
`

// rewriteHelp gives generated help pages Kapten's wording: real group
// descriptions and, on the root page, the login and skills commands the
// embedded runtime does not know about.
func rewriteHelp(help string, root bool) string {
	help = taggedSummary.ReplaceAllStringFunc(help, func(match string) string {
		tag := taggedSummary.FindStringSubmatch(match)[1]
		if description, ok := groupDescription(tag); ok {
			return description
		}
		return match
	})
	if !root {
		return help
	}
	_, resources, ok := strings.Cut(help, "Additional Commands:\n")
	if !ok {
		return help
	}
	resources, _, _ = strings.Cut(resources, "\n\n")
	return fmt.Sprintf(rootHelp, resources+"\n")
}

var commandColumn = regexp.MustCompile(`^  \S+\s+`)

// withCommands adds Kapten's own commands to the ones that the help of a group lists.
func withCommands(help string, commands []*cobra.Command) string {
	const header = "Available Commands:\n"
	before, rest, ok := strings.Cut(help, header)
	if !ok {
		return help
	}
	list, after, _ := strings.Cut(rest, "\n\n")
	lines := strings.Split(list, "\n")
	width := len(commandColumn.FindString(lines[0])) - 2
	for _, command := range commands {
		lines = append(lines, fmt.Sprintf("  %-*s%s", width, command.Name(), command.Short))
	}
	slices.Sort(lines)
	return before + header + strings.Join(lines, "\n") + "\n\n" + after
}

// isRootHelp reports whether args ask for the root help page.
func isRootHelp(args []string) bool {
	for _, arg := range beforeDelimiter(args) {
		if arg == "help" || strings.HasPrefix(arg, "-") {
			continue
		}
		return false
	}
	return true
}
