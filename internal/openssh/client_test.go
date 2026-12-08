package openssh

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mmgghh/ssh-proxy/internal/profile"
)

func TestPrivateAncestorsWithAppSandbox(t *testing.T) {
	androidData := t.TempDir()
	if err := os.Chmod(androidData, 0771); err != nil {
		t.Fatal(err)
	}
	sandbox := filepath.Join(androidData, "com.termux")
	runtimeDir := filepath.Join(sandbox, "files", "home", ".run")
	if err := os.MkdirAll(runtimeDir, 0700); err != nil {
		t.Fatal(err)
	}
	if !privateAncestors(runtimeDir, sandbox) {
		t.Fatal("an app-private runtime directory should work below Android's system-managed data directory")
	}
	if privateAncestors(runtimeDir, "") {
		t.Fatal("the Linux ancestor check should still reject a group-writable ancestor")
	}
	if err := os.Chmod(sandbox, 0770); err != nil {
		t.Fatal(err)
	}
	if privateAncestors(runtimeDir, sandbox) {
		t.Fatal("a group-writable app sandbox should be rejected")
	}
}

func TestPlannedCommandWithholdsNativeRouteValues(t *testing.T) {
	for _, tc := range []struct{ key, secret, marker string }{
		{"proxycommand", "proxy-helper --token private-value", "ProxyCommand=<redacted>"},
		{"proxyjump", "alice@private-bastion", "'<redacted>'"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			effective := profile.Effective{
				Connection: profile.Connection{Host: "fixture"},
				Options:    map[string][]string{tc.key: {tc.secret}},
			}
			args := masterArgs("/tmp/config", "/tmp/socket", effective)
			if !strings.Contains(strings.Join(args, " "), tc.secret) {
				t.Fatal("test fixture did not pass the native route to SSH")
			}
			commands := Client{}.PlannedCommands(effective)
			if len(commands) != 2 || !strings.Contains(commands[0], tc.marker) ||
				strings.Contains(strings.Join(commands, "\n"), tc.secret) {
				t.Fatalf("unexpected command view: %q", commands)
			}
		})
	}
}

func TestMasterArgsPreserveNativeConfigAndIdentity(t *testing.T) {
	binary, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("OpenSSH client unavailable")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "source config")
	identity := filepath.Join(dir, "alice's key")
	if err := os.WriteFile(identity, nil, 0600); err != nil {
		t.Fatal(err)
	}
	config := "Host fixture\n  HostName 127.0.0.1\n  Port 2222\n  User config-user\n" +
		"  IdentityFile ~/.ssh/inherited\n  IdentityAgent SSH_AUTH_SOCK\n  BatchMode no\n"
	if err := os.WriteFile(source, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name      string
		effective profile.Effective
		wantPort  string
		wantUser  string
	}{
		{"native destination", profile.Effective{
			Connection: profile.Connection{Host: "fixture"}, NativeDestination: true,
		}, "2222", "config-user"},
		{"pinned destination", profile.Effective{
			Connection: profile.Connection{Host: "127.0.0.1", Port: 2299, User: "cmd-user"}, Alias: "fixture",
		}, "2299", "cmd-user"},
	} {
		t.Run(test.name, func(t *testing.T) {
			effective := test.effective
			effective.ConfigPath = source
			effective.IdentityFile = identity
			effective.Policy = profile.DefaultPolicy()
			attempt := t.TempDir()
			config, err := prepareConfig(attempt, effective)
			if err != nil {
				t.Fatal(err)
			}
			args := masterArgs(config, filepath.Join(attempt, "s"), effective)
			output, err := exec.Command(binary, append([]string{"-G"}, args...)...).CombinedOutput()
			if err != nil {
				t.Fatalf("OpenSSH rejected master arguments: %v\n%s", err, output)
			}
			for _, want := range []string{
				"hostname 127.0.0.1", "port " + test.wantPort, "user " + test.wantUser,
				"identityfile " + identity, "identityfile ~/.ssh/inherited",
				"identityagent SSH_AUTH_SOCK", "batchmode yes",
			} {
				if !strings.Contains(string(output), "\n"+want+"\n") {
					t.Errorf("ssh -G didn't report %q", want)
				}
			}
		})
	}
}
