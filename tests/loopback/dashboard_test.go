//go:build integration && linux

package loopback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/mmgghh/ssh-proxy/internal/control"
	"github.com/mmgghh/ssh-proxy/internal/supervisor"
)

func TestDashboardAndCLISmoke(t *testing.T) {
	f := newFixture(t)
	target := f.startServer(t, "")
	echo := echoServer(t)
	firstListener, secondListener := listen(t), listen(t)
	firstPort, secondPort := portOf(firstListener), portOf(secondListener)
	_ = firstListener.Close()
	_ = secondListener.Close()
	configText := strings.SplitN(f.config(target, 0, 0), "Host target", 2)[0]
	config := f.file("dashboard.conf", configText+fmt.Sprintf(
		"Host alpha\n  Port %d\n  LocalForward %s %s\nHost beta\n  Port %d\n  LocalForward %s %s\n",
		target, dialAddress(firstPort), echo, target, dialAddress(secondPort), echo))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	app := newLoopbackCLI(t, ctx, f)
	app.startDaemon()
	cli := app.run

	screen := startDashboard(t, ctx, app.binary)
	screen.expect("No profiles")
	screen.keys("i")
	screen.expect("SSH config path")
	screen.keys(config + "\r")
	screen.expect("Match exec")
	screen.keys("y")
	screen.expect("added")
	screen.keys("a")
	screen.expect("Applied import")

	var views []control.View
	if err := json.Unmarshal(cli("list"), &views); err != nil || len(views) != 2 {
		t.Fatalf("expected two imported profiles: %+v (%v)", views, err)
	}
	if views[0].Alias != "alpha" || views[1].Alias != "beta" ||
		views[0].Status.DesiredOn || views[1].Status.DesiredOn {
		t.Fatalf("unexpected imported profiles: %+v", views)
	}
	alpha, beta := string(views[0].ID), string(views[1].ID)
	status := func(id string) control.View {
		t.Helper()
		var view control.View
		if err := json.Unmarshal(cli("status", id), &view); err != nil {
			t.Fatal(err)
		}
		return view
	}
	waitRunning := func(id string) {
		t.Helper()
		waitFor(t, "running "+id, func() bool {
			s := status(id).Status
			return s.DesiredOn && s.State == supervisor.StateRunning
		})
	}

	screen.expect("alpha")
	screen.keys("d")
	screen.expect("Planned SSH commands")
	screen.expect("<generated-config>")
	screen.keys("\x1b")
	screen.expect("SSH Proxy / Profiles")
	screen.keys("en\x15Alpha edited\rs")
	screen.expect("Saved profile Alpha edited")
	if view := status(alpha); view.Name != "Alpha edited" {
		t.Fatalf("edit was not saved: %+v", view)
	}
	screen.keys("o")
	screen.expect("Requested on")
	waitRunning(alpha)
	if s := status(beta).Status; s.DesiredOn || s.State != supervisor.StateOff {
		t.Fatalf("enabling alpha affected beta: %+v", s)
	}
	screen.keys("\x1b[Bo")
	screen.expect("Requested on")
	waitRunning(beta)
	assertTransfer(t, firstPort)
	assertTransfer(t, secondPort)
	screen.keys("q")
	screen.finish()
	assertTransfer(t, firstPort)
	assertTransfer(t, secondPort)
	screen = startDashboard(t, ctx, app.binary)
	screen.expect("Alpha edited")
	screen.keys("d")
	screen.expect("Observed running")
	screen.expect("Recorded SSH commands")
	screen.expect(" -O check ")
	screen.keys("x")
	screen.expect("Requested off")
	waitFor(t, "alpha off", func() bool { return status(alpha).Status.State == supervisor.StateOff })
	assertAvailable(t, firstPort)
	assertTransfer(t, secondPort)
	screen.keys("q")
	screen.finish()

	occupied, err := net.Listen("tcp", dialAddress(firstPort))
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	cli("on", alpha)
	waitFor(t, "forward failure with retry deadline", func() bool {
		s := status(alpha).Status
		return s.DesiredOn && s.State == supervisor.StateBackoff &&
			s.LastError == supervisor.FailureForward && !s.RetryAt.IsZero()
	})
	var events []supervisor.Event
	if err := json.Unmarshal(cli("history", alpha), &events); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		found = found || event.Failure == supervisor.FailureForward
	}
	if !found {
		t.Fatalf("forward failure missing from diagnostics: %+v", events)
	}
	assertTransfer(t, secondPort)

	_ = occupied.Close()
	cli("reconnect", alpha)
	waitRunning(alpha)
	assertTransfer(t, firstPort)
	cli("off", alpha)
	cli("off", beta)
	assertAvailable(t, firstPort)
	assertAvailable(t, secondPort)
}

func waitFor(t *testing.T, description string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if ready() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("never observed %s", description)
}

type dashboardProcess struct {
	t       *testing.T
	cmd     *exec.Cmd
	master  *os.File
	slave   *os.File
	before  syscall.Termios
	chunks  chan string
	done    chan error
	pending string
}

func startDashboard(t *testing.T, ctx context.Context, binary string) *dashboardProcess {
	return startWideDashboard(t, ctx, binary, 110)
}

func startWideDashboard(t *testing.T, ctx context.Context, binary string, columns uint16) *dashboardProcess {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENODEV) {
		t.Skip("devpts is unavailable")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = master.Close() })
	var unlock, number uint32
	terminalIOCTL(t, master, syscall.TIOCSPTLCK, unsafe.Pointer(&unlock))
	terminalIOCTL(t, master, syscall.TIOCGPTN, unsafe.Pointer(&number))
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = slave.Close() })
	pty := &dashboardProcess{
		t: t, master: master, slave: slave, chunks: make(chan string, 16), done: make(chan error, 1),
		cmd: exec.CommandContext(ctx, binary, "dashboard"),
	}
	size := [4]uint16{30, columns}
	terminalIOCTL(t, slave, syscall.TIOCSWINSZ, unsafe.Pointer(&size[0]))
	terminalIOCTL(t, slave, syscall.TCGETS, unsafe.Pointer(&pty.before))
	pty.cmd.Stdin, pty.cmd.Stdout, pty.cmd.Stderr = slave, slave, slave
	pty.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := pty.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(ctx)
	t.Cleanup(func() {
		cancel()
		_ = pty.cmd.Process.Kill()
		<-pty.done
	})
	go func() {
		pty.done <- pty.cmd.Wait()
		close(pty.done)
	}()
	go func() {
		defer close(pty.chunks)
		var buffer [4096]byte
		for {
			n, err := master.Read(buffer[:])
			if n > 0 {
				select {
				case pty.chunks <- string(buffer[:n]):
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	return pty
}

func (p *dashboardProcess) keys(keys string) {
	p.t.Helper()
	// Discard prior screen content so subsequent checks observe this action.
	p.pending = ""
	for len(p.chunks) > 0 {
		<-p.chunks
	}
	if _, err := p.master.Write([]byte(keys)); err != nil {
		p.t.Fatal(err)
	}
}

func (p *dashboardProcess) expect(text string) {
	p.t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		if end := strings.Index(p.pending, text); end >= 0 {
			p.pending = p.pending[end+len(text):]
			return
		}
		select {
		case chunk, ok := <-p.chunks:
			if !ok {
				p.t.Fatalf("terminal closed before %q; output %q", text, p.pending)
			}
			p.pending += chunk
			if len(p.pending) > 12000 {
				p.pending = p.pending[len(p.pending)-12000:]
			}
		case <-timer.C:
			p.t.Fatalf("terminal did not show %q; output %q", text, p.pending)
		}
	}
}

func (p *dashboardProcess) finish() {
	p.t.Helper()
	select {
	case err := <-p.done:
		if err != nil {
			p.t.Fatalf("dashboard exit: %v", err)
		}
	case <-time.After(4 * time.Second):
		p.t.Fatal("dashboard did not exit")
	}
	var after syscall.Termios
	terminalIOCTL(p.t, p.slave, syscall.TCGETS, unsafe.Pointer(&after))
	if !reflect.DeepEqual(p.before, after) {
		p.t.Fatal("dashboard did not restore terminal settings")
	}
	_ = p.slave.Close()
	_ = p.master.Close()
}

func terminalIOCTL(t *testing.T, file *os.File, request uintptr, arg unsafe.Pointer) {
	t.Helper()
	if _, _, err := syscall.Syscall(syscall.SYS_IOCTL, file.Fd(), request, uintptr(arg)); err != 0 {
		t.Fatalf("terminal ioctl: %v", err)
	}
}
