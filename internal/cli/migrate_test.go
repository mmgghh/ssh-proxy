package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mmgghh/ssh-proxy/internal/control"
	"github.com/mmgghh/ssh-proxy/internal/profile"
)

func TestMigrationPreviewUsesEffectiveArgvWithoutDaemon(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	path := filepath.Join(dir, "synthetic config")
	t.Setenv("SYNTHETIC_CONFIG", path)
	if err := os.WriteFile(path, []byte("Host fixture\n  HostName fixture.example.test\n  Match exec false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "busctl")
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
[ "$1 $2" = "--user --json=short" ] || exit 1
case "$3:$#" in
call:9)
  [ "$4 $5 $6 $7 $8" = "org.freedesktop.systemd1 /org/freedesktop/systemd1 org.freedesktop.systemd1.Manager LoadUnit s" ] || exit 1
  case "$9" in
    fixture.service) name=fixture_2eservice ;;
    fixture-watchdog.timer) name=fixture_2dwatchdog_2etimer ;;
    *) exit 1 ;;
  esac
  printf '{"type":"o","data":["/org/freedesktop/systemd1/unit/%s"]}\n' "$name" ;;
get-property:7)
  case "$7" in
    LoadState) echo '{"type":"s","data":"loaded"}' ;;
    ActiveState) echo '{"type":"s","data":"active"}' ;;
    UnitFileState) echo '{"type":"s","data":"enabled"}' ;;
    FragmentPath) echo '{"type":"s","data":"/fixture/old.service"}' ;;
    DropInPaths) echo '{"type":"as","data":["/fixture/override name.conf"]}' ;;
    User|Group) echo '{"type":"s","data":""}' ;;
    DynamicUser|NeedDaemonReload) echo '{"type":"b","data":false}' ;;
    Restart) echo '{"type":"s","data":"on-failure"}' ;;
    WorkingDirectory|RootDirectory|RootImage) echo '{"type":"s","data":""}' ;;
    EnvironmentFiles) echo '{"type":"a(sb)","data":[]}' ;;
    Environment|PassEnvironment|UnsetEnvironment|SupplementaryGroups|TriggeredBy) echo '{"type":"as","data":[]}' ;;
    PrivateNetwork) echo '{"type":"b","data":false}' ;;
    ExecStart) printf '{"type":"a(sasbttttuii)","data":[["/usr/bin/ssh",["ssh","-NT","-F","%s","-o","ServerAliveInterval 11","-oServerAliveCountMax=4","-D","127.0.0.1:1080","fixture"],false,0,0,0,0,0,0,0]]}\n' "$SYNTHETIC_CONFIG" ;;
    *) exit 1 ;;
  esac ;;
*) exit 1 ;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ss"), []byte("#!/bin/sh\nprintf 'LISTEN 0 128 127.0.0.1:1080 0.0.0.0:*\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "ssh-called")
	t.Setenv("SYNTHETIC_MARKER", marker)
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(`#!/bin/sh
[ "$*" = "-G -T -F $SYNTHETIC_CONFIG -- fixture" ] || exit 1
touch "$SYNTHETIC_MARKER"
printf 'hostname fixture.example.test\nuser fixture-user\nport 22\nserveraliveinterval 2\nserveralivecountmax 3\nlocalforward 11080 127.0.0.1:8080\n'
`), 0700); err != nil {
		t.Fatal(err)
	}
	for _, allow := range []bool{false, true} {
		var stdout, stderr bytes.Buffer
		client := control.Client{Path: filepath.Join(dir, "absent.sock")}
		args := []string{"migrate", "--unit", "fixture.service", "--watchdog", "fixture-watchdog.timer"}
		if allow {
			args = append(args, "--allow-match-exec")
		}
		if code := Run(context.Background(), client, args, &stdout, &stderr); code != 0 {
			t.Fatalf("migrate exit %d, stdout %q, stderr %q", code, &stdout, &stderr)
		}
		var result struct {
			Watchdogs []struct {
				Name        string
				ActiveState string `json:"active_state"`
			}
			Candidates []struct {
				Alias string
				Unit  struct {
					DropIns   []string                  `json:"drop_in_paths"`
					ExecStart []struct{ Argv []string } `json:"exec_start"`
				}
				BindingConflicts []struct {
					LiveListener *profile.Endpoint `json:"live_listener"`
				} `json:"binding_conflicts"`
				CommandForwards []profile.Forward `json:"command_forwards"`
				Overrides       *profile.Overrides
				NeedsApproval   bool `json:"needs_approval"`
			}
		}
		if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || len(result.Candidates) != 1 {
			t.Fatalf("preview: %v, %s", err, &stdout)
		}
		if len(result.Watchdogs) != 1 || result.Watchdogs[0].Name != "fixture-watchdog.timer" || result.Watchdogs[0].ActiveState != "active" {
			t.Fatalf("wrong watchdog: %s", &stdout)
		}
		c := result.Candidates[0]
		if c.Alias != "fixture" || len(c.Unit.DropIns) != 1 || c.Unit.DropIns[0] != "/fixture/override name.conf" ||
			len(c.Unit.ExecStart) != 1 || len(c.Unit.ExecStart[0].Argv) != 10 || c.Unit.ExecStart[0].Argv[3] != path ||
			len(c.CommandForwards) != 1 || c.CommandForwards[0].Kind != profile.ForwardDynamic ||
			c.CommandForwards[0].Listen.Port != 1080 || c.NeedsApproval == allow ||
			len(c.BindingConflicts) != 1 || c.BindingConflicts[0].LiveListener == nil || c.BindingConflicts[0].LiveListener.Port != 1080 {
			t.Fatalf("wrong candidate: %s", &stdout)
		}
		if allow {
			if c.Overrides == nil || c.Overrides.Policy == nil || c.Overrides.Policy.Keepalive.Count != 4 ||
				c.Overrides.Policy.Keepalive.Interval.Seconds() != 11 || len(c.Overrides.Forwards.Items) != 2 ||
				c.Overrides.Forwards.Items[0].Listen.Port != 11080 {
				t.Fatalf("wrong migration overrides: %s", &stdout)
			}
		} else if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("passive preview invoked SSH: %v", err)
		}
	}
}

func TestMigrationRejectsMissingUnit(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), control.Client{}, []string{"migrate"}, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "--unit") {
		t.Fatalf("migrate exit %d, stdout %q, stderr %q", code, &stdout, &stderr)
	}
}
