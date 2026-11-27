package migrate

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/profile"
	"github.com/mmgghh/ssh-proxy/internal/sshconfig"
)

type arguments struct {
	alias, config, host, user string
	port                      uint16
	interval                  *time.Duration
	count                     *int
	forwards                  []profile.Forward
	review                    []string
	clear, gateway            *bool
}

func inspectCommand(command Command) arguments {
	var args arguments
	if command.Path != "/usr/bin/ssh" && command.Path != "/bin/ssh" {
		args.review = append(args.review, "ExecStart uses a wrapper or a different SSH binary. Inspect its arguments manually.")
		return args
	}
	if len(command.Argv) == 0 {
		args.review = append(args.review, "ExecStart did not report an argument vector.")
		return args
	}
	if command.IgnoreFailure {
		args.review = append(args.review, "The unit ignores start command failures. Review its failure handling.")
	}
	for _, arg := range command.Argv[1:] {
		if strings.Contains(arg, "$") {
			args.review = append(args.review, "ExecStart contains possible systemd environment substitutions. Inspect the running arguments manually.")
			return args
		}
	}
	operands := command.Argv[1:]
	endOptions := false
	for len(operands) > 0 {
		arg := operands[0]
		operands = operands[1:]
		if args.alias != "" {
			args.review = append(args.review, "ExecStart supplies a remote command or arguments after the SSH destination. Review their effect separately.")
			break
		}
		if arg == "--" && !endOptions {
			endOptions = true
			continue
		}
		if endOptions || !strings.HasPrefix(arg, "-") || arg == "-" {
			args.alias = arg
			if user, alias, ok := strings.Cut(arg, "@"); ok {
				args.alias = alias
				if args.user == "" {
					args.user = user
				}
			}
			continue
		}
		for offset, flag := range arg[1:] {
			switch flag {
			case 'N', 'T', 'n', 'q', 'v':
				continue
			case 'g':
				enabled := true
				args.gateway = &enabled
				continue
			}
			if strings.ContainsRune("BbcDEeFIiJLlmoOpQRrSWw", flag) {
				value := arg[offset+2:]
				if value == "" {
					if len(operands) == 0 {
						args.review = append(args.review, fmt.Sprintf("ExecStart option -%c has no value.", flag))
						return args
					}
					value, operands = operands[0], operands[1:]
				}
				args.setFlag(flag, value)
				break
			}
			if strings.ContainsRune("46AaCfGKMkNstVXxYy", flag) {
				args.review = append(args.review, fmt.Sprintf("Review service argument -%c, which has no migration override.", flag))
				continue
			}
			args.review = append(args.review, fmt.Sprintf("Review unknown service argument -%c before deriving a profile.", flag))
			return args
		}
	}
	if args.alias == "" {
		args.review = append(args.review, "ExecStart has no SSH alias to resolve.")
	}
	return args
}

func (a *arguments) setFlag(flag rune, value string) {
	switch flag {
	case 'L':
		a.addForward(profile.ForwardLocal, value)
	case 'R':
		a.addForward(profile.ForwardRemote, value)
	case 'D':
		a.addForward(profile.ForwardDynamic, value)
	case 'F':
		a.config = value
	case 'l':
		a.user = value
	case 'p':
		a.setPort(value)
	case 'o':
		a.setOption(value)
	default:
		a.review = append(a.review, fmt.Sprintf("Review service argument -%c, which has no migration override.", flag))
	}
}

func (a *arguments) addForward(kind profile.ForwardKind, value string) {
	forward, err := profile.ParseForward(kind, value)
	if err != nil {
		a.review = append(a.review, fmt.Sprintf("Cannot map %s forward %q: %v", kind, value, err))
		return
	}
	a.forwards = append(a.forwards, forward)
}

func (a *arguments) setPort(value string) {
	port, err := strconv.ParseUint(value, 10, 16)
	if err != nil || port == 0 {
		a.review = append(a.review, "ExecStart supplies an invalid numeric SSH destination port.")
		return
	}
	a.port = uint16(port)
}

func (a *arguments) setOption(raw string) {
	key, value := sshconfig.SplitOption(raw)
	if key == "" {
		a.review = append(a.review, "Review a malformed ExecStart -o option.")
		return
	}
	switch key {
	case "serveraliveinterval", "serveralivecountmax":
		n, err := strconv.ParseUint(value, 10, 31)
		if err != nil {
			a.review = append(a.review, fmt.Sprintf("ExecStart supplies an unsupported %s value %q.", key, value))
		} else if key == "serveraliveinterval" && a.interval == nil {
			interval := time.Duration(n) * time.Second
			a.interval = &interval
		} else if key == "serveralivecountmax" && a.count == nil {
			count := int(n)
			a.count = &count
		}
	case "localforward":
		a.addForward(profile.ForwardLocal, value)
	case "remoteforward":
		a.addForward(profile.ForwardRemote, value)
	case "dynamicforward":
		a.addForward(profile.ForwardDynamic, value)
	case "hostname":
		if a.host == "" {
			a.host = value
		}
	case "user":
		if a.user == "" {
			a.user = value
		}
	case "port":
		if a.port == 0 {
			a.setPort(value)
		}
	case "clearallforwardings":
		a.setBool(key, value, &a.clear)
	case "gatewayports":
		a.setBool(key, value, &a.gateway)
	case "exitonforwardfailure", "batchmode", "tcpkeepalive", "controlmaster", "controlpath", "controlpersist":
		a.review = append(a.review, fmt.Sprintf("Review service option %s. The supervisor uses its own transport settings.", key))
	default:
		a.review = append(a.review, fmt.Sprintf("Review service option %s, which has no migration override.", key))
	}
}

func (a *arguments) setBool(key, value string, field **bool) {
	if *field != nil {
		return
	}
	value = strings.ToLower(value)
	if value != "yes" && value != "no" {
		a.review = append(a.review, fmt.Sprintf("Review the %s value.", key))
		return
	}
	enabled := value == "yes"
	*field = &enabled
}

func (a arguments) configPath(expected, defaultPath string) (string, error) {
	if a.config == "" {
		if expected != "" && expected != defaultPath {
			return "", fmt.Errorf("explicit --config differs from the unit's default SSH config %s", defaultPath)
		}
		return defaultPath, nil
	}
	if !filepath.IsAbs(a.config) {
		return "", fmt.Errorf("ExecStart uses a non-absolute -F argument. Identify the exact config in the service context")
	}
	path := filepath.Clean(a.config)
	if expected != "" && path != expected {
		return "", fmt.Errorf("explicit --config differs from the unit's -F config %s", path)
	}
	if path == defaultPath {
		return "", fmt.Errorf("ExecStart explicitly passes -F for the default user config. Confirm the effect of excluding the OpenSSH system config before importing")
	}
	return path, nil
}
