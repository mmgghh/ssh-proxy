package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/control"
	"github.com/mmgghh/ssh-proxy/internal/profile"
	"github.com/mmgghh/ssh-proxy/internal/sshconfig"
)

const sshRegistrationHelp = `
SSH command options
  -N, -T, -NT        Tunnel only, with no remote shell or PTY
  -J [USER@]HOST[:PORT][,...]
                     Jump hosts, or none for a direct connection
  -p PORT, -l USER, -i PATH
                     Destination port, user and one identity file
  -L [BIND:]PORT:TARGET:PORT
  -R [BIND:]PORT[:TARGET:PORT]
  -D [BIND:]PORT     Ordered, repeatable TCP forwards (bracket IPv6 addresses)
  -o ServerAliveInterval=SECONDS
  -o ServerAliveCountMax=COUNT
                     Non-negative integers

DESTINATION is [USER@]HOST. Forward options come from the command line.
At tunnel launch, OpenSSH reads its configuration and may run Match exec
rules. It also chooses any unspecified destination settings. Use
--allow-match-exec to evaluate config and pin the destination at registration.
`

func registerSSH(ctx context.Context, client control.Client, name, config string, allowMatchExec bool, args []string, out io.Writer) error {
	command, err := parseSSHCommand(args)
	if err != nil {
		return usageError(err.Error())
	}
	destination := &profile.CommandDestination{}
	if config != "" && !allowMatchExec {
		return usageError("--config requires --allow-match-exec to resolve the SSH destination")
	}
	if allowMatchExec {
		defaultConfig, err := sshconfig.DefaultConfigPath()
		if err != nil {
			return err
		}
		if config == "" {
			config = defaultConfig
		} else if config, err = filepath.Abs(config); err != nil {
			return err
		}
		alias := command.connection.Host
		effective, err := (sshconfig.Resolver{}).ResolveDestination(ctx, config, alias, command.connection.User, command.connection.Port)
		if err != nil {
			return err
		}
		command.connection, err = profile.ConnectionFromConfig(effective)
		if err != nil {
			return err
		}
		command.inheritKeepalive(effective)
		destination.Alias = alias
		if config != defaultConfig {
			destination.ConfigPath = config
		}
	}
	view, err := client.RegisterDestination(ctx, name, command.connection, command.overrides(), destination)
	if err != nil {
		return err
	}
	return writeJSON(out, view)
}

type sshCommand struct {
	connection profile.Connection
	route      profile.Route
	identity   string
	forwards   []profile.Forward
	interval   *int
	count      *int
}

func parseSSHCommand(args []string) (sshCommand, error) {
	var command sshCommand
	if len(args) == 0 || args[0] != "ssh" {
		return command, errors.New("expected -- ssh [OPTIONS] DESTINATION")
	}
	args = args[1:]
	endOptions := false
	for len(args) != 0 {
		arg := args[0]
		args = args[1:]
		if arg == "--" && !endOptions {
			endOptions = true
			continue
		}
		if endOptions || !strings.HasPrefix(arg, "-") || arg == "-" {
			if command.connection.Host != "" {
				return command, errors.New("remote commands and extra destinations are unsupported")
			}
			if err := command.setDestination(arg); err != nil {
				return command, err
			}
			continue
		}
		for offset, option := range arg[1:] {
			if option == 'N' || option == 'T' {
				continue
			}
			if !strings.ContainsRune("JpliLRDo", option) {
				return command, fmt.Errorf("unsupported SSH option -%c (see register --help)", option)
			}
			value := arg[offset+2:]
			if value == "" && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
				value, args = args[0], args[1:]
			}
			if value == "" {
				return command, fmt.Errorf("SSH option -%c requires an argument", option)
			}
			if err := command.setOption(option, value); err != nil {
				return command, fmt.Errorf("SSH option -%c: %w", option, err)
			}
			break
		}
	}
	if command.connection.Host == "" {
		return command, errors.New("expected one SSH destination")
	}
	candidate := profile.Profile{ID: "command", Name: "command", Manual: command.connection, Overrides: command.overrides()}
	return command, candidate.Validate()
}

func (c *sshCommand) setDestination(value string) error {
	if user, host, ok := strings.Cut(value, "@"); ok {
		if user == "" || host == "" || strings.Contains(host, "@") {
			return errors.New("SSH destination must be [USER@]HOST")
		}
		value = host
		if c.connection.User == "" {
			c.connection.User = user
		}
	}
	if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") && strings.Contains(value, ":") {
		value = value[1 : len(value)-1]
	}
	if value == "" {
		return errors.New("SSH destination host is empty")
	}
	c.connection.Host = value
	return nil
}

func (c *sshCommand) setOption(option rune, value string) error {
	switch option {
	case 'J':
		if c.route.Mode != profile.RouteInherit {
			return errors.New("use one -J option with comma-separated hops")
		}
		if strings.EqualFold(value, "none") {
			c.route.Mode = profile.RouteDirect
			return nil
		}
		var err error
		c.route, err = profile.ParseJumpRoute(value)
		return err
	case 'p':
		port, err := strconv.ParseUint(value, 10, 16)
		if err != nil || port == 0 {
			return errors.New("port must be between 1 and 65535")
		}
		if c.connection.Port == 0 {
			c.connection.Port = uint16(port)
		}
	case 'l':
		if c.connection.User == "" {
			c.connection.User = value
		}
	case 'i':
		if c.identity != "" {
			return errors.New("only one destination identity file is supported")
		}
		var err error
		c.identity, err = profile.ResolveIdentityFile(value)
		return err
	case 'L', 'R', 'D':
		forward, err := profile.ParseForwardArg(sshForwardKind(option), value)
		if err != nil {
			return err
		}
		c.forwards = append(c.forwards, forward)
	case 'o':
		key, value := sshconfig.SplitOption(value)
		var field **int
		switch key {
		case "serveraliveinterval":
			field = &c.interval
		case "serveralivecountmax":
			field = &c.count
		default:
			return errors.New("only ServerAliveInterval and ServerAliveCountMax are supported")
		}
		n, err := strconv.ParseUint(value, 10, 31)
		if err != nil {
			return fmt.Errorf("%s must be a non-negative integer", key)
		}
		if *field == nil {
			number := int(n)
			*field = &number
		}
	}
	return nil
}

func sshForwardKind(option rune) profile.ForwardKind {
	switch option {
	case 'L':
		return profile.ForwardLocal
	case 'R':
		return profile.ForwardRemote
	default:
		return profile.ForwardDynamic
	}
}

func (c *sshCommand) inheritKeepalive(config sshconfig.Effective) {
	interval, intervalErr := strconv.ParseUint(config.First("serveraliveinterval"), 10, 31)
	if c.interval == nil && intervalErr == nil && interval != 0 {
		number := int(interval)
		c.interval = &number
	}
	count, countErr := strconv.ParseUint(config.First("serveralivecountmax"), 10, 31)
	if c.count == nil && countErr == nil && (count != 3 || intervalErr == nil && interval != 0) {
		number := int(count)
		c.count = &number
	}
}

func (c sshCommand) overrides() profile.Overrides {
	overrides := profile.Overrides{
		IdentityFile: c.identity,
		Route:        c.route,
		Forwards:     &profile.ForwardSet{Items: c.forwards},
	}
	if c.interval != nil || c.count != nil {
		policy := profile.DefaultPolicy()
		if c.interval != nil {
			policy.Keepalive.Interval = time.Duration(*c.interval) * time.Second
		}
		if c.count != nil {
			policy.Keepalive.Count = *c.count
		}
		overrides.Policy = &policy
	}
	return overrides
}
