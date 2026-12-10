// Package cli runs the terminal commands against the local supervisor.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/mmgghh/ssh-proxy/internal/control"
	"github.com/mmgghh/ssh-proxy/internal/profile"
	"github.com/mmgghh/ssh-proxy/internal/supervisor"
)

const usage = `Usage: ssh-proxy COMMAND [OPTIONS]

  daemon                         Run the supervisor
  dashboard                      Open the dashboard
  list [--json | --text]          List profiles as JSON or in a table
  status [--json | --text] PROFILE
                                 Show profile details and SSH commands
  history PROFILE                Show recent diagnostics as JSON
  register --name NAME --host HOST
                                 Register a manual profile
  register --name NAME -- ssh [OPTIONS] DESTINATION
                                 Register a profile from SSH arguments
  edit PROFILE                   Edit a profile (see edit --help)
  delete PROFILE                 Delete a managed profile and stop its tunnel
  export [--output FILE] [PROFILE ...]
                                 Export selected profiles (defaults to all)
  import --file FILE             Add profiles from a JSON export
  import [OPTIONS]               Review an OpenSSH config import as JSON (use --apply to apply)
  refresh [OPTIONS]              Review imported profile changes as JSON (use --apply to apply)
  migrate --unit UNIT [OPTIONS]  Preview migration from effective systemd units as JSON
  apply TOKEN                    Apply a preview using its token
  on | off | reconnect PROFILE
                                 Request a tunnel state change

PROFILE accepts a profile ID, exact display name, or imported OpenSSH alias.
Run ssh-proxy COMMAND --help for command options.
`

type usageError string

func (e usageError) Error() string { return string(e) }

// Run executes one CLI command. It returns 2 for usage errors and 1 for
// unsuccessful operations. All profile and tunnel changes go through client.
func Run(ctx context.Context, client control.Client, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || len(args) == 1 && isHelp(args[0]) {
		if _, err := io.WriteString(stdout, usage); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	command := args[0]
	err := runCommand(ctx, client, command, args[1:], stdout)
	var invalid usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &invalid):
		fmt.Fprintf(stderr, "ssh-proxy %s: %v\n", command, err)
		return 2
	default:
		fmt.Fprintf(stderr, "ssh-proxy %s: %v\n", command, err)
		return 1
	}
}

func runCommand(ctx context.Context, client control.Client, command string, args []string, out io.Writer) error {
	switch command {
	case "migrate":
		return migrationPreview(ctx, args, out)
	case "register":
		return register(ctx, client, args, out)
	case "edit":
		return edit(ctx, client, args, out)
	case "export":
		return exportProfiles(ctx, client, args, out)
	case "import", "refresh":
		return preview(ctx, client, command, args, out)
	}

	operand := "PROFILE"
	switch command {
	case "list":
		operand = ""
	case "apply":
		operand = "TOKEN"
	case "status", "history", "on", "off", "reconnect", "delete":
	default:
		return usageError("unknown command (see ssh-proxy --help)")
	}
	flags := newFlags(command, operand)
	var textOutput, jsonOutput bool
	if command == "list" || command == "status" {
		flags.BoolVar(&textOutput, "text", false, "Show human-readable output")
		flags.BoolVar(&jsonOutput, "json", false, "Show JSON output (the default)")
	}
	help, err := parse(flags, args, out)
	if err != nil || help {
		return err
	}
	if textOutput && jsonOutput {
		return usageError("--text and --json are mutually exclusive")
	}
	if operand == "" {
		if flags.NArg() != 0 {
			return usageError("unexpected arguments")
		}
		views, err := client.List(ctx)
		if err != nil {
			return err
		}
		if textOutput {
			return writeProfileList(out, views)
		}
		if views == nil {
			views = []control.View{}
		}
		return writeJSON(out, views)
	}
	if flags.NArg() != 1 || flags.Arg(0) == "" {
		return usageError("expected one " + operand)
	}
	if command == "apply" {
		if err := client.Apply(ctx, flags.Arg(0)); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, "Preview applied.")
		return err
	}
	view, err := client.Resolve(ctx, flags.Arg(0))
	if err != nil {
		return err
	}
	id := view.ID
	switch command {
	case "status":
		if textOutput {
			return writeProfileDetails(out, view)
		}
		return writeJSON(out, view)
	case "history":
		history, err := client.History(ctx, id)
		if err != nil {
			return err
		}
		if history == nil {
			history = []supervisor.Event{}
		}
		return writeJSON(out, history)
	case "reconnect":
		err = client.Reconnect(ctx, id)
	case "on", "off":
		err = client.SetDesired(ctx, id, command == "on")
	case "delete":
		if err := client.Delete(ctx, id); err != nil {
			return err
		}
		_, err := fmt.Fprintf(out, "Profile %s deleted.\n", id)
		return err
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%s request accepted for %s. See status for the result.\n", command, id)
	return err
}

func preview(ctx context.Context, client control.Client, command string, args []string, out io.Writer) error {
	flags := newFlags(command, "[OPTIONS]")
	path := flags.String("config", "", "SSH config path (defaults to the user's OpenSSH config)")
	apply := flags.Bool("apply", false, "Apply the reviewed changes in this invocation (requires --allow-match-exec)")
	opts := profile.ImportOptions{Refresh: command == "refresh"}
	flags.BoolVar(&opts.AllowMatchExec, "allow-match-exec", false, "Allow OpenSSH to run configured Match exec commands during resolution")
	flags.Var((*aliases)(&opts.Aliases), "alias", "Preview a selected alias (repeatable, defaults to all)")
	var bundlePath string
	if command == "import" {
		flags.StringVar(&bundlePath, "file", "", "Add saved profiles from a JSON export, initially off")
	}
	help, err := parse(flags, args, out)
	if err != nil || help {
		return err
	}
	if flags.NArg() != 0 {
		return usageError("unexpected arguments")
	}
	var fileSelected bool
	flags.Visit(func(opt *flag.Flag) {
		if opt.Name == "file" {
			fileSelected = true
		}
	})
	if fileSelected {
		if bundlePath == "" {
			return usageError("--file requires a nonempty file path")
		}
		if flags.NFlag() != 1 {
			return usageError("--file cannot be combined with OpenSSH import options")
		}
		return importProfiles(ctx, client, bundlePath, out)
	}
	if *path != "" {
		*path, err = filepath.Abs(*path)
		if err != nil {
			return err
		}
	}
	result, err := client.Preview(ctx, *path, opts)
	if err != nil {
		return err
	}
	token := result.Token
	if *apply {
		result.Token = ""
	}
	if err := writeJSON(out, result); err != nil {
		return err
	}
	if result.NeedsApproval {
		if *apply {
			return errors.New("applying requires --allow-match-exec to resolve the SSH config")
		}
		return nil
	}
	if token == "" {
		return errors.New("preview cannot be applied. See the reported changes and diagnostics")
	}
	if *apply {
		return client.Apply(ctx, token)
	}
	return nil
}

type aliases []string

func (a *aliases) String() string { return strings.Join(*a, ", ") }

func (a *aliases) Set(alias string) error {
	if strings.TrimSpace(alias) == "" {
		return errors.New("alias cannot be empty")
	}
	*a = append(*a, alias)
	return nil
}

func isHelp(arg string) bool { return arg == "--help" || arg == "-h" || arg == "help" }

func newFlags(command, operands string) *flag.FlagSet {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Usage = func() {
		fmt.Fprint(flags.Output(), "Usage: ssh-proxy ", command)
		if operands != "" {
			fmt.Fprint(flags.Output(), " ", operands)
		}
		fmt.Fprintln(flags.Output())
		flags.VisitAll(func(option *flag.Flag) {
			prefix := "--"
			if len(option.Name) == 1 {
				prefix = "-"
			}
			value, description := flag.UnquoteUsage(option)
			fmt.Fprintf(flags.Output(), "  %s%s", prefix, option.Name)
			if value != "" {
				fmt.Fprint(flags.Output(), " ", value)
			}
			fmt.Fprintf(flags.Output(), "\n      %s\n", description)
		})
	}
	return flags
}

func parse(flags *flag.FlagSet, args []string, out io.Writer) (bool, error) {
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		var help strings.Builder
		flags.SetOutput(&help)
		flags.Usage()
		_, err := io.WriteString(out, help.String())
		return true, err
	} else if err != nil {
		return false, usageError(err.Error())
	}
	return false, nil
}

func writeJSON(out io.Writer, value any) error {
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}
