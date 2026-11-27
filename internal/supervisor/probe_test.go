package supervisor

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/mmgghh/ssh-proxy/internal/profile"
)

func TestProbeEndpointChecksHTTPStatusWithoutRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ready":
			w.WriteHeader(http.StatusNoContent)
		case "/redirect":
			http.Redirect(w, r, "/ready", http.StatusFound)
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(server.Close)
	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	policy := profile.ProbePolicy{Endpoint: profile.Endpoint{Host: host, Port: uint16(port)}}
	for _, test := range []struct {
		path string
		want error
	}{
		{"", nil},
		{"/ready", nil},
		{"/unavailable", errProbeResponse},
		{"/redirect", errProbeResponse},
	} {
		policy.Path = test.path
		if err := probeEndpoint(context.Background(), policy); !errors.Is(err, test.want) {
			t.Errorf("probe path %q: got %v, want %v", test.path, err, test.want)
		}
	}
}
