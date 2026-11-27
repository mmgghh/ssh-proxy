package profile

import (
	"reflect"
	"testing"
	"time"
)

func TestEffectiveProfileUsesOverrides(t *testing.T) {
	p := exampleImportedProfile(t)
	inherited := p.Effective()
	if inherited.Connection.Host != "origin.test" || !reflect.DeepEqual(inherited.Forwards, p.Source.Baseline.Forwards) {
		t.Fatalf("inherited values = %#v", inherited)
	}
	if inherited.Options["proxycommand"][0] != "example-proxy --target %h" || inherited.Route.Mode != RouteInherit {
		t.Fatalf("inherited route = %#v", inherited)
	}
	if inherited.Policy.Keepalive.Interval != 45*time.Second || inherited.Policy.Keepalive.Count != 4 {
		t.Fatalf("inherited keepalive = %#v", inherited.Policy.Keepalive)
	}
	p.Overrides.Connection = &Connection{Host: "override.test"}
	p.Overrides.Route = Route{Mode: RouteJump, Jumps: []Connection{{Host: "first.test"}, {Host: "second.test", Port: 2222}}}
	p.Overrides.Forwards = &ForwardSet{}
	policy := DefaultPolicy()
	policy.Keepalive = KeepalivePolicy{}
	p.Overrides.Policy = &policy
	effective := p.Effective()
	if effective.Connection.Host != "override.test" || effective.Connection.Port != 22 || len(effective.Forwards) != 0 {
		t.Fatalf("overridden values = %#v", effective)
	}
	if effective.Route.Jumps[0].Host != "first.test" || effective.Route.Jumps[0].Port != 0 || effective.Route.Jumps[1].Port != 2222 {
		t.Fatalf("overridden route = %#v", effective.Route)
	}
	if effective.Policy.Keepalive != (KeepalivePolicy{}) {
		t.Fatalf("disabled keepalive = %#v", effective.Policy.Keepalive)
	}
}

func TestEffectivePolicyUsesResponsiveDefaultsWithoutSSHPreference(t *testing.T) {
	manual := Profile{ID: "manual", Name: "manual", Manual: Connection{Host: "manual.test"}}
	imported := exampleImportedProfile(t)
	imported.Source.Baseline.Options["serveraliveinterval"] = []string{"0"}
	imported.Source.Baseline.Options["serveralivecountmax"] = []string{"3"}
	for _, p := range []Profile{manual, imported} {
		policy := p.Effective().Policy
		if policy.Keepalive != (KeepalivePolicy{Interval: 15 * time.Second, Count: 2}) ||
			policy.Retry.InitialDelay != time.Second || policy.Retry.MaxDelay != 15*time.Second ||
			policy.Retry.StableAfter != 30*time.Second || policy.Retry.Jitter != 0.2 {
			t.Errorf("%s policy = %+v", p.Name, policy)
		}
	}
}

func TestEffectivePolicyKeepsImportedKeepalivePreference(t *testing.T) {
	p := exampleImportedProfile(t)
	p.Source.Baseline.Options["serveraliveinterval"] = []string{"0"}
	p.Source.Baseline.Options["serveralivecountmax"] = []string{"5"}
	if got := p.Effective().Policy.Keepalive; got != (KeepalivePolicy{Interval: 15 * time.Second, Count: 5}) {
		t.Fatalf("partial imported keepalive = %+v", got)
	}
	p.Source.Baseline.Options["serveraliveinterval"] = []string{"60"}
	if got := p.Effective().Policy.Keepalive; got != (KeepalivePolicy{Interval: 60 * time.Second, Count: 5}) {
		t.Fatalf("explicit imported keepalive = %+v", got)
	}
}

func TestEffectiveProfileOwnsLaunchSnapshot(t *testing.T) {
	p := exampleImportedProfile(t)
	snapshot := p.Effective()
	p.Source.Baseline.Forwards[0].Target.Host = "changed.test"
	p.Source.Baseline.Options["proxycommand"][0] = "changed-proxy"
	if snapshot.Forwards[0].Target.Host != "service.test" || snapshot.Options["proxycommand"][0] != "example-proxy --target %h" {
		t.Fatalf("changing the profile mutated launch settings: %#v", snapshot)
	}
}

func TestEffectiveProfilePreservesEmptyBaselineValues(t *testing.T) {
	p := exampleImportedProfile(t)
	p.Source.Baseline.Forwards = []Forward{}
	p.Source.Baseline.Options["empty"] = []string{}
	p.Source.Baseline.Options["nil"] = nil
	snapshot := p.Effective()
	if snapshot.Forwards == nil || snapshot.Options["empty"] == nil || snapshot.Options["nil"] != nil {
		t.Fatalf("effective baseline changed nil or empty lists: %#v", snapshot)
	}
}

func TestProfileValidation(t *testing.T) {
	p := exampleImportedProfile(t)
	p.Source.Missing = true
	for _, alias := range []string{"2001:db8::1", "alias!literal", "[bracket]"} {
		p.Source.Alias = alias
		if err := p.Validate(); err != nil {
			t.Fatalf("last accepted baseline for disappeared source %q: %v", alias, err)
		}
	}
	p.Overrides.Route = Route{Mode: RouteDirect, Jumps: []Connection{{Host: "first.test"}}}
	if err := p.Validate(); err == nil {
		t.Fatal("accepted a direct route with jump hosts")
	}
	p = Profile{ID: p.ID, Name: "manual", Manual: Connection{Host: "2001:db8::2"}}
	if err := p.Validate(); err != nil {
		t.Fatalf("manual profile with implicit port: %v", err)
	}
	if effective := p.Effective(); effective.Connection.Port != 22 || effective.Route.Mode != RouteInherit {
		t.Fatalf("manual defaults = %#v", effective)
	}
	p.Manual.Host = "-oUntrusted"
	if err := p.Validate(); err == nil {
		t.Fatal("accepted an SSH option as the destination")
	}
}

func TestConnectionRejectsShellMetacharacters(t *testing.T) {
	for _, connection := range []Connection{
		{Host: "$(example)"}, {Host: "semi;colon.test"}, {Host: "alias|pipe"},
		{Host: "fe80::1%zone$(example)"}, {Host: "fe80::1%zone%2"}, {Host: "alias`example`"},
		{Host: "example.test", User: "-some-arg"}, {Host: "example.test", User: "some$(example)"},
		{Host: "example.test", User: "some'user"}, {Host: "example.test", User: "some&other"},
	} {
		p := Profile{ID: "local-fixture", Name: "manual", Manual: connection}
		if err := p.Validate(); err == nil {
			t.Errorf("accepted unsafe connection %#v", connection)
		}
	}
	for _, connection := range []Connection{
		{Host: "fe80::1%adapter-1.2", User: "user.name"},
		{Host: "alias_with_parts", User: "svc+user"}, {Host: "203.0.113.9"},
	} {
		p := Profile{ID: "local-fixture", Name: "manual", Manual: connection}
		if err := p.Validate(); err != nil {
			t.Errorf("rejected safe connection %#v: %v", connection, err)
		}
	}
}

func exampleImportedProfile(t *testing.T) Profile {
	t.Helper()
	id, err := NewID()
	if err != nil {
		t.Fatal(err)
	}
	return Profile{
		ID: id, Name: "example", DesiredOn: true,
		Source: &Source{
			ConfigPath: "/example/config", Alias: "example",
			Baseline: Baseline{
				Connection: Connection{Host: "origin.test", User: "fixture", Port: 2200},
				Forwards: []Forward{{Kind: ForwardLocal, Listen: Endpoint{Host: "::1", Port: 8080},
					Target: &Endpoint{Host: "service.test", Port: 80}}},
				Options: map[string][]string{
					"proxycommand":        {"example-proxy --target %h"},
					"serveraliveinterval": {"45"},
					"serveralivecountmax": {"4"},
				},
			},
		},
	}
}
