package sshconfig

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

// Option contains one line of the OpenSSH effective option dump. Keys are
// lower case. Values retain the upstream format, including embedded spaces.
type Option struct {
	Key   string
	Value string
}

// Effective stores options in the order emitted by OpenSSH, preserving
// repeated entries such as identity files and forwards.
type Effective struct {
	Options     []Option
	Diagnostics []Diagnostic
	Matched     []Location
}

func (e Effective) Values(key string) []string {
	var out []string
	for _, opt := range e.Options {
		if strings.EqualFold(key, opt.Key) {
			out = append(out, opt.Value)
		}
	}
	return out
}

func (e Effective) First(key string) string {
	for _, opt := range e.Options {
		if strings.EqualFold(key, opt.Key) {
			return opt.Value
		}
	}
	return ""
}

// Resolver uses the system OpenSSH client unless Binary names another path.
type Resolver struct {
	Binary           string
	TraceHostMatches bool // Report applied Host directives, omitting the trace-forced log level.
}

// Resolve runs ssh -G for one alias. OpenSSH may execute trusted Match exec
// commands while resolving, so only call this after the operator opts in.
// The default user config uses normal OpenSSH system config precedence; an
// alternate user config uses -F and excludes the system configuration.
func (r Resolver) Resolve(ctx context.Context, configPath, alias string) (Effective, error) {
	return r.ResolveDestination(ctx, configPath, alias, "", 0)
}

// ResolveDestination resolves an SSH destination after the caller obtains
// consent, applying explicit command-line user and port before matching.
func (r Resolver) ResolveDestination(ctx context.Context, configPath, alias, user string, port uint16) (Effective, error) {
	if !validAlias(alias) {
		return Effective{}, fmt.Errorf("invalid SSH alias %q", alias)
	}
	path, err := absoluteConfig(configPath)
	if err != nil {
		return Effective{}, err
	}
	defaultPath, err := DefaultConfigPath()
	if err != nil {
		return Effective{}, err
	}
	binary := r.Binary
	if binary == "" {
		binary = "ssh"
	}
	args := []string{"-G", "-T"}
	if r.TraceHostMatches {
		args = append(args, "-v")
	}
	if path != defaultPath {
		args = append(args, "-F", path)
	}
	if user != "" {
		args = append(args, "-l", user)
	}
	if port != 0 {
		args = append(args, "-p", strconv.Itoa(int(port)))
	}
	args = append(args, "--", alias)

	stdout, stderr, err := runClient(ctx, binary, args)
	result := parseDiagnostics(stderr, r.TraceHostMatches)
	if err != nil {
		var messages []string
		for _, diagnostic := range result.Diagnostics {
			messages = append(messages, diagnostic.Message)
		}
		message := strings.Join(messages, "\n")
		if message != "" {
			return result, fmt.Errorf("resolve SSH alias %q: %w: %s", alias, err, message)
		}
		return result, fmt.Errorf("resolve SSH alias %q: %w", alias, err)
	}
	for _, line := range strings.Split(string(stdout), "\n") {
		if line == "" {
			continue
		}
		key, val, ok := strings.Cut(line, " ")
		if !ok || key == "" {
			return result, fmt.Errorf("resolve SSH alias %q: malformed ssh -G output", alias)
		}
		key = strings.ToLower(key)
		if !r.TraceHostMatches || key != "loglevel" {
			result.Options = append(result.Options, Option{Key: key, Value: val})
		}
	}
	if result.First("hostname") == "" {
		return result, fmt.Errorf("resolve SSH alias %q: ssh -G did not report a hostname", alias)
	}
	return result, nil
}

func runClient(ctx context.Context, binary string, args []string) (string, string, error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	// Match exec commands inherit stderr. Capture it in an unlinked file so
	// a shell that leaves a background child cannot keep a pipe open.
	stderr, err := os.CreateTemp("", "ssh-proxy-config-*")
	if err != nil {
		return "", "", err
	}
	defer stderr.Close()
	if err := os.Remove(stderr.Name()); err != nil {
		return "", "", err
	}

	var stdout bytes.Buffer
	command := exec.Command(binary, args...)
	command.Stdout = &stdout
	command.Stderr = stderr
	// Put OpenSSH and its Match exec children in their own process group
	// so canceling a preview stops the shell as well as the client.
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		return "", "", err
	}
	wait := make(chan error, 1)
	go func() { wait <- command.Wait() }()
	select {
	case err = <-wait:
	case <-ctx.Done():
		select {
		case err = <-wait:
		default:
			_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
			<-wait
			err = ctx.Err()
		}
	}
	if _, seekErr := stderr.Seek(0, io.SeekStart); seekErr != nil {
		if err == nil {
			err = seekErr
		}
		return stdout.String(), "", err
	}
	diagnostics, readErr := io.ReadAll(stderr)
	if err == nil {
		err = readErr
	}
	return stdout.String(), string(diagnostics), err
}

var locationPattern = regexp.MustCompile(`^(.+?)(?::)? line ([0-9]+):? (.+)$`)

func parseDiagnostics(stderr string, trace bool) Effective {
	var result Effective
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if trace && strings.HasPrefix(line, "OpenSSH_") {
			continue
		}
		if trace && strings.HasPrefix(line, "debug1: ") {
			message := strings.TrimPrefix(line, "debug1: ")
			if fields := locationPattern.FindStringSubmatch(message); fields != nil && strings.HasPrefix(fields[3], "Applying options for ") {
				number, _ := strconv.Atoi(fields[2])
				result.Matched = append(result.Matched, Location{Path: filepath.Clean(fields[1]), Line: number})
			}
			continue
		}
		diagnostic := Diagnostic{Message: line}
		if fields := locationPattern.FindStringSubmatch(line); fields != nil {
			diagnostic.Path = fields[1]
			diagnostic.Line, _ = strconv.Atoi(fields[2])
			diagnostic.Message = fields[3]
		}
		result.Diagnostics = append(result.Diagnostics, diagnostic)
	}
	return result
}
