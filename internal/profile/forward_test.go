package profile

import (
	"errors"
	"reflect"
	"testing"
)

func TestParseForward(t *testing.T) {
	tests := []struct {
		name   string
		kind   ForwardKind
		spec   string
		listen Endpoint
		target *Endpoint
	}{
		{"local IPv4", ForwardLocal, "127.0.0.1:1081:192.0.2.1:80", Endpoint{Host: "127.0.0.1", Port: 1081}, &Endpoint{Host: "192.0.2.1", Port: 80}},
		{"local IPv6", ForwardLocal, "[::1]:1082:[2001:db8::1]:80", Endpoint{Host: "::1", Port: 1082}, &Endpoint{Host: "2001:db8::1", Port: 80}},
		{"expanded local", ForwardLocal, "1083 [service.test]:80", Endpoint{Port: 1083}, &Endpoint{Host: "service.test", Port: 80}},
		{"dynamic IPv6 zone", ForwardDynamic, "[fe80::1%test0]:1084", Endpoint{Host: "fe80::1%test0", Port: 1084}, nil},
		{"dynamic omitted bind", ForwardDynamic, "1085", Endpoint{Port: 1085}, nil},
		{"dynamic explicit empty bind", ForwardDynamic, ":1085", Endpoint{Host: "*", Port: 1085}, nil},
		{"expanded explicit empty bind", ForwardRemote, "[]:1085 [service.test]:80", Endpoint{Host: "*", Port: 1085}, &Endpoint{Host: "service.test", Port: 80}},
		{"remote requested port", ForwardRemote, "*:0 entry.test:443", Endpoint{Host: "*"}, &Endpoint{Host: "entry.test", Port: 443}},
		{"remote socks expanded", ForwardRemote, "1086 [socks]:0", Endpoint{Port: 1086}, nil},
		{"remote socks shorthand", ForwardRemote, "localhost:1087", Endpoint{Host: "localhost", Port: 1087}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := Forward{Kind: tt.kind, Listen: tt.listen, Target: tt.target}
			got, err := ParseForward(tt.kind, tt.spec)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("ParseForward(%q) = %#v, %v, want %#v", tt.spec, got, err, want)
			}
		})
	}
}

func TestParseForwardRejectsUnusableSpecs(t *testing.T) {
	tests := []struct {
		kind ForwardKind
		spec string
	}{
		{ForwardLocal, "1080:service.test:0"},
		{ForwardLocal, "1080:service.test:65536"},
		{ForwardLocal, "1080:2001:db8::1:80"},
		{ForwardLocal, "1080 [service.test]:80 trailing"},
		{ForwardLocal, "1080"},
		{ForwardLocal, "1080:*:80"},
		{ForwardLocal, "1080:service.test:+80"},
		{ForwardDynamic, "[::1]:0"},
		{ForwardDynamic, "[::1:1080"},
		{ForwardDynamic, "[x][::1]:1080"},
		{ForwardDynamic, "1080:service.test:80"},
		{ForwardKind("unknown"), "1080"},
	}
	for _, tt := range tests {
		if got, err := ParseForward(tt.kind, tt.spec); err == nil {
			t.Errorf("accepted %s spec %q as %#v", tt.kind, tt.spec, got)
		}
	}
	_, err := ParseForward(ForwardLocal, "/tmp/example.sock [service.test]:80")
	if !errors.Is(err, ErrUnsupportedForward) {
		t.Fatalf("Unix forward = %v, want unsupported forward", err)
	}
}
