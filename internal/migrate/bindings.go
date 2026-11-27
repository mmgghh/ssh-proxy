package migrate

import (
	"context"
	"fmt"
	"net/netip"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/profile"
)

type BindingConflict struct {
	Forward      profile.Forward   `json:"forward"`
	LiveListener *profile.Endpoint `json:"live_listener,omitempty"`
	OtherUnit    string            `json:"other_unit,omitempty"`
	OtherForward *profile.Forward  `json:"other_forward,omitempty"`
}

// ss lists sockets through the kernel. This snapshot opens no listeners and
// uses numeric addresses to avoid DNS and service lookups.
func localListeners(ctx context.Context) ([]profile.Endpoint, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "ss", "-H", "-ltn").Output()
	if err != nil {
		return nil, err
	}
	var listeners []profile.Endpoint
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) < 5 || fields[0] != "LISTEN" {
			return listeners, fmt.Errorf("unexpected ss output")
		}
		address := fields[3]
		colon := strings.LastIndexByte(address, ':')
		if colon < 0 {
			return listeners, fmt.Errorf("unexpected ss listen address")
		}
		port, err := strconv.ParseUint(address[colon+1:], 10, 16)
		if err != nil {
			return listeners, fmt.Errorf("unexpected ss listen port")
		}
		host := strings.TrimSuffix(strings.TrimPrefix(address[:colon], "["), "]")
		listeners = append(listeners, profile.Endpoint{Host: host, Port: uint16(port)})
	}
	return listeners, nil
}

func (r *Result) addBindingConflicts(live []profile.Endpoint) {
	type binding struct {
		candidate int
		forward   profile.Forward
	}
	var prior []binding
	for i := range r.Candidates {
		c := &r.Candidates[i]
		hasRemote := false
		for _, f := range c.forwards() {
			remote := f.Kind == profile.ForwardRemote
			hasRemote = hasRemote || remote
			if f.Listen.Port > 0 && f.Listen.Port < 1024 {
				side := "local"
				if remote {
					side = "remote"
				}
				c.Review = append(c.Review, fmt.Sprintf("%s port %d is traditionally privileged. Verify the applicable bind permissions.", side, f.Listen.Port))
			}
			if f.Listen.Port == 0 {
				continue
			}
			if !remote {
				for _, listener := range live {
					if overlaps(f.Listen, listener) {
						listen := listener
						c.BindingConflicts = append(c.BindingConflicts, BindingConflict{Forward: f, LiveListener: &listen})
					}
				}
			}
			for _, previous := range prior {
				other := &r.Candidates[previous.candidate]
				fwd := previous.forward
				if remote != (fwd.Kind == profile.ForwardRemote) || !overlaps(f.Listen, fwd.Listen) {
					continue
				}
				if remote && i != previous.candidate && !sameRemoteHost(c.remoteHost(), other.remoteHost()) {
					continue
				}
				c.BindingConflicts = append(c.BindingConflicts, BindingConflict{Forward: f, OtherUnit: other.Unit.Name, OtherForward: &fwd})
				if i != previous.candidate {
					current := f
					other.BindingConflicts = append(other.BindingConflicts, BindingConflict{Forward: fwd, OtherUnit: c.Unit.Name, OtherForward: &current})
				}
			}
			prior = append(prior, binding{candidate: i, forward: f})
		}
		if hasRemote {
			c.Review = append(c.Review, "Verify remote listener availability and the SSH server's forwarding and GatewayPorts policies on the destination.")
		}
	}
}

func sameRemoteHost(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if first, err := netip.ParseAddr(a); err == nil {
		second, err := netip.ParseAddr(b)
		return err == nil && first.Unmap() == second.Unmap()
	}
	return strings.EqualFold(strings.TrimSuffix(a, "."), strings.TrimSuffix(b, "."))
}

// Treat unresolved hostnames and IPv6 wildcard sockets conservatively.
// A potential overlap is advisory, since the preview does not attempt a bind.
func overlaps(a, b profile.Endpoint) bool {
	if a.Port != b.Port {
		return false
	}
	if a.Host == "*" || b.Host == "*" {
		return true
	}
	first, firstErr := netip.ParseAddr(a.Host)
	second, secondErr := netip.ParseAddr(b.Host)
	if firstErr == nil && secondErr == nil {
		first, second = first.Unmap(), second.Unmap()
		return first == second || first == netip.IPv6Unspecified() || second == netip.IPv6Unspecified() ||
			(first.Is4() && second.Is4() && (first.IsUnspecified() || second.IsUnspecified()))
	}
	if isDefaultBind(a.Host) && secondErr == nil {
		return second.IsLoopback() || second.IsUnspecified()
	}
	if isDefaultBind(b.Host) && firstErr == nil {
		return first.IsLoopback() || first.IsUnspecified()
	}
	return true
}

func isDefaultBind(host string) bool {
	return host == "" || strings.EqualFold(host, "localhost")
}
