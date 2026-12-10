package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/control"
	"github.com/mmgghh/ssh-proxy/internal/openssh"
	"github.com/mmgghh/ssh-proxy/internal/profile"
	"github.com/mmgghh/ssh-proxy/internal/supervisor"
)

func TestProfileCommandsMatchLaunchedSSH(t *testing.T) {
	dir := cliStore(t)
	fake := filepath.Join(dir, "ssh")
	logPath := filepath.Join(dir, "argv")
	t.Setenv("PATH", dir)
	t.Setenv("SSH_PROXY_TEST_ARGV", logPath)
	const script = `#!/bin/sh
printf '%s\000' "$0" "$@" >> "$SSH_PROXY_TEST_ARGV"
printf '\n' >> "$SSH_PROXY_TEST_ARGV"
if [ "$5" = "-N" ]; then exec /bin/sleep 30; fi
if [ "$6" = forward ] && [ "${12}" = '0:localhost:3000' ]; then echo 40001; fi
`
	// The fake master stays open while the test provides its Unix socket.
	if err := os.WriteFile(fake, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	client, _ := registrationClient(t, dir)
	const name = "Work tunnel"
	identity := filepath.Join(dir, "key files", "Alice's  key")
	runCLI(t, client, 0, "register", "--name", name, "--", "ssh", "-NT", "-J", "bastion",
		"-i", identity, "-L", "8080:localhost:80", "-R", "0:localhost:3000", "-D", "1080", "workhost")
	planned := runCLI(t, client, 0, "status", "--text", name)
	if !strings.Contains(planned, "Planned SSH commands") || !strings.Contains(planned, "<generated-config>") ||
		!strings.Contains(planned, "<control-socket>") || !strings.Contains(planned, "Alice'\\''s  key") ||
		!strings.Contains(planned, " -J bastion ") || !strings.Contains(planned, " -D 1080 ") {
		t.Fatalf("incomplete planned commands: %s", planned)
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("showing planned commands launched SSH: %v", err)
	}
	if text := runCLI(t, client, 0, "list", "--text"); !strings.Contains(text, name) || !strings.Contains(text, "off") {
		t.Fatalf("unexpected list: %s", text)
	}

	runCLI(t, client, 0, "on", name)
	readArgv := func() []string {
		data, _ := os.ReadFile(logPath)
		return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	}
	wait := func(ready func() bool) {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
			if ready() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("timed out waiting for SSH startup")
	}
	wait(func() bool { return len(strings.Split(readArgv()[0], "\x00")) > 5 })
	socketPath := strings.Split(readArgv()[0], "\x00")[4]
	fakeSocket, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer fakeSocket.Close()
	wait(func() bool {
		view, err := client.Resolve(context.Background(), name)
		return err == nil && view.Status.State == supervisor.StateRunning
	})

	active := runCLI(t, client, 0, "status", "--text", name)
	if !strings.Contains(active, "Recorded SSH commands") || !strings.Contains(active, socketPath) ||
		strings.Contains(active, "<control-socket>") {
		t.Fatalf("incomplete recorded commands: %s", active)
	}
	var shown []string
	for _, line := range strings.Split(active, "\n") {
		if !strings.HasPrefix(line, fake+" ") {
			continue
		}
		unquoted, err := exec.Command("/bin/sh", "-c", "set -- "+line+"; printf '%s\\000' \"$@\"").Output()
		if err != nil {
			t.Fatal(err)
		}
		shown = append(shown, string(unquoted))
	}
	if launched := readArgv(); len(launched) != 5 || !reflect.DeepEqual(shown, launched) {
		t.Fatalf("shown argv = %q; launched argv = %q", shown, launched)
	}
	runCLI(t, client, 0, "off", name)
	if off := runCLI(t, client, 0, "status", "--text", name); !strings.Contains(off, socketPath) ||
		!strings.Contains(off, "Observed  off") {
		t.Fatalf("expected recorded command from the stopped attempt: %s", off)
	}
	if err := os.Rename(fake, fake+".saved"); err != nil {
		t.Fatal(err)
	}
	runCLI(t, client, 0, "on", name)
	wait(func() bool {
		view, err := client.Resolve(context.Background(), name)
		return err == nil && view.Status.LastError == supervisor.FailureConfiguration
	})
	if failed := runCLI(t, client, 0, "status", "--text", name); strings.Contains(failed, socketPath) ||
		!strings.Contains(failed, "Planned SSH commands") {
		t.Fatalf("a failed attempt without a launch reported stale commands: %s", failed)
	}
}

func TestRunImportAndRefreshWithApply(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("OpenSSH client unavailable")
	}
	dir := cliStore(t)
	client, store := registrationClient(t, dir)
	config := filepath.Join(dir, "fixture.conf")
	marker := filepath.Join(dir, "match-ran")
	writeConfig := func(contents string) {
		t.Helper()
		if err := os.WriteFile(config, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const fixture = "Host fixture\n  HostName 127.0.0.1\n"
	writeConfig("Match exec \"touch " + marker + "\"\n" + fixture + "  Port 2201\n")

	blocked := runCLI(t, client, 1, "import", "--config", config, "--apply")
	if !strings.Contains(blocked, `"needs_approval": true`) ||
		!strings.Contains(blocked, `"Name": "fixture"`) ||
		!strings.Contains(blocked, "requires --allow-match-exec") {
		t.Fatalf("blocked import output = %q", blocked)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("import without resolution consent ran Match exec: %v", err)
	}
	if state, err := store.Load(); err != nil || len(state.Profiles) != 0 {
		t.Fatalf("blocked import changed state: %+v, %v", state, err)
	}

	run := func(command string, wantKind profile.ImportKind, wantPort uint16) profile.ID {
		t.Helper()
		output := runCLI(t, client, 0, command, "--config", config, "--allow-match-exec", "--apply")
		var review control.Preview
		if err := json.Unmarshal([]byte(output), &review); err != nil || review.Token != "" ||
			len(review.Changes) != 1 || review.Changes[0].Kind != wantKind {
			t.Fatalf("%s output = %q, %v", command, output, err)
		}
		state, err := store.Load()
		if err != nil || len(state.Profiles) != 1 || state.Profiles[0].Effective().Connection.Port != wantPort {
			t.Fatalf("stored profiles after %s = %+v, %v", command, state, err)
		}
		return state.Profiles[0].ID
	}
	imported := run("import", profile.ImportAdded, 2201)
	writeConfig(fixture + "  Port 2202\n")
	if id := run("refresh", profile.ImportUpdated, 2202); id != imported {
		t.Fatalf("refresh changed profile ID from %s to %s", imported, id)
	}

	writeConfig(fixture + "  Port 2203\n")
	var stderr bytes.Buffer
	// Change the accepted baseline after review and before the first apply.
	reviewOutput := previewWriter(func(review []byte) (int, error) {
		var preview control.Preview
		if err := json.Unmarshal(review, &preview); err != nil || len(preview.Changes) != 1 ||
			preview.Changes[0].Baseline == nil || preview.Changes[0].Baseline.Connection.Port != 2203 {
			t.Fatalf("stale refresh review = %s, %v", review, err)
		}
		writeConfig(fixture + "  Port 2204\n")
		run("refresh", profile.ImportUpdated, 2204)
		return len(review), nil
	})
	args := []string{"refresh", "--config", config, "--allow-match-exec", "--apply"}
	if code := Run(context.Background(), client, args, reviewOutput, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), profile.ErrImportStale.Error()) {
		t.Fatalf("stale refresh exited %d (stderr %q)", code, stderr.String())
	}
	if state, err := store.Load(); err != nil || len(state.Profiles) != 1 ||
		state.Profiles[0].Effective().Connection.Port != 2204 {
		t.Fatalf("stale refresh changed state: %+v, %v", state, err)
	}

	runCLI(t, client, 0, "register", "--name", "collision", "--host", "127.0.0.1")
	before, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	writeConfig(fixture + "  Port 2205\nHost new-alias\n  HostName 127.0.0.1\nHost collision\n  HostName 127.0.0.1\n")
	output := runCLI(t, client, 1, "refresh", "--config", config, "--allow-match-exec", "--apply")
	if !strings.Contains(output, "collision") || !strings.Contains(output, "preview cannot be applied") {
		t.Fatalf("conflicting refresh output = %q", output)
	}
	if after, err := store.Load(); err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("conflicting refresh changed state: %+v, %v", after, err)
	}
}

type previewWriter func([]byte) (int, error)

func (write previewWriter) Write(data []byte) (int, error) { return write(data) }

func TestRunLocalErrors(t *testing.T) {
	client := control.Client{Path: filepath.Join(t.TempDir(), "absent.sock")}
	for _, test := range []struct {
		name string
		args []string
		code int
		want string
	}{
		{"help", []string{"--help"}, 0, "register"},
		{"command help", []string{"edit", "--help"}, 0, "--name"},
		{"daemon unavailable", []string{"list"}, 1, "absent.sock"},
		{"list format conflict", []string{"list", "--text", "--json"}, 2, "mutually exclusive"},
		{"status format conflict", []string{"status", "--json", "--text", "example"}, 2, "mutually exclusive"},
		{"invalid flag", []string{"register", "--not-a-flag"}, 2, "not-a-flag"},
		{"invalid port", []string{"register", "--host", "example.test", "--name", "example", "--port", "65536"}, 2, "port"},
		{"invalid forward", []string{"register", "--host", "example.test", "--name", "example", "-L", "8080"}, 2, "target"},
		{"missing selector", []string{"on"}, 2, "PROFILE"},
		{"invalid overrides", []string{"edit", "Original / Fixture", "--overrides", `{"rout":{}}`}, 2, "rout"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := Run(context.Background(), client, test.args, &stdout, &stderr); code != test.code {
				t.Fatalf("exit code %d, want %d (stdout %q, stderr %q)", code, test.code, stdout.String(), stderr.String())
			}
			output := stderr.String()
			if test.code == 0 {
				output = stdout.String()
			}
			if !strings.Contains(output, test.want) {
				t.Fatalf("output %q does not contain %q", output, test.want)
			}
		})
	}
}

func TestListOutputFormats(t *testing.T) {
	first := control.View{
		ID: "example", Name: "Work tunnel", Alias: "work",
		Status: supervisor.Status{
			DesiredOn: true, State: supervisor.StateBackoff,
			Health: supervisor.HealthUnknown, LastError: supervisor.FailureForward,
		},
		Forwards: []profile.Forward{
			{Kind: profile.ForwardLocal, Listen: profile.Endpoint{Host: "::1", Port: 8080}, Target: &profile.Endpoint{Host: "app.example", Port: 80}},
			{Kind: profile.ForwardRemote, Listen: profile.Endpoint{Port: 0}, Target: &profile.Endpoint{Host: "localhost", Port: 3000}},
			{Kind: profile.ForwardDynamic, Listen: profile.Endpoint{Host: "*", Port: 1080}},
			{Kind: profile.ForwardRemote, Listen: profile.Endpoint{Port: 1081}},
		},
	}
	client := socketClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/profiles" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		writeResponse(t, w, []control.View{first, {
			ID: "empty", Name: "Empty", Status: supervisor.Status{State: supervisor.StateOff, Health: supervisor.HealthDisabled},
		}})
	}))
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), client, []string{"list", "--json"}, &stdout, &stderr); code != 0 || stderr.Len() != 0 {
		t.Fatalf("list --json exited %d, stderr %q", code, stderr.String())
	}
	if plain := runCLI(t, client, 0, "list"); stdout.String() != plain {
		t.Fatalf("explicit JSON differs from the default: %s", stdout.String())
	}
	var views []control.View
	if err := json.Unmarshal(stdout.Bytes(), &views); err != nil || len(views) != 2 || !reflect.DeepEqual(views[0], first) {
		t.Fatalf("JSON profile views = %+v, %v", views, err)
	}
	table := runCLI(t, client, 0, "list", "--text")
	lines := strings.Split(strings.TrimSpace(table), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected one line per profile: %s", table)
	}
	for _, want := range []string{"HEALTH", "LAST ERROR", "FORWARDS"} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("table is missing %q: %s", want, table)
		}
	}
	for _, want := range []string{"unknown", "forward", "local [::1]:8080 -> app.example:80",
		"remote 0 -> localhost:3000", "dynamic *:1080 (SOCKS)", "remote 1081 (SOCKS)"} {
		if !strings.Contains(lines[1], want) {
			t.Errorf("profile row is missing %q: %s", want, lines[1])
		}
	}
	if want := []string{"Empty", "-", "off", "off", "disabled", "-", "empty", "-"}; !reflect.DeepEqual(strings.Fields(lines[2]), want) {
		t.Errorf("empty profile row = %q, want columns %v", lines[2], want)
	}
}

func TestListJSONEmpty(t *testing.T) {
	client := socketClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeResponse(t, w, nil)
	}))
	if got := runCLI(t, client, 0, "list", "--json"); got != "[]\n" {
		t.Fatalf("empty JSON list = %q, want an empty array", got)
	}
}

func TestRunUsesSocketForUpdatesAndDiagnostics(t *testing.T) {
	view := control.View{
		ID: "example", Name: "Original / Fixture", Alias: "openssh-alias", Revision: "reviewed",
		Status:    supervisor.Status{ID: "example", State: supervisor.StateFailed, LastError: supervisor.FailureForward},
		Overrides: profile.Overrides{Route: profile.Route{Mode: profile.RouteDirect}},
	}
	client := socketClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/profiles":
			var req struct {
				Name       string             `json:"name"`
				Connection profile.Connection `json:"connection"`
				Overrides  profile.Overrides  `json:"overrides"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name != "Original" || req.Connection.Host != "example.test" || req.Connection.Port != 2222 || req.Overrides.Forwards == nil || len(req.Overrides.Forwards.Items) != 1 || req.Overrides.Forwards.Items[0].Kind != profile.ForwardDynamic {
				t.Errorf("register request = %+v, %v", req, err)
			}
			writeResponse(t, w, view)
		case "GET /v1/profile-selector":
			if selector := r.URL.Query().Get("profile"); selector != string(view.ID) && selector != view.Name && selector != view.Alias {
				t.Errorf("unexpected profile selector %q", selector)
			}
			writeResponse(t, w, view)
		case "PUT /v1/profiles/example":
			var req struct {
				Revision  string            `json:"revision"`
				Name      string            `json:"name"`
				Overrides profile.Overrides `json:"overrides"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name != "Renamed" || req.Revision != view.Revision || req.Overrides.Route.Mode != profile.RouteDirect {
				t.Errorf("rename request = %+v, %v", req, err)
			}
			w.WriteHeader(http.StatusNoContent)
		case "GET /v1/profiles":
			writeResponse(t, w, []control.View{view})
		case "GET /v1/profiles/example":
			writeResponse(t, w, view)
		case "POST /v1/profiles/example/on", "POST /v1/profiles/example/off", "DELETE /v1/profiles/example":
			w.WriteHeader(http.StatusNoContent)
		case "POST /v1/profiles/example/reconnect":
			w.WriteHeader(http.StatusBadRequest)
			writeResponse(t, w, map[string]string{"error": "profile is off"})
		case "GET /v1/profiles/example/history":
			writeResponse(t, w, []supervisor.Event{{State: supervisor.StateFailed, Failure: supervisor.FailureForward}})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	for _, test := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"register", "--name", "Original", "--host", "example.test", "--port", "02222", "-D", "9000"}, 0, `"id": "example"`},
		{[]string{"edit", "example", "--name", "Renamed"}, 0, "updated"},
		{[]string{"list"}, 0, `"name": "Original / Fixture"`},
		{[]string{"status", "Original / Fixture"}, 0, `"last_error": "forward"`},
		{[]string{"status", "--json", "example"}, 0, `"last_error": "forward"`},
		{[]string{"history", "openssh-alias"}, 0, `"failure": "forward"`},
		{[]string{"on", "Original / Fixture"}, 0, "accepted"},
		{[]string{"off", "openssh-alias"}, 0, "accepted"},
		{[]string{"delete", "Original / Fixture"}, 0, "deleted"},
		{[]string{"reconnect", "example"}, 1, "profile is off"},
	} {
		var stdout, stderr bytes.Buffer
		if code := Run(context.Background(), client, test.args, &stdout, &stderr); code != test.code {
			t.Fatalf("%v exited %d, want %d (stdout %q, stderr %q)", test.args, code, test.code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String()+stderr.String(), test.want) {
			t.Fatalf("%v output %q, want %q", test.args, stdout.String()+stderr.String(), test.want)
		}
	}
}

func TestRunRefreshPreviewAndApply(t *testing.T) {
	client := socketClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/preview":
			var req struct {
				ConfigPath     string   `json:"config_path"`
				Aliases        []string `json:"aliases"`
				Refresh        bool     `json:"refresh"`
				AllowMatchExec bool     `json:"allow_match_exec"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !filepath.IsAbs(req.ConfigPath) || filepath.Base(req.ConfigPath) != "fixture.conf" || len(req.Aliases) != 1 || req.Aliases[0] != "fixture" {
				t.Errorf("preview request = %+v, %v", req, err)
			}
			if !req.AllowMatchExec {
				writeResponse(t, w, control.Preview{NeedsApproval: true})
				return
			}
			if !req.Refresh {
				writeResponse(t, w, control.Preview{Changes: []profile.ImportChange{{Alias: "fixture", Kind: profile.ImportUnresolved}}})
				return
			}
			writeResponse(t, w, control.Preview{Token: "accepted-token"})
		case "/v1/apply":
			var req struct {
				Token string `json:"token"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Token != "accepted-token" {
				t.Errorf("apply request = %+v, %v", req, err)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	var stdout, stderr bytes.Buffer
	args := []string{"refresh", "--config", "fixture.conf", "--alias", "fixture"}
	if code := Run(context.Background(), client, args, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), `"needs_approval": true`) {
		t.Fatalf("passive preview exited %d (stdout %q, stderr %q)", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	if code := Run(context.Background(), client, append(args, "--allow-match-exec"), &stdout, &stderr); code != 0 {
		t.Fatalf("resolved preview exited %d (stderr %q)", code, stderr.String())
	}
	var preview control.Preview
	if err := json.Unmarshal(stdout.Bytes(), &preview); err != nil || preview.Token != "accepted-token" {
		t.Fatalf("preview output = %q, %v", stdout.String(), err)
	}
	stdout.Reset()
	if code := Run(context.Background(), client, []string{"apply", preview.Token}, &stdout, &stderr); code != 0 {
		t.Fatalf("apply exited %d (stderr %q)", code, stderr.String())
	}
	stdout.Reset()
	args = []string{"import", "--config", "fixture.conf", "--alias", "fixture", "--allow-match-exec"}
	if code := Run(context.Background(), client, args, &stdout, &stderr); code != 1 || !strings.Contains(stdout.String(), `"kind": "unresolved"`) || !strings.Contains(stderr.String(), "preview cannot be applied") {
		t.Fatalf("unresolved import exited %d (stdout %q, stderr %q)", code, stdout.String(), stderr.String())
	}
}

func TestIdentityOverrideEdits(t *testing.T) {
	path, err := filepath.Abs("key files/alice's key")
	if err != nil {
		t.Fatal(err)
	}
	dir := cliStore(t)
	client, store := registrationClient(t, dir)
	runCLI(t, client, 0, "register", "--name", "identity", "--host", "127.0.0.1", "-i", "key files/alice's key")
	runCLI(t, client, 0, "edit", "identity", "--name", "renamed")
	state, err := store.Load()
	if err != nil || len(state.Profiles) != 1 {
		t.Fatalf("reload = %+v, %v", state, err)
	}
	if raw, _ := json.Marshal(state.Profiles[0].Overrides); !bytes.Contains(raw, []byte(`"identity_file":"`+path+`"`)) {
		t.Fatalf("overrides after rename = %s, want identity path %q", raw, path)
	}
	runCLI(t, client, 0, "edit", "renamed", "--identity-file", "")
	state, err = store.Load()
	if err != nil || len(state.Profiles) != 1 {
		t.Fatalf("reload after clearing identity = %+v, %v", state, err)
	}
	if raw, _ := json.Marshal(state.Profiles[0].Overrides); bytes.Contains(raw, []byte(`"identity_file"`)) {
		t.Fatalf("overrides after clearing identity = %s", raw)
	}
}

func TestRegisterSSHCommand(t *testing.T) {
	dir := cliStore(t)
	client, store := registrationClient(t, dir)
	t.Setenv("HOME", dir)
	runCLI(t, client, 0, "register", "--name", "mixed", "--", "ssh", "-NT",
		"-J", "jump-a,op@[::1]:2223", "-p2201", "-l", "operator", "-i", "~/key files/id_ed25519",
		"-L8080:localhost:80", "-R", "[::1]:0:[2001:db8::1]:3000", "-D", "1080", "-R0",
		"-L", "127.0.0.1:8081:localhost:81", "-D[::1]:1081",
		"-oServerAliveCountMax=4", "-o", "ServerAliveInterval 12", "other@server.test")
	state, err := store.Load()
	if err != nil || len(state.Profiles) != 1 {
		t.Fatalf("reload = %+v, %v", state, err)
	}
	p := state.Profiles[0]
	effective := p.Effective()
	if p.DesiredOn || effective.Connection != (profile.Connection{Host: "server.test", User: "operator", Port: 2201}) ||
		effective.IdentityFile != filepath.Join(dir, "key files", "id_ed25519") ||
		effective.Policy.Keepalive != (profile.KeepalivePolicy{Interval: 12 * time.Second, Count: 4}) {
		t.Fatalf("stored profile = %+v, effective = %+v", p, effective)
	}
	if want := (profile.Route{Mode: profile.RouteJump, Jumps: []profile.Connection{{Host: "jump-a"}, {Host: "::1", User: "op", Port: 2223}}}); !reflect.DeepEqual(effective.Route, want) {
		t.Fatalf("route = %+v, want %+v", effective.Route, want)
	}
	want := []profile.Forward{
		{Kind: profile.ForwardLocal, Listen: profile.Endpoint{Port: 8080}, Target: &profile.Endpoint{Host: "localhost", Port: 80}},
		{Kind: profile.ForwardRemote, Listen: profile.Endpoint{Host: "::1", Port: 0}, Target: &profile.Endpoint{Host: "2001:db8::1", Port: 3000}},
		{Kind: profile.ForwardDynamic, Listen: profile.Endpoint{Port: 1080}},
		{Kind: profile.ForwardRemote, Listen: profile.Endpoint{Port: 0}},
		{Kind: profile.ForwardLocal, Listen: profile.Endpoint{Host: "127.0.0.1", Port: 8081}, Target: &profile.Endpoint{Host: "localhost", Port: 81}},
		{Kind: profile.ForwardDynamic, Listen: profile.Endpoint{Host: "::1", Port: 1081}},
	}
	if !reflect.DeepEqual(effective.Forwards, want) {
		t.Fatalf("forwards = %#v, want %#v", effective.Forwards, want)
	}
	runCLI(t, client, 0, "register", "--name", "simple", "--", "ssh", "-J", "x", "-D", "1080", "z")
	state, err = store.Load()
	if err != nil || len(state.Profiles) != 2 {
		t.Fatalf("reload simple = %+v, %v", state, err)
	}
	if got := state.Profiles[1].Effective().Policy.Keepalive; got != (profile.KeepalivePolicy{Interval: 15 * time.Second, Count: 2}) {
		t.Fatalf("simple registration keepalive = %+v", got)
	}
}

func TestRegisterRejectsInvalidSSHCommands(t *testing.T) {
	dir := cliStore(t)
	client, store := registrationClient(t, dir)
	for _, args := range [][]string{
		{"--name", "invalid", "ssh", "host"},
		{"--name", "invalid", "--host", "another", "--", "ssh", "host"},
		{"--name", "invalid", "--"},
		{"--name", "invalid", "--", "not-ssh", "host"},
		{"--name", "invalid", "--", "ssh", "-i"},
		{"--name", "invalid", "--", "ssh", "-i", "", "host"},
		{"--name", "invalid", "--", "ssh", "-p", "-NT", "host"},
		{"--name", "invalid", "--", "ssh", "-l", "", "host"},
		{"--name", "invalid", "--", "ssh", "-F", "config", "host"},
		{"--name", "invalid", "--", "ssh", "-o", "ProxyCommand=anything", "host"},
		{"--name", "invalid", "--", "ssh", "-o", "ServerAliveInterval=-1", "host"},
		{"--name", "invalid", "--", "ssh", "-R", "/tmp/ssh.sock:localhost:80", "host"},
		{"--name", "invalid", "--", "ssh", "-R", "0:socks:0", "host"},
		{"--name", "invalid", "--", "ssh", "host", "true"},
		{"--name", "invalid", "--", "ssh", "user@"},
		{"--name", "invalid", "--", "ssh", "@host"},
	} {
		runCLI(t, client, 2, append([]string{"register"}, args...)...)
	}
	if state, err := store.Load(); err != nil || len(state.Profiles) != 0 {
		t.Fatalf("rejected commands changed store: %+v, %v", state, err)
	}
}

func TestRegisterSSHAliasRequiresConsentForResolution(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("OpenSSH client unavailable")
	}
	dir := cliStore(t)
	client, store := registrationClient(t, dir)
	config, marker := filepath.Join(dir, "fixture.conf"), filepath.Join(dir, "match-ran")
	contents := "Match exec \"touch " + marker + "\"\n" +
		"Host fixture\n  HostName 127.0.0.1\n  Port 2222\n  User config-user\n  ServerAliveCountMax 7\n"
	if err := os.WriteFile(config, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, client, 2, "register", "--name", "alias", "--config", config, "--", "ssh", "-N", "fixture")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("registration without consent ran Match exec: %v", err)
	}
	runCLI(t, client, 0, "register", "--name", "alias", "--config", config, "--allow-match-exec",
		"--", "ssh", "-T", "-o", "ServerAliveInterval=19", "-l", "cmd-user", "fixture")
	state, err := store.Load()
	if err != nil || len(state.Profiles) != 1 {
		t.Fatalf("reload = %+v, %v", state, err)
	}
	e := state.Profiles[0].Effective()
	if e.Alias != "fixture" || e.ConfigPath != config ||
		e.Connection != (profile.Connection{Host: "127.0.0.1", Port: 2222, User: "cmd-user"}) ||
		e.Policy.Keepalive != (profile.KeepalivePolicy{Interval: 19 * time.Second, Count: 7}) {
		t.Fatalf("resolved alias = %+v", e)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("approved resolution did not run Match exec: %v", err)
	}
}

func TestRegisterSSHAliasUsesDefaultKeepaliveWhenConfigIsSilent(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("OpenSSH client unavailable")
	}
	dir := cliStore(t)
	client, store := registrationClient(t, dir)
	config := filepath.Join(dir, "fixture.conf")
	if err := os.WriteFile(config, []byte("Host fixture\n  HostName 127.0.0.1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, client, 0, "register", "--name", "default", "--config", config, "--allow-match-exec", "--", "ssh", "fixture")
	runCLI(t, client, 0, "register", "--name", "disabled", "--config", config, "--allow-match-exec", "--", "ssh", "-o", "ServerAliveInterval=0", "fixture")
	state, err := store.Load()
	if err != nil || len(state.Profiles) != 2 {
		t.Fatalf("registered profiles = %+v, %v", state, err)
	}
	if got := state.Profiles[0].Effective().Policy.Keepalive; got != (profile.KeepalivePolicy{Interval: 15 * time.Second, Count: 2}) {
		t.Fatalf("unconfigured alias keepalive = %+v", got)
	}
	if got := state.Profiles[1].Effective().Policy.Keepalive; got != (profile.KeepalivePolicy{Interval: 0, Count: 2}) {
		t.Fatalf("explicit command keepalive = %+v", got)
	}
}

func cliStore(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ssh-proxy-cli-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func registrationClient(t *testing.T, dir string) (control.Client, profile.Store) {
	t.Helper()
	path := filepath.Join(dir, "control.sock")
	socket, err := control.Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { socket.Close() })
	store := profile.Store{Path: filepath.Join(dir, "state.json")}
	manager, err := supervisor.OpenManager(store, openssh.Client{RuntimeDir: dir}, supervisor.RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- (control.Server{Manager: manager}).Serve(ctx, socket) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serve: %v", err)
		}
	})
	return control.Client{Path: path}, store
}

func runCLI(t *testing.T, client control.Client, wantCode int, args ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), client, args, &stdout, &stderr); code != wantCode {
		t.Fatalf("%v exited %d, want %d (stdout %q, stderr %q)", args, code, wantCode, stdout.String(), stderr.String())
	}
	return stdout.String() + stderr.String()
}

func socketClient(t *testing.T, handler http.Handler) control.Client {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ctl.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	return control.Client{Path: path}
}

func writeResponse(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Error(err)
	}
}
