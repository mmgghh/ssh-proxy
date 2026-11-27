//go:build integration

package loopback

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/openssh"
	"github.com/mmgghh/ssh-proxy/internal/profile"
	"github.com/mmgghh/ssh-proxy/internal/sshconfig"
	"github.com/mmgghh/ssh-proxy/internal/supervisor"
)

func TestOpenSSHRoutesAndForwardOwnership(t *testing.T) {
	f := newFixture(t)
	one := f.startServer(t, "")
	two := f.startServer(t, dialAddress(one))
	three := f.startServer(t, dialAddress(two))
	echo := echoServer(t)

	inherited := unusedPort(t)
	desired := unusedPort(t)
	configText := f.config(one, two, three)
	proxyConfig := strings.ReplaceAll(configText, "ControlMaster auto", "ControlMaster no")
	proxyConfig = strings.ReplaceAll(proxyConfig, "ControlPersist yes", "ControlPersist no")
	proxyConfig = strings.ReplaceAll(proxyConfig, "ControlPath "+filepath.Join(f.dir, "foreign"), "ControlPath none")
	proxyConfigPath := f.file("proxy.conf", proxyConfig)
	for _, source := range []struct {
		name, route, broken, key string
	}{
		{"command", fmt.Sprintf("ProxyCommand ssh -F %s -J entry -W '[%%h]:%%p' relay", proxyConfigPath), "ProxyCommand false", "proxycommand"},
		{"jump", "ProxyJump entry,relay", "ProxyJump unreachable.invalid", "proxyjump"},
	} {
		t.Run(source.name, func(t *testing.T) {
			sourceConfig := fmt.Sprintf("%s\nHost target\n  %s\n  LocalForward 127.0.0.1:%d %s\n",
				configText, source.route, inherited, echo)
			configName := source.name + " [alternate].conf"
			f.configPath = f.file(configName, sourceConfig)
			resolved, err := (sshconfig.Resolver{}).Resolve(context.Background(), f.configPath, "target")
			if err != nil {
				t.Fatal(err)
			}
			// Models the config being edited after import. Inherited mode
			// must keep the stored route, while both overrides supersede it.
			f.file(configName, strings.Replace(sourceConfig, source.route, source.broken, 1))
			for _, route := range []struct {
				name  string
				route profile.Route
			}{
				{"inherited", profile.Route{}},
				{"direct", profile.Route{Mode: profile.RouteDirect}},
				{"explicit chain", profile.Route{Mode: profile.RouteJump, Jumps: []profile.Connection{{Host: "entry"}, {Host: "relay"}}}},
			} {
				t.Run(route.name, func(t *testing.T) {
					settings := f.settings(one)
					settings.Route = route.route
					settings.Options = map[string][]string{source.key: resolved.Values(source.key)}
					if route.route.Mode != profile.RouteInherit {
						// Defeat a regression which ignores the override and
						// silently honors either form of the imported route.
						settings.Options[source.key] = []string{strings.SplitN(source.broken, " ", 2)[1]}
					}
					settings.Forwards = []profile.Forward{localForward(desired, echo)}
					// Each jump daemon allows forwarding to its next hop only.
					// The two-hop chain fails if either alias is omitted or reordered.
					before := f.acceptedConnections(t, three)
					session := f.start(t, "one", settings)
					want := before + 1
					if route.route.Mode == profile.RouteDirect {
						want = before
					}
					if got := f.acceptedConnections(t, three); got != want {
						t.Fatalf("first-hop authentications = %d, want %d", got, want)
					}
					assertTransfer(t, desired)
					assertAvailable(t, inherited)

					settings.Forwards = nil
					other := f.start(t, "two", settings)
					if entries, err := os.ReadDir(f.runtime); err != nil || len(entries) != 2 {
						t.Fatalf("wanted two owned attempts, found %d (%v)", len(entries), err)
					}
					other.Close()
					assertAvailable(t, inherited)
					assertTransfer(t, desired)
					session.Close()
					session.Close()
					assertAvailable(t, desired)
					f.assertClean(t)
				})
			}
		})
	}
}

func TestOpenSSHPartialForwardFailureAndCancellation(t *testing.T) {
	f := newFixture(t)
	target := f.startServer(t, "")
	f.configPath = f.file("client.conf", f.config(target, 0, 0))
	echo := echoServer(t)
	available := unusedPort(t)
	occupied := listen(t)
	settings := f.settings(target)
	settings.Forwards = []profile.Forward{
		localForward(available, echo),
		localForward(portOf(occupied), echo),
	}
	session, err := f.client.Start(context.Background(), "rollback", settings)
	if session != nil || !errors.Is(err, supervisor.ErrForward) {
		t.Fatalf("occupied forward returned %v, %v", session, err)
	}
	assertAvailable(t, available)
	f.assertClean(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings.Forwards = settings.Forwards[:1]
	session, err = f.client.Start(ctx, "cancel", settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	assertTransfer(t, available)
	cancel()
	select {
	case <-session.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("SSH did not stop after context cancellation")
	}
	assertAvailable(t, available)
	f.assertClean(t)
}

func TestOpenSSHReportsAllocatedRemotePort(t *testing.T) {
	f := newFixture(t)
	target := f.startServer(t, "")
	f.configPath = f.file("client.conf", f.config(target, 0, 0))
	settings := f.settings(target)
	forward, err := profile.ParseForward(profile.ForwardRemote, "127.0.0.1:0 "+echoServer(t))
	if err != nil {
		t.Fatal(err)
	}
	settings.Forwards = []profile.Forward{forward}
	session := f.start(t, "remote-allocated", settings)
	reporter, ok := session.(interface{ AllocatedPorts() map[int]uint16 })
	if !ok {
		t.Fatal("SSH session did not report its allocated port")
	}
	ports := reporter.AllocatedPorts()
	port := ports[0]
	if len(ports) != 1 || port == 0 {
		t.Fatalf("invalid reported allocation: %v", ports)
	}
	ports[0] = 0
	if reporter.AllocatedPorts()[0] != port {
		t.Fatal("editing an allocation report changed session state")
	}
	assertTransfer(t, port)
	session.Close()
	f.assertClean(t)
}

func TestOpenSSHClassifiesAuthenticationAndHostKeyFailures(t *testing.T) {
	f := newFixture(t)
	target := f.startServer(t, "")
	for _, tc := range []struct {
		name, option string
		want         error
	}{
		{"authentication", "IdentityFile none", supervisor.ErrAuthentication},
		{"host key", "UserKnownHostsFile /dev/null", supervisor.ErrHostKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.configPath = f.file("failure.conf", "Host *\n  "+tc.option+"\n"+f.config(target, 0, 0))
			if tc.name == "authentication" {
				cfg, err := os.ReadFile(f.configPath)
				if err != nil {
					t.Fatal(err)
				}
				f.file("failure.conf", strings.ReplaceAll(string(cfg), f.clientKey, filepath.Join(f.dir, "secret-missing-key")))
			}
			_, err := f.client.Start(context.Background(), "failure", f.settings(target))
			if !errors.Is(err, tc.want) || strings.Contains(err.Error(), f.dir) {
				t.Fatalf("wanted a private %v error, got %v", tc.want, err)
			}
			f.assertClean(t)
		})
	}
}

func TestOpenSSHUsesConfiguredIdentityAgent(t *testing.T) {
	f := newFixture(t)
	target := f.startServer(t, "")
	socket := filepath.Join(f.dir, "agent.sock")
	agent := exec.Command("ssh-agent", "-D", "-a", socket)
	if err := agent.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = agent.Process.Kill(); _ = agent.Wait() })
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatal("fixture SSH agent did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	add := exec.Command("ssh-add", f.clientKey)
	add.Env = append(os.Environ(), "SSH_AUTH_SOCK="+socket)
	if output, err := add.CombinedOutput(); err != nil {
		t.Fatalf("provision fixture agent: %v (%s)", err, output)
	}
	pub, err := os.ReadFile(f.clientKey + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	ref := f.file("public identity", string(pub))
	config := strings.ReplaceAll(f.config(target, 0, 0), f.clientKey, ref)
	config = strings.ReplaceAll(config, "IdentityAgent none", fmt.Sprintf("IdentityAgent %q", socket))
	f.configPath = f.file("agent.conf", config)
	session := f.start(t, "agent", f.settings(target))
	session.Close()
	f.assertClean(t)
}

type fixture struct {
	dir, runtime, sshd, configPath, user, clientKey, knownHosts string
	client                                                      openssh.Client
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	sshd, err := exec.LookPath("sshd")
	if err != nil {
		sshd, err = exec.LookPath("/usr/sbin/sshd")
		if err != nil {
			t.Skip("OpenSSH server executable unavailable")
		}
	}
	local, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "sp-it-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	f := &fixture{
		dir: dir, runtime: filepath.Join(dir, "runtime"), sshd: sshd,
		user: local.Username, clientKey: filepath.Join(dir, "client identity"),
		knownHosts: filepath.Join(dir, "known hosts"),
	}
	f.client.RuntimeDir = f.runtime
	keygen(t, f.clientKey)
	return f
}

func (f *fixture) file(name, content string) string {
	path := filepath.Join(f.dir, name)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		panic(err)
	}
	return path
}

func (f *fixture) startServer(t *testing.T, permit string) uint16 {
	t.Helper()
	port := unusedPort(t)
	key := filepath.Join(f.dir, "host-"+strconv.Itoa(int(port)))
	keygen(t, key)
	config := fmt.Sprintf(
		"ListenAddress 127.0.0.1\nPort %d\nHostKey %s\nPidFile %q\nAuthorizedKeysFile %q\nUsePAM no\nStrictModes no\nPasswordAuthentication no\nKbdInteractiveAuthentication no\nLogLevel VERBOSE\n",
		port, key, key+".pid", f.clientKey+".pub")
	if permit != "" {
		config += "PermitOpen " + permit + "\n"
	}
	log := filepath.Join(f.dir, strconv.Itoa(int(port))+".log")
	cmd := exec.Command(f.sshd, "-D", "-E", log, "-f", f.file(strconv.Itoa(int(port))+".conf", config))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	deadline := time.Now().Add(2 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", dialAddress(port), 50*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		if !time.Now().Before(deadline) {
			diagnostic, _ := os.ReadFile(log)
			t.Fatalf("fixture SSH daemon did not start: %s", diagnostic)
		}
		time.Sleep(20 * time.Millisecond)
	}
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	known, err := os.OpenFile(f.knownHosts, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := fmt.Fprintf(known, "[127.0.0.1]:%d %s", port, pub)
	if closeErr := known.Close(); writeErr != nil || closeErr != nil {
		t.Fatalf("write fixture host key: %v, %v", writeErr, closeErr)
	}
	return port
}

func (f *fixture) acceptedConnections(t *testing.T, port uint16) int {
	t.Helper()
	log, err := os.ReadFile(filepath.Join(f.dir, strconv.Itoa(int(port))+".log"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(log), "Accepted publickey")
}

func (f *fixture) config(target, relay, entry uint16) string {
	return fmt.Sprintf(`Host *
  HostName 127.0.0.1
  User %s
  IdentityFile %q
  IdentitiesOnly yes
  IdentityAgent none
  UserKnownHostsFile %q /dev/null
  GlobalKnownHostsFile none
  StrictHostKeyChecking yes
  ControlPath %s
  ControlMaster auto
  ControlPersist yes
Host target
  Port %d
Host relay
  Port %d
Host entry
  Port %d
`, f.user, f.clientKey, f.knownHosts, filepath.Join(f.dir, "foreign"), target, maxPort(relay), maxPort(entry))
}

func maxPort(port uint16) uint16 {
	if port == 0 {
		return 22
	}
	return port
}

func (f *fixture) settings(port uint16) profile.Effective {
	return profile.Effective{
		Connection: profile.Connection{Host: "127.0.0.1", Port: port, User: f.user},
		Policy:     profile.DefaultPolicy(), Alias: "target", ConfigPath: f.configPath,
	}
}

func (f *fixture) start(t *testing.T, id profile.ID, eff profile.Effective) supervisor.Session {
	t.Helper()
	session, err := f.client.Start(context.Background(), id, eff)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	return session
}

func (f *fixture) assertClean(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(f.runtime)
	if err != nil || len(entries) != 0 {
		t.Fatalf("wanted an empty runtime directory, found %d entries (%v)", len(entries), err)
	}
	if _, err := os.Lstat(filepath.Join(f.dir, "foreign")); !os.IsNotExist(err) {
		t.Fatalf("source control socket was used: %v", err)
	}
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func unusedPort(t *testing.T) uint16 {
	t.Helper()
	listener := listen(t)
	port := portOf(listener)
	_ = listener.Close()
	return port
}

func portOf(listener net.Listener) uint16 {
	return uint16(listener.Addr().(*net.TCPAddr).Port)
}

func dialAddress(port uint16) string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
}

func echoServer(t *testing.T) string {
	t.Helper()
	listener := listen(t)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return listener.Addr().String()
}

func localForward(port uint16, target string) profile.Forward {
	forward, err := profile.ParseForward(profile.ForwardLocal, dialAddress(port)+" "+target)
	if err != nil {
		panic(err)
	}
	return forward
}

func assertAvailable(t *testing.T, port uint16) {
	t.Helper()
	listener, err := net.Listen("tcp4", dialAddress(port))
	if err != nil {
		t.Fatalf("expected released port %d: %v", port, err)
	}
	_ = listener.Close()
}

func assertTransfer(t *testing.T, port uint16) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", dialAddress(port), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	assertEcho(t, conn)
}

func assertEcho(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	const message = "loopback SSH"
	if _, err := io.WriteString(conn, message); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(message))
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != message {
		t.Fatalf("echo returned %q, %v", got, err)
	}
}

func keygen(t *testing.T, path string) {
	t.Helper()
	if output, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", path).CombinedOutput(); err != nil {
		t.Fatalf("generate synthetic key: %v (%s)", err, output)
	}
}

func TestManagerReconnectAndRestore(t *testing.T) {
	f := newFixture(t)
	destination := f.startServer(t, "")
	echo := echoServer(t)
	first, second := unusedPort(t), unusedPort(t)
	f.configPath = f.file("manager.conf", f.config(destination, 0, 0))
	store := profile.Store{Path: filepath.Join(f.dir, "state.json")}
	open := func() *supervisor.Manager {
		t.Helper()
		manager, err := supervisor.OpenManager(store, f.client, supervisor.RuntimeOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(manager.Close)
		return manager
	}
	m := open()
	preview, err := (profile.Importer{}).Preview(context.Background(), m.State(), f.configPath,
		profile.ImportOptions{Aliases: []string{"target"}, AllowMatchExec: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Apply(preview); err != nil {
		t.Fatal(err)
	}
	id := m.List()[0].Profile.ID
	edit := func(port uint16) {
		t.Helper()
		if err := m.Edit(id, "fixture", profile.Overrides{Forwards: &profile.ForwardSet{Items: []profile.Forward{localForward(port, echo)}}}); err != nil {
			t.Fatal(err)
		}
	}
	ready := func(port uint16) {
		t.Helper()
		end := time.Now().Add(10 * time.Second)
		for {
			view, err := m.Status(id)
			if err != nil {
				t.Fatal(err)
			}
			if view.Status.State == supervisor.StateRunning {
				assertTransfer(t, port)
				return
			}
			if !time.Now().Before(end) || view.Status.LastError != supervisor.FailureNone {
				t.Fatalf("manager startup: %+v", view.Status)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	edit(first)
	if err := m.SetDesired(id, true); err != nil {
		t.Fatal(err)
	}
	ready(first)
	edit(second)
	assertTransfer(t, first)
	assertAvailable(t, second)
	if err := m.Reconnect(id); err != nil {
		t.Fatal(err)
	}
	ready(second)
	assertAvailable(t, first)
	m.Close()
	assertAvailable(t, second)
	m = open()
	ready(second)
	if err := m.SetDesired(id, false); err != nil {
		t.Fatal(err)
	}
	assertAvailable(t, second)
	m.Close()
	m = open()
	v, err := m.Status(id)
	if err != nil || v.Status.State != supervisor.StateOff || v.Status.DesiredOn {
		t.Fatalf("off after restart: %+v, %v", v.Status, err)
	}
	f.assertClean(t)
}
