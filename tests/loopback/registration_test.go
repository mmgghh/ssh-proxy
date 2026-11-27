//go:build integration && linux

package loopback

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/control"
	"github.com/mmgghh/ssh-proxy/internal/supervisor"
)

func TestRegisteredSSHIdentityTunnelDeletionSurvivesRestart(t *testing.T) {
	f := newFixture(t)
	target := f.startServer(t, "")
	echo := echoServer(t)
	socksListener, localListener := listen(t), listen(t)
	socks, local := portOf(socksListener), portOf(localListener)
	_ = socksListener.Close()
	_ = localListener.Close()
	key := filepath.Join(f.dir, "user's identity")
	if err := os.Rename(f.clientKey, key); err != nil {
		t.Fatal(err)
	}
	// The server authorizes only f.clientKey. The client config supplies
	// trust settings and disables the agent, leaving -i to select the key.
	config := f.file("identity.conf", fmt.Sprintf(`Host *
  IdentityFile none
  IdentitiesOnly yes
  IdentityAgent none
  UserKnownHostsFile %q
  GlobalKnownHostsFile none
  StrictHostKeyChecking yes
`, f.knownHosts))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	cli := newLoopbackCLI(t, ctx, f)
	stop := cli.startDaemon()
	const name = "identity tunnel"
	var registered control.View
	if err := json.Unmarshal(cli.run("register", "--name", name, "--config", config, "--allow-match-exec",
		"--", "ssh", "-NT", "-J", "none", "-p", fmt.Sprint(target), "-i", key,
		"-L", dialAddress(local)+":"+echo, "-R", "0:"+echo, "-D", dialAddress(socks), f.user+"@127.0.0.1"), &registered); err != nil {
		t.Fatal(err)
	}
	if registered.ID == "" || registered.Name != name || registered.Status.DesiredOn || registered.Status.State != supervisor.StateOff {
		t.Fatalf("registered profile should start off: %+v", registered)
	}
	assertAvailable(t, socks)
	assertAvailable(t, local)
	if got := f.acceptedConnections(t, target); got != 0 {
		t.Fatalf("register triggered %d public-key authentications", got)
	}

	cli.run("on", name)
	var status control.View
	waitFor(t, "registered SSH tunnel running", func() bool {
		if err := json.Unmarshal(cli.run("status", name), &status); err != nil {
			t.Fatal(err)
		}
		if status.Status.LastError != supervisor.FailureNone {
			t.Fatalf("registered tunnel startup: %+v", status.Status)
		}
		return status.Status.DesiredOn && status.Status.State == supervisor.StateRunning
	})
	assertSOCKSTransfer(t, socks, echo)
	assertTransfer(t, local)
	if remote := status.AllocatedPorts[1]; remote == 0 {
		t.Fatal("the remote forward did not publish its allocated port")
	} else {
		assertTransfer(t, remote)
	}
	if got := f.acceptedConnections(t, target); got != 1 {
		t.Fatalf("server accepted %d public-key authentications, want 1", got)
	}
	t.Run("dashboard commands", func(t *testing.T) {
		if status.SSHCommands == nil || !status.SSHCommands.Recorded || len(status.SSHCommands.Commands) != 5 ||
			!strings.Contains(status.SSHCommands.Commands[0], `user'\''s identity`) {
			t.Fatalf("unexpected recorded commands: %+v", status.SSHCommands)
		}
		screen := startWideDashboard(t, ctx, cli.binary, 300)
		screen.expect(name)
		screen.keys("d")
		screen.expect("Recorded SSH commands")
		for _, command := range status.SSHCommands.Commands {
			screen.expect(command)
		}
		screen.keys("q")
		screen.finish()
	})

	cli.run("delete", name)
	assertAvailable(t, socks)
	assertAvailable(t, local)
	assertDeleted := func() {
		t.Helper()
		var views []control.View
		if err := json.Unmarshal(cli.run("list"), &views); err != nil || len(views) != 0 {
			t.Fatalf("wanted an empty profile list after deletion, got %+v (%v)", views, err)
		}
	}
	assertDeleted()
	stop()
	cli.startDaemon()
	assertDeleted()
	assertAvailable(t, socks)
	assertAvailable(t, local)
}
