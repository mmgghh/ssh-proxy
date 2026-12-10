// Package openssh runs one foreground OpenSSH control master per tunnel.
package openssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/profile"
	"github.com/mmgghh/ssh-proxy/internal/supervisor"
)

const (
	startTimeout   = 15 * time.Second
	connectSeconds = 10
	controlPoll    = 20 * time.Millisecond
)

var (
	errStart   = errors.New("SSH connection failed")
	errStopped = errors.New("SSH connection stopped")
	errTimeout = errors.New("SSH startup timed out")
)

// Client starts isolated tunnel attempts below a private runtime directory.
// When RuntimeDir is empty it uses the platform's SSH Proxy runtime directory.
type Client struct {
	RuntimeDir string
}

var _ supervisor.CommandTransport = Client{}

func (c Client) Start(ctx context.Context, id profile.ID, effective profile.Effective) (supervisor.Session, error) {
	return c.StartObserved(ctx, id, effective, nil)
}

func (c Client) StartObserved(ctx context.Context, id profile.ID, effective profile.Effective, record func(string)) (supervisor.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validSettings(id, effective) {
		return nil, supervisor.ErrConfiguration
	}
	binary, err := exec.LookPath("ssh")
	if err != nil || !shellSafePath(binary) {
		return nil, supervisor.ErrConfiguration
	}
	dir, err := c.makeAttemptDir()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "s")
	// OpenSSH appends a dot and a 16-character suffix before publishing
	// the socket. The Linux Unix-domain pathname limit is 107 bytes.
	if len(path)+17 > 107 {
		_ = os.RemoveAll(dir)
		return nil, supervisor.ErrConfiguration
	}
	config, err := prepareConfig(dir, effective)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}

	lifetime, stop := context.WithCancel(ctx)
	startup, cancelStartup := context.WithTimeout(lifetime, startTimeout)
	defer cancelStartup()
	args := masterArgs(config, path, effective)
	leader, err := launch(binary, args, true, nil)
	if err != nil {
		stop()
		_ = os.RemoveAll(dir)
		return nil, supervisor.ErrConfiguration
	}
	session := &session{stop: stop, done: make(chan error, 1), closed: make(chan struct{})}
	go session.run(lifetime, leader, dir)
	if record != nil {
		record(displayMasterCommand(binary, args, effective))
	}

	if err := waitForSocket(startup, session, path); err != nil {
		session.Close()
		return nil, startupError(ctx, err)
	}
	if err := control(startup, binary, controlArgs(path, "check"), nil, record); err != nil {
		session.Close()
		if session.result != nil {
			err = session.result
		}
		return nil, startupError(ctx, err)
	}
	for index, forward := range effective.Forwards {
		flag, spec := forwardArgs(forward)
		var output bytes.Buffer
		var stdout io.Writer
		allocate := forward.Kind == profile.ForwardRemote && forward.Listen.Port == 0
		if allocate {
			stdout = &output
		}
		if err := control(startup, binary, controlArgs(path, "forward", flag, spec), stdout, record); err != nil {
			session.Close()
			if startup.Err() == context.DeadlineExceeded || ctx.Err() != nil {
				return nil, startupError(ctx, startup.Err())
			}
			return nil, supervisor.ErrForward
		}
		if allocate {
			port, err := strconv.ParseUint(strings.TrimSpace(output.String()), 10, 16)
			if err != nil || port == 0 {
				session.Close()
				return nil, supervisor.ErrForward
			}
			if session.ports == nil {
				session.ports = make(map[int]uint16)
			}
			session.ports[index] = uint16(port)
		}
	}
	select {
	case <-session.closed:
		return nil, startupError(ctx, session.result)
	case <-startup.Done():
		session.Close()
		return nil, startupError(ctx, startup.Err())
	default:
		return session, nil
	}
}

type session struct {
	stop   context.CancelFunc
	done   chan error
	closed chan struct{}
	result error // published by closing closed
	ports  map[int]uint16
}

func (s *session) Done() <-chan error { return s.done }

// AllocatedPorts reports server-assigned remote ports by their forward index.
func (s *session) AllocatedPorts() map[int]uint16 {
	if s.ports == nil {
		return nil
	}
	ports := make(map[int]uint16, len(s.ports))
	for index, port := range s.ports {
		ports[index] = port
	}
	return ports
}

func (s *session) Close() {
	s.stop()
	<-s.closed
}

func (s *session) run(ctx context.Context, leader *process, dir string) {
	result := leader.wait(ctx)
	_ = os.RemoveAll(dir)
	if ctx.Err() != nil {
		result = ctx.Err()
	} else if result == nil {
		result = errStopped
	}
	s.result = result
	s.done <- result
	close(s.done)
	close(s.closed)
}

func waitForSocket(ctx context.Context, session *session, path string) error {
	ticker := time.NewTicker(controlPoll)
	defer ticker.Stop()
	for {
		if info, err := os.Lstat(path); err == nil && info.Mode().Type() == os.ModeSocket {
			return nil
		}
		select {
		case <-session.closed:
			return session.result
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func startupError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return errTimeout
	case errors.Is(err, context.Canceled), err == nil:
		return errStart
	default:
		return err
	}
}

func masterArgs(config, socket string, effective profile.Effective) []string {
	args := []string{
		"-F", config, "-S", socket, "-N", "-T",
		"-o", "ControlMaster=yes",
	}
	if !effective.NativeDestination {
		args = append(args, "-o", "Hostname="+strings.ReplaceAll(effective.Connection.Host, "%", "%%"))
	}
	args = append(args, routeArgs(effective)...)
	if effective.IdentityFile != "" {
		args = append(args, "-i", effective.IdentityFile)
	}
	port := effective.Connection.Port
	if port == 0 && !effective.NativeDestination {
		port = 22
	}
	if port != 0 {
		args = append(args, "-p", strconv.Itoa(int(port)))
	}
	if effective.Connection.User != "" {
		args = append(args, "-l", effective.Connection.User)
	}
	alias := effective.Alias
	if alias == "" {
		alias = effective.Connection.Host
	}
	return append(args, "--", alias)
}

func control(ctx context.Context, binary string, args []string, stdout io.Writer, record func(string)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	proc, err := launch(binary, args, false, stdout)
	if err != nil {
		return errStart
	}
	if record != nil {
		record(displayCommand(binary, args))
	}
	return proc.wait(ctx)
}

func forwardArgs(forward profile.Forward) (string, string) {
	spec := forward.Listen.String()
	if forward.Target != nil {
		spec += ":" + forward.Target.String()
	}
	switch forward.Kind {
	case profile.ForwardLocal:
		return "-L", spec
	case profile.ForwardRemote:
		return "-R", spec
	default:
		return "-D", spec
	}
}

func configurationError(message string) error {
	return fmt.Errorf("%w: %s", supervisor.ErrConfiguration, message)
}
