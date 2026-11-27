//go:build integration

package loopback

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/profile"
	"github.com/mmgghh/ssh-proxy/internal/supervisor"
)

// The switch sits before the first hop. Dropping both an established stream
// and subsequent handshakes models loss of the route, with the sshds intact.
type networkSwitch struct {
	mu       sync.Mutex
	online   bool
	sessions map[net.Conn]bool
}

func startNetworkSwitch(t *testing.T, upstream uint16) (*networkSwitch, uint16) {
	listener := listen(t)
	sw := &networkSwitch{online: true, sessions: make(map[net.Conn]bool)}
	t.Cleanup(func() { sw.setOnline(false) })
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			sw.mu.Lock()
			if sw.online {
				sw.sessions[client] = true
				go sw.forward(client, upstream)
			} else {
				client.Close()
			}
			sw.mu.Unlock()
		}
	}()
	return sw, portOf(listener)
}

func (s *networkSwitch) forward(client net.Conn, upstream uint16) {
	defer func() {
		client.Close()
		s.mu.Lock()
		delete(s.sessions, client)
		s.mu.Unlock()
	}()
	server, err := net.DialTimeout("tcp4", dialAddress(upstream), time.Second)
	if err != nil {
		return
	}
	defer server.Close()
	go func() {
		io.Copy(client, server)
		client.Close()
	}()
	io.Copy(server, client)
}

func (s *networkSwitch) setOnline(online bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.online = online
	if !online {
		for conn := range s.sessions {
			conn.Close()
		}
	}
}

func TestJumpForwardsRecoverAfterNetworkLoss(t *testing.T) {
	f := newFixture(t)
	destination := f.startServer(t, "")
	entry := f.startServer(t, dialAddress(destination))
	network, gateway := startNetworkSwitch(t, entry)
	keys, err := os.ReadFile(f.knownHosts)
	if err != nil {
		t.Fatal(err)
	}
	trust := strings.ReplaceAll(string(keys), fmt.Sprintf("]:%d ", entry), fmt.Sprintf("]:%d ", gateway))
	f.file("known hosts", trust)
	f.configPath = f.file("switch.conf", f.config(destination, 0, gateway))

	echo := echoServer(t)
	local, socks := unusedPort(t), unusedPort(t)
	dynamic, err := profile.ParseForward(profile.ForwardDynamic, dialAddress(socks))
	if err != nil {
		t.Fatal(err)
	}
	remote, err := profile.ParseForward(profile.ForwardRemote, "127.0.0.1:0 "+echo)
	if err != nil {
		t.Fatal(err)
	}
	settings := f.settings(destination)
	settings.Route = profile.Route{Mode: profile.RouteJump, Jumps: []profile.Connection{{Host: "entry"}}}
	settings.Forwards = []profile.Forward{localForward(local, echo), dynamic, remote}
	const retryDelay = 600 * time.Millisecond
	settings.Policy.Retry.InitialDelay = retryDelay
	settings.Policy.Retry.MaxDelay = retryDelay
	settings.Policy.Retry.Jitter = 0
	runtime := supervisor.NewRuntime("release", f.client, supervisor.RuntimeOptions{})
	t.Cleanup(runtime.Off)

	runtime.Start(settings)
	for attempt := 0; attempt < 2; attempt++ {
		awaitState(t, runtime, supervisor.StateRunning)
		if got := f.acceptedConnections(t, entry); got != attempt+1 {
			t.Fatalf("entry sshd accepted %d authenticated connections, want %d", got, attempt+1)
		}
		_, ports := runtime.Snapshot()
		allocated := ports[2]
		if allocated == 0 {
			t.Fatal("remote listener missing assigned port")
		}
		assertTransfer(t, local)
		assertTransfer(t, allocated)
		assertSOCKSTransfer(t, socks, echo)
		pid := masterPID(t, f.runtime)
		network.setOnline(false)
		status := awaitState(t, runtime, supervisor.StateBackoff)
		if !status.DesiredOn || status.LastError != supervisor.FailureTransport || status.RetryAt.IsZero() {
			t.Fatalf("network loss: %+v", status)
		}
		if err := syscall.Kill(-pid, 0); err != syscall.ESRCH {
			t.Fatalf("previous SSH process group was not reaped: %v", err)
		}
		assertAvailable(t, local)
		assertAvailable(t, socks)
		// The remote sshd releases the remote listener when the SSH
		// channel closure reaches it, independently of local cleanup.
		deadline := time.Now().Add(5 * time.Second)
		for {
			l, err := net.Listen("tcp4", dialAddress(allocated))
			if err == nil {
				l.Close()
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("remote listener survived the outage: %v", err)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if attempt == 1 {
			runtime.Off()
		}
		network.setOnline(true)
	}
	time.Sleep(retryDelay + 100*time.Millisecond)
	status := runtime.Status()
	if status.State != supervisor.StateOff || status.DesiredOn || !status.RetryAt.IsZero() {
		t.Fatalf("off during backoff: %+v", status)
	}
	if got := f.acceptedConnections(t, entry); got != 2 {
		t.Fatalf("unexpected authentication after switching off: %d", got)
	}
	assertAvailable(t, local)
	assertAvailable(t, socks)
	f.assertClean(t)
}

func awaitState(t *testing.T, runtime *supervisor.Runtime, want supervisor.State) supervisor.Status {
	t.Helper()
	deadline := time.Now().Add(25 * time.Second)
	for {
		status := runtime.Status()
		if status.State == want {
			return status
		}
		if status.State == supervisor.StateFailed || time.Now().After(deadline) {
			t.Fatalf("waiting for %s, last status %+v", want, status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func masterPID(t *testing.T, dir string) int {
	t.Helper()
	sockets, err := filepath.Glob(filepath.Join(dir, "*", "s"))
	if err != nil || len(sockets) != 1 {
		t.Fatalf("expected one owned control socket, got %v (%v)", sockets, err)
	}
	out, err := exec.Command("ssh", "-F", "/dev/null", "-S", sockets[0], "-O", "check", "localhost").CombinedOutput()
	var pid int
	if _, scanErr := fmt.Sscanf(string(out), "Master running (pid=%d)", &pid); err != nil || scanErr != nil || pid < 1 {
		t.Fatalf("master PID unavailable: %q, %v", out, err)
	}
	return pid
}

func assertSOCKSTransfer(t *testing.T, port uint16, target string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", dialAddress(port), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	method := make([]byte, 2)
	if _, err := io.ReadFull(conn, method); err != nil || !bytes.Equal(method, []byte{5, 0}) {
		t.Fatalf("SOCKS method negotiation: %v, %v", method, err)
	}
	address, err := net.ResolveTCPAddr("tcp4", target)
	if err != nil {
		t.Fatal(err)
	}
	request := []byte{5, 1, 0, 1, 0, 0, 0, 0, 0, 0}
	copy(request[4:8], address.IP.To4())
	binary.BigEndian.PutUint16(request[8:], uint16(address.Port))
	if _, err := conn.Write(request); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 10)
	if _, err := io.ReadFull(conn, reply); err != nil || !bytes.Equal(reply[:4], []byte{5, 0, 0, 1}) {
		t.Fatalf("SOCKS connect: %v, %v", reply, err)
	}
	assertEcho(t, conn)
}
