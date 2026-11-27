package openssh

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/mmgghh/ssh-proxy/internal/supervisor"
)

type process struct {
	cmd         *exec.Cmd
	exited      chan struct{}
	diagnostics chan error
	stderr      *os.File
}

func launch(binary string, args []string, classify bool, stdout io.Writer) (*process, error) {
	cmd := exec.Command(binary, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), "LC_ALL=C", "SSH_ASKPASS_REQUIRE=never")
	cmd.Stdout = stdout

	p := &process{cmd: cmd, exited: make(chan struct{})}
	var writer *os.File
	if classify {
		rd, wr, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		p.stderr, writer = rd, wr
		cmd.Stderr = writer
	}
	err := cmd.Start()
	if writer != nil {
		_ = writer.Close()
	}
	if err != nil {
		if p.stderr != nil {
			_ = p.stderr.Close()
		}
		return nil, err
	}
	if p.stderr != nil {
		p.diagnostics = make(chan error, 1)
		go func() { p.diagnostics <- classifyDiagnostics(p.stderr) }()
	}
	go func() {
		waitForExit(cmd.Process.Pid)
		close(p.exited)
	}()
	return p, nil
}

func (p *process) wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
	case <-p.exited:
	}
	// Keep the leader's PID reserved until the whole process group has
	// been signaled, including any still-running ProxyJump children.
	_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
	<-p.exited
	err := p.cmd.Wait()
	var diagnosis error
	if p.stderr != nil {
		// Do not wait indefinitely on a custom ProxyCommand that
		// intentionally moved out of its process group with stderr open.
		_ = p.stderr.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		diagnosis = <-p.diagnostics
		_ = p.stderr.Close()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if diagnosis != nil {
		return diagnosis
	}
	if err != nil {
		return errStart
	}
	return nil
}

func waitForExit(pid int) {
	const pPID = 1
	// waitid needs storage for a Linux siginfo_t (128 bytes). We only
	// need the notification and let exec.Cmd.Wait consume the status.
	var info [16]uint64
	for {
		_, _, err := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid),
			uintptr(unsafe.Pointer(&info[0])), syscall.WEXITED|syscall.WNOWAIT, 0, 0)
		if err != syscall.EINTR {
			return
		}
	}
}

func classifyDiagnostics(input io.Reader) error {
	reader := bufio.NewReader(input)
	var result error
	var truncated bool
	for {
		line, prefix, err := reader.ReadLine()
		if err != nil {
			return result
		}
		// Never retain SSH output, and skip incomplete oversized lines.
		if truncated || prefix {
			truncated = prefix
			continue
		}
		lower := strings.ToLower(string(line))
		switch {
		case strings.Contains(lower, "host key verification failed"),
			strings.Contains(lower, "remote host identification has changed"),
			strings.Contains(lower, "host key is revoked"):
			result = supervisor.ErrHostKey
		case (strings.Contains(lower, "permission denied (") && strings.HasSuffix(lower, ").")),
			strings.Contains(lower, "too many authentication failures"),
			strings.Contains(lower, "no supported authentication methods"):
			if !errors.Is(result, supervisor.ErrHostKey) {
				result = supervisor.ErrAuthentication
			}
		case strings.Contains(lower, "bad configuration option"),
			strings.Contains(lower, "bad owner or permissions"),
			strings.Contains(lower, "can't open user config file"),
			strings.Contains(lower, "jumphost loop"),
			strings.Contains(lower, "invalid proxyjump"):
			if result == nil {
				result = supervisor.ErrConfiguration
			}
		}
	}
}
