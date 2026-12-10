package cli

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/mmgghh/ssh-proxy/internal/control"
	"github.com/mmgghh/ssh-proxy/internal/profile"
)

func desiredText(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

func writeProfileList(out io.Writer, views []control.View) error {
	if len(views) == 0 {
		_, err := fmt.Fprintln(out, "No profiles.")
		return err
	}
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "NAME\tSSH ALIAS\tDESIRED\tOBSERVED\tHEALTH\tLAST ERROR\tID\tFORWARDS")
	for _, v := range views {
		alias := v.Alias
		if alias == "" {
			alias = "-"
		}
		lastError := string(v.Status.LastError)
		if lastError == "" {
			lastError = "-"
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			v.Name, alias, desiredText(v.Status.DesiredOn), v.Status.State, v.Status.Health,
			lastError, v.ID, forwardSummary(v.Forwards))
	}
	return table.Flush()
}

func forwardSummary(forwards []profile.Forward) string {
	if len(forwards) == 0 {
		return "-"
	}
	specs := make([]string, 0, len(forwards))
	for _, forward := range forwards {
		spec := string(forward.Kind) + " " + forward.Listen.String()
		if forward.Target != nil {
			spec += " -> " + forward.Target.String()
		} else {
			spec += " (SOCKS)"
		}
		specs = append(specs, spec)
	}
	return strings.Join(specs, "; ")
}

func writeProfileDetails(out io.Writer, v control.View) error {
	var text strings.Builder
	fmt.Fprintf(&text, "%s\nID        %s\nDesired   %s\nObserved  %s\nHealth    %s\n",
		v.Name, v.ID, desiredText(v.Status.DesiredOn), v.Status.State, v.Status.Health)
	if v.Alias != "" {
		fmt.Fprintf(&text, "SSH alias %s\n", v.Alias)
	}
	if v.ConfigPath != "" {
		fmt.Fprintf(&text, "Source    %s\n", v.ConfigPath)
	}
	if v.Status.LastError != "" {
		fmt.Fprintf(&text, "Error     %s\n", v.Status.LastError)
	}
	if v.SSHCommands != nil {
		fmt.Fprintf(&text, "\n%s\n%s\n", v.SSHCommands.Label(), control.SSHConfigNote)
		for _, command := range v.SSHCommands.Commands {
			fmt.Fprintln(&text, command)
		}
	}
	_, err := io.WriteString(out, text.String())
	return err
}
