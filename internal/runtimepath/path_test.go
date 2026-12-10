package runtimepath

import "testing"

func TestResolveDir(t *testing.T) {
	tests := []struct {
		name, goos, configured, want string
	}{
		{name: "Termux default", goos: "android", want: "/data/data/com.termux/.ssh-proxy-run"},
		{name: "Termux override", goos: "android", configured: "/custom/run", want: "/custom/run/ssh-proxy"},
		{name: "Termux relative override", goos: "android", configured: "relative"},
		{name: "Linux configured", goos: "linux", configured: "/run/user/1000", want: "/run/user/1000/ssh-proxy"},
		{name: "Linux unconfigured", goos: "linux"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveDir(tt.goos, tt.configured)
			if got != tt.want || (err != nil) != (tt.want == "") {
				t.Fatalf("resolveDir returned (%q, %v), want directory %q", got, err, tt.want)
			}
		})
	}
}
