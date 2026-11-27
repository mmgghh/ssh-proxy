package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/mmgghh/ssh-proxy/internal/control"
	"github.com/mmgghh/ssh-proxy/internal/profile"
)

func register(ctx context.Context, client control.Client, args []string, out io.Writer) error {
	flags := newFlags("register", "--name NAME (--host HOST [OPTIONS] | [--allow-match-exec] [--config PATH] -- ssh [OPTIONS] DESTINATION)")
	name := flags.String("name", "", "Profile name")
	host := flags.String("host", "", "SSH server hostname or IP address")
	user := flags.String("user", "", "SSH login user")
	port := flags.String("port", "22", "SSH server port (defaults to 22)")
	config := flags.String("config", "", "SSH config for command registration (requires --allow-match-exec)")
	allowMatchExec := flags.Bool("allow-match-exec", false, "Resolve and pin the SSH destination at registration, allowing configured Match exec")
	var updates overrideFlags
	updates.addTo(flags)
	usage := flags.Usage
	flags.Usage = func() {
		usage()
		fmt.Fprint(flags.Output(), sshRegistrationHelp)
	}
	flagArgs := args
	separator := -1
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--" && args[i+1] == "ssh" {
			separator, flagArgs = i, args[:i]
			break
		}
	}
	help, err := parse(flags, flagArgs, out)
	if err != nil || help {
		return err
	}
	if flags.NArg() != 0 {
		return usageError("unexpected arguments")
	}
	if separator >= 0 {
		if strings.TrimSpace(*name) == "" {
			return usageError("--name is required")
		}
		mixed := false
		flags.Visit(func(option *flag.Flag) {
			switch option.Name {
			case "name", "config", "allow-match-exec":
			default:
				mixed = true
			}
		})
		if mixed {
			return usageError("place SSH options after -- ssh; flag-based registration options cannot be combined with an SSH command")
		}
		return registerSSH(ctx, client, *name, *config, *allowMatchExec, args[separator+1:], out)
	}
	if *config != "" || *allowMatchExec {
		return usageError("--config and --allow-match-exec require an SSH command after --")
	}
	if strings.TrimSpace(*name) == "" || strings.TrimSpace(*host) == "" {
		return usageError("--name and --host are required")
	}
	portNumber, err := strconv.ParseUint(*port, 10, 16)
	if err != nil || portNumber == 0 {
		return usageError("--port must be between 1 and 65535")
	}
	var overrides profile.Overrides
	updates.apply(&overrides)
	conn := profile.Connection{Host: *host, User: *user, Port: uint16(portNumber)}
	view, err := client.Register(ctx, *name, conn, overrides)
	if err != nil {
		return err
	}
	return writeJSON(out, view)
}

func edit(ctx context.Context, client control.Client, args []string, out io.Writer) error {
	flags := newFlags("edit", "PROFILE [OPTIONS]")
	var name *string
	flags.Func("name", "New profile name", func(value string) error {
		if strings.TrimSpace(value) == "" {
			return errors.New("name cannot be empty")
		}
		name = &value
		return nil
	})
	var updates overrideFlags
	updates.addTo(flags)
	// Accept the selector before or after the flags.
	var selector string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		selector, args = args[0], args[1:]
	}
	help, err := parse(flags, args, out)
	if err != nil || help {
		return err
	}
	if selector == "" && flags.NArg() == 1 {
		selector = flags.Arg(0)
	} else if flags.NArg() != 0 {
		return usageError("expected one PROFILE")
	}
	if selector == "" {
		return usageError("expected one PROFILE")
	}
	if name == nil && !updates.changed() {
		return usageError("specify --name, --identity-file, --overrides, or replacement forwards")
	}
	current, err := client.Resolve(ctx, selector)
	if err != nil {
		return err
	}
	if name != nil {
		current.Name = *name
	}
	updates.apply(&current.Overrides)
	if err := client.EditReviewed(ctx, current, current.Name, current.Overrides); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Profile %s updated.\n", current.ID)
	return err
}

type overrideFlags struct {
	complete *profile.Overrides
	forwards []profile.Forward
	identity *string
}

func (o overrideFlags) changed() bool {
	return o.complete != nil || o.forwards != nil || o.identity != nil
}

func (o *overrideFlags) addTo(flags *flag.FlagSet) {
	flags.Func("overrides", "Replace all overrides with a JSON object (connection, route, forwards, policy, identity_file)", func(raw string) error {
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.DisallowUnknownFields()
		var overrides *profile.Overrides
		if err := decoder.Decode(&overrides); err != nil {
			return err
		}
		if overrides == nil || decoder.Decode(new(any)) != io.EOF {
			return errors.New("expected one JSON overrides object")
		}
		identity, err := profile.ResolveIdentityFile(overrides.IdentityFile)
		if err != nil {
			return err
		}
		overrides.IdentityFile = identity
		o.complete = overrides
		return nil
	})
	setIdentity := func(value string) error {
		path, err := profile.ResolveIdentityFile(value)
		if err != nil {
			return err
		}
		o.identity = &path
		return nil
	}
	const identityHelp = "Set the destination identity file path (use an empty argument to clear)"
	flags.Func("identity-file", identityHelp, setIdentity)
	flags.Func("i", identityHelp, setIdentity)
	for _, forward := range []struct {
		flag string
		kind profile.ForwardKind
	}{
		{"L", profile.ForwardLocal},
		{"R", profile.ForwardRemote},
		{"D", profile.ForwardDynamic},
	} {
		kind := forward.kind
		flags.Func(forward.flag, fmt.Sprintf("Add a %s forward to the replacement list (OpenSSH syntax, repeatable)", kind), func(spec string) error {
			item, err := profile.ParseForward(kind, spec)
			if err != nil {
				return err
			}
			o.forwards = append(o.forwards, item)
			return nil
		})
	}
}

func (o overrideFlags) apply(overrides *profile.Overrides) {
	if o.complete != nil {
		*overrides = *o.complete
	}
	if o.forwards != nil {
		overrides.Forwards = &profile.ForwardSet{Items: o.forwards}
	}
	if o.identity != nil {
		overrides.IdentityFile = *o.identity
	}
}
