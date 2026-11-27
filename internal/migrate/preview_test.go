package migrate

import (
	"context"
	"strings"
	"testing"

	"github.com/mmgghh/ssh-proxy/internal/profile"
)

func TestManualReviewSuppressesUnsafeCandidate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		unit   Unit
		review string
	}{
		{
			name:   "wrapper",
			unit:   Unit{ExecStart: []Command{{Path: "/bin/sh", Argv: []string{"sh", "-c", "ssh -NT fixture"}}}},
			review: "wrapper",
		},
		{
			name:   "dynamic service account",
			unit:   Unit{DynamicUser: true, ExecStart: []Command{{Path: "/usr/bin/ssh", Argv: []string{"ssh", "-NT", "-D80", "fixture"}}}},
			review: "Service account",
		},
		{
			name:   "systemd expansion",
			unit:   Unit{ExecStart: []Command{{Path: "/usr/bin/ssh", Argv: []string{"ssh", "-NT", "$SSH_ARGS", "fixture"}}}},
			review: "environment substitutions",
		},
		{
			name:   "relative config",
			unit:   Unit{ExecStart: []Command{{Path: "/usr/bin/ssh", Argv: []string{"ssh", "-NT", "-F", "fixture.conf", "fixture"}}}},
			review: "non-absolute -F",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.unit.LoadState = "loaded"
			c := previewCandidate(context.Background(), Options{AllowMatchExec: true}, tc.unit, nil)
			if c.Overrides != nil || c.AliasBaseline != nil || !strings.Contains(strings.Join(c.Review, "\n"), tc.review) {
				t.Fatalf("candidate %+v", c)
			}
		})
	}
}

func TestBindingReviewMatchesOwnershipAndAddresses(t *testing.T) {
	tcp := func(kind profile.ForwardKind, host string, port uint16) profile.Forward {
		return profile.Forward{Kind: kind, Listen: profile.Endpoint{Host: host, Port: port}}
	}
	r := Result{Candidates: []Candidate{
		{Unit: Unit{Name: "one"}, Alias: "a.example.test", CommandForwards: []profile.Forward{
			tcp(profile.ForwardDynamic, "", 80),
			tcp(profile.ForwardRemote, "", 8888),
			tcp(profile.ForwardDynamic, "127.0.0.2", 9000),
		}},
		{Unit: Unit{Name: "two"}, Alias: "A.example.test.", CommandForwards: []profile.Forward{
			tcp(profile.ForwardLocal, "127.0.0.1", 80),
			tcp(profile.ForwardRemote, "*", 8888),
			tcp(profile.ForwardDynamic, "127.0.0.3", 9000),
		}},
		{Unit: Unit{Name: "three"}, Alias: "b.example.test", CommandForwards: []profile.Forward{
			tcp(profile.ForwardRemote, "*", 8888),
			tcp(profile.ForwardRemote, "", 80),
			tcp(profile.ForwardRemote, "", 0),
		}},
	}}
	r.addBindingConflicts([]profile.Endpoint{{Host: "::", Port: 80}, {Host: "192.0.2.123", Port: 9000}})
	for i, want := range []int{3, 3, 0} {
		if got := len(r.Candidates[i].BindingConflicts); got != want {
			t.Errorf("candidate %d has %d conflicts, want %d: %+v", i, got, want, r.Candidates[i].BindingConflicts)
		}
		if !strings.Contains(strings.Join(r.Candidates[i].Review, "\n"), "port 80 is traditionally privileged") {
			t.Errorf("candidate %d missing privileged listener warning: %+v", i, r.Candidates[i].Review)
		}
	}
}
