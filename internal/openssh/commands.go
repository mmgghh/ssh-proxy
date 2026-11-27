package openssh

import (
	"os/exec"
	"strings"

	"github.com/mmgghh/ssh-proxy/internal/profile"
)

func (c Client) PlannedCommands(effective profile.Effective) []string {
	binary, err := exec.LookPath("ssh")
	if err != nil {
		binary = "ssh"
	}
	const socket = "<control-socket>"
	commands := []string{
		displayMasterCommand(binary, masterArgs("<generated-config>", socket, effective), effective),
		displayCommand(binary, controlArgs(socket, "check")),
	}
	for _, forward := range effective.Forwards {
		flag, spec := forwardArgs(forward)
		commands = append(commands, displayCommand(binary, controlArgs(socket, "forward", flag, spec)))
	}
	return commands
}

func controlArgs(socket, op string, forwarding ...string) []string {
	args := []string{"-F", "/dev/null", "-S", socket, "-O", op, "-o", "BatchMode=yes", "-o", "ExitOnForwardFailure=yes"}
	args = append(args, forwarding...)
	return append(args, "--", "localhost")
}

func displayMasterCommand(binary string, args []string, effective profile.Effective) string {
	// Import previews withhold raw native option values. Preserve that
	// behavior for inherited routes passed on the command line.
	if effective.Route.Mode == profile.RouteInherit && effective.Options != nil {
		args = append([]string(nil), args...)
		for i := 1; i < len(args); i++ {
			switch {
			case args[i-1] == "-J":
				args[i] = "<redacted>"
			case args[i-1] == "-o" && strings.HasPrefix(args[i], "ProxyCommand=") && args[i] != "ProxyCommand=none":
				args[i] = "ProxyCommand=<redacted>"
			}
		}
	}
	return displayCommand(binary, args)
}

func displayCommand(binary string, args []string) string {
	var command strings.Builder
	command.WriteString(shellQuote(binary))
	for _, arg := range args {
		command.WriteByte(' ')
		command.WriteString(shellQuote(arg))
	}
	return command.String()
}

func shellQuote(arg string) string {
	if arg != "" && strings.IndexFunc(arg, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || strings.ContainsRune("_@%+=:,./-", r))
	}) < 0 {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", "'\\''") + "'"
}
