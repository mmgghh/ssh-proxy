package sshconfig

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDiscoverReportsLiteralAliasesInIncludeOrder(t *testing.T) {
	config := copyFixture(t)
	got, err := Discover(config)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, alias := range got.Aliases {
		names = append(names, alias.Name)
	}
	if want := []string{"from-nested", "demo-alt", "demo", "demo-blocked", "unrelated"}; !reflect.DeepEqual(names, want) {
		t.Errorf("literal aliases = %v, want %v", names, want)
	}
	if got.MayExecute || len(got.Diagnostics) != 2 {
		t.Errorf("unexpected discovery notices: %+v", got)
	}
	for _, alias := range got.Aliases {
		want := alias.Name == "demo-blocked" || alias.Name == "unrelated"
		if alias.Conditional != want {
			t.Errorf("alias %q conditional = %t, want %t", alias.Name, alias.Conditional, want)
		}
	}
	if got.Aliases[0].Path != filepath.Join(filepath.Dir(config), "nested.conf") || got.Aliases[0].Line != 1 {
		t.Errorf("nested alias source = %+v", got.Aliases[0])
	}
}

func TestDiscoverWarnsAboutMatchExecWithoutRunningIt(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "marker")
	config := filepath.Join(root, "config")
	writeConfig(t, config, "Match originalhost review !exec \"touch "+marker+"\"\n    Include "+root+"/conditional.conf\n")
	writeConfig(t, filepath.Join(root, "conditional.conf"), "Host review\n")
	got, err := Discover(config)
	if err != nil {
		t.Fatal(err)
	}
	if !got.MayExecute || len(got.Diagnostics) == 0 || len(got.Aliases) != 1 {
		t.Errorf("conditional discovery = %+v", got)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("Match exec marker should be absent, stat err = %v", err)
	}
}

func TestDiscoverErrorsOnIncompleteIncludeScan(t *testing.T) {
	tests := []struct {
		name    string
		include string
		files   map[string]string
	}{
		{"cycle", "config", nil},
		{"directory", "not-config", map[string]string{"not-config/child": "Host known\n"}},
		{"malformed quote", "\"unterminated", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			config := filepath.Join(root, "config")
			for name, content := range tt.files {
				writeConfig(t, filepath.Join(root, name), content)
			}
			writeConfig(t, config, "Host known\nInclude "+filepath.Join(root, tt.include)+"\n")
			if _, err := Discover(config); err == nil {
				t.Fatal("expected an incomplete discovery error")
			}
		})
	}
}

func TestResolveEffectiveOptions(t *testing.T) {
	binary, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("OpenSSH client unavailable")
	}
	config := copyFixture(t)
	tests := []struct {
		alias string
		want  map[string][]string
	}{
		{"demo", map[string][]string{
			"hostname":       {"demo.example.invalid"},
			"user":           {"conditional-user"},
			"port":           {"24999"},
			"loglevel":       {"ERROR"},
			"proxycommand":   {`fixture-proxy --target "%h:%p"`},
			"identityfile":   {"~/.ssh/fixture identity", "~/.ssh/fixture_secondary"},
			"localforward":   {"[127.0.0.1]:24120 [127.0.0.1]:18001", "[::1]:24121 [::1]:18002"},
			"remoteforward":  {"[127.0.0.1]:24122 [127.0.0.1]:18003", "24125 [socks]:0"},
			"dynamicforward": {"[127.0.0.1]:24123", "24124"},
		}},
		{"demo-alt", map[string][]string{
			"hostname":    {"demo-alt.example.invalid"},
			"user":        {"first-default"},
			"port":        {"24100"},
			"compression": {"yes"},
		}},
		{"unrelated", map[string][]string{
			"hostname": {"unrelated"},
			"port":     {"24199"},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.alias, func(t *testing.T) {
			got, err := (Resolver{Binary: binary}).Resolve(context.Background(), config, tt.alias)
			if err != nil {
				t.Fatal(err)
			}
			for key, want := range tt.want {
				if values := got.Values(key); !reflect.DeepEqual(values, want) {
					t.Errorf("%s = %q, want %q", key, values, want)
				}
			}
		})
	}
}

func TestResolveReportsClientDiagnostics(t *testing.T) {
	binary, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("OpenSSH client unavailable")
	}
	config := filepath.Join(t.TempDir(), "config")
	writeConfig(t, config, "Host known\n    FixtureUnsupportedOption yes\n")
	got, err := (Resolver{Binary: binary}).Resolve(context.Background(), config, "known")
	if err == nil || len(got.Options) != 0 || len(got.Diagnostics) == 0 {
		t.Fatalf("resolving invalid input = %+v, %v", got, err)
	}
	diag := got.Diagnostics[0]
	if diag.Path != config || diag.Line != 2 || !strings.Contains(strings.ToLower(diag.Message), "fixtureunsupportedoption") {
		t.Errorf("client diagnostic = %+v", diag)
	}
}

func copyFixture(t *testing.T) string {
	t.Helper()
	source := "../../testdata/sshconfig"
	root := t.TempDir()
	err := filepath.WalkDir(source, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		name, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		writeConfig(t, filepath.Join(root, name), strings.ReplaceAll(string(content), "{{fixture}}", root))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(root, "config")
}

func writeConfig(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverResolvesNestedRelativeIncludesAgainstSSHHome(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, "alternate", "config")
	sshDir := filepath.Join(root, ".ssh")
	writeConfig(t, config, "Include fragments/*.conf\n")
	writeConfig(t, filepath.Join(sshDir, "fragments", "first.conf"), "Include nested.conf\n")
	writeConfig(t, filepath.Join(sshDir, "nested.conf"), "Host fixture\n")
	writeConfig(t, filepath.Join(root, "alternate", "fragments", "first.conf"), "Host wrong-root\n")
	writeConfig(t, filepath.Join(sshDir, "fragments", "nested.conf"), "# comment\n")
	got, err := discover(config, root)
	if err != nil {
		t.Fatal(err)
	}
	location := Location{Path: filepath.Join(sshDir, "nested.conf"), Line: 1}
	want := []Alias{{Name: "fixture", Path: location.Path, Line: location.Line, Locations: []Location{location}}}
	if !reflect.DeepEqual(got.Aliases, want) {
		t.Errorf("aliases = %+v, want %+v", got.Aliases, want)
	}
}

func TestDiscoverIncludeGlobSupportsNegatedBracket(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, "config")
	writeConfig(t, config, "Include "+root+"/[!x]*.conf\n")
	writeConfig(t, filepath.Join(root, "fixture.conf"), "Host fixture\n")
	writeConfig(t, filepath.Join(root, "xclude.conf"), "Host excluded\n")
	got, err := Discover(config)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Aliases) != 1 || got.Aliases[0].Name != "fixture" {
		t.Errorf("aliases = %+v, want fixture only", got.Aliases)
	}
}

func TestDiscoverRejectsUnsupportedIncludeBracketSyntax(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, "config")
	for _, pattern := range []string{"[[:digit:]]", "[[.a.]]", "[[=a=]]"} {
		writeConfig(t, config, "Include "+root+"/missing/"+pattern+".conf\n")
		_, err := Discover(config)
		if err == nil || !strings.Contains(err.Error(), "unsupported") {
			t.Errorf("pattern %q produced %v, want an unsupported pattern error", pattern, err)
		}
	}
}

func TestDiscoverWarnsAboutMatchExecWithEqualsAfterFinal(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, "config")
	writeConfig(t, config, "Match final=exec \"true\"\n")
	got, err := Discover(config)
	if err != nil || !got.MayExecute {
		t.Errorf("Match final=exec discovery = %+v, %v", got, err)
	}
}

func TestResolveTracesWhichLiteralDeclarationsApplied(t *testing.T) {
	binary, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("OpenSSH client unavailable")
	}
	root := t.TempDir()
	config := filepath.Join(root, "config")
	writeConfig(t, config, "Match originalhost active\n    Include "+root+"/conditional.conf\n")
	included := filepath.Join(root, "conditional.conf")
	writeConfig(t, included, "Host * active\n    User active-user\nHost inactive\n    User inactive-user\n")
	discovery, err := Discover(config)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"active": true, "inactive": false}
	if len(discovery.Aliases) != len(want) {
		t.Fatalf("discovery = %+v", discovery)
	}
	for _, alias := range discovery.Aliases {
		t.Run(alias.Name, func(t *testing.T) {
			if !alias.Conditional || len(alias.Locations) != 1 {
				t.Fatalf("conditional declaration = %+v", alias)
			}
			resolver := Resolver{Binary: binary, TraceHostMatches: true}
			got, err := resolver.Resolve(context.Background(), config, alias.Name)
			if err != nil {
				t.Fatal(err)
			}
			matched := false
			for _, location := range got.Matched {
				matched = matched || alias.Locations[0] == location
			}
			if matched != want[alias.Name] {
				t.Errorf("matched locations = %+v, alias = %+v", got.Matched, alias)
			}
			if got.First("loglevel") != "" || len(got.Diagnostics) != 0 {
				t.Errorf("tracing artifacts leaked into effective config: %+v", got)
			}
		})
	}
}

func TestDiscoverKeepsDuplicateLiteralLocations(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config")
	writeConfig(t, config, "Host sample\n    HostName sample.example.invalid\nHost sample\n    User sample-user\n")
	discovery, err := Discover(config)
	if err != nil {
		t.Fatal(err)
	}
	want := []Location{{Path: config, Line: 1}, {Path: config, Line: 3}}
	if len(discovery.Aliases) != 1 || !reflect.DeepEqual(discovery.Aliases[0].Locations, want) {
		t.Errorf("alias locations = %+v, want %+v", discovery.Aliases, want)
	}
}

func TestResolveCancelsRunningMatchExec(t *testing.T) {
	binary, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("OpenSSH client unavailable")
	}
	root := t.TempDir()
	config := filepath.Join(root, "config")
	started := filepath.Join(root, "started")
	writeConfig(t, config, "Match exec \"echo $$ > "+started+"; exec sleep 30\"\nHost sample\n")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := (Resolver{Binary: binary}).Resolve(ctx, config, "sample")
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	var pid int
	for {
		if content, err := os.ReadFile(started); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(content)))
			if pid > 0 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("OpenSSH did not start the fixture Match exec")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("resolution error = %v, want cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("resolution did not return promptly when Match exec was canceled")
	}
	processStat := filepath.Join("/proc", strconv.Itoa(pid), "stat")
	deadline = time.Now().Add(time.Second)
	for {
		data, err := os.ReadFile(processStat)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		stat := string(data)
		if strings.HasPrefix(stat[strings.LastIndexByte(stat, ')')+1:], " Z ") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the fixture Match exec process remained active after cancellation")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
