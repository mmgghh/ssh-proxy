package profile

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"unicode"
)

type ForwardKind string

const (
	ForwardLocal   ForwardKind = "local"
	ForwardRemote  ForwardKind = "remote"
	ForwardDynamic ForwardKind = "dynamic"
)

var ErrUnsupportedForward = errors.New("unsupported forward")

// Endpoint.Host is empty for OpenSSH's default bind address and "*" for a wildcard bind.
type Endpoint struct {
	Host string `json:"host,omitempty"`
	Port uint16 `json:"port"`
}

func (e Endpoint) String() string {
	if e.Host == "" {
		return strconv.Itoa(int(e.Port))
	}
	return net.JoinHostPort(e.Host, strconv.Itoa(int(e.Port)))
}

type Forward struct {
	Kind   ForwardKind `json:"kind"`
	Listen Endpoint    `json:"listen"`
	Target *Endpoint   `json:"target,omitempty"`
}

// ParseForward accepts numeric TCP forward specs in OpenSSH command-line or
// ssh -G format. A remote forward with a nil target represents a SOCKS listener.
func ParseForward(kind ForwardKind, spec string) (Forward, error) {
	return parseForward(kind, spec, true)
}

// ParseForwardArg accepts only OpenSSH command-line TCP forward syntax.
func ParseForwardArg(kind ForwardKind, spec string) (Forward, error) {
	return parseForward(kind, spec, false)
}

func parseForward(kind ForwardKind, spec string, allowConfigFormat bool) (Forward, error) {
	if strings.Contains(spec, "/") {
		return Forward{}, fmt.Errorf("%w: Unix-socket forwarding", ErrUnsupportedForward)
	}
	fields := strings.Fields(spec)
	if !allowConfigFormat && (len(fields) != 1 || fields[0] != spec) {
		return Forward{}, errors.New("expected a colon-separated TCP forward")
	}
	if len(fields) == 0 || len(fields) > 2 {
		return Forward{}, errors.New("expected one or two forward endpoints")
	}
	listenParts, err := splitForward(fields[0])
	if err != nil {
		return Forward{}, err
	}
	var targetParts []string
	if len(fields) == 2 {
		targetParts, err = splitForward(fields[1])
		if err != nil {
			return Forward{}, err
		}
	} else if len(listenParts) > 2 {
		targetParts = listenParts[len(listenParts)-2:]
		listenParts = listenParts[:len(listenParts)-2]
	}
	listen, err := parseEndpoint(listenParts, true)
	if err != nil {
		return Forward{}, fmt.Errorf("listen endpoint: %w", err)
	}
	forward := Forward{Kind: kind, Listen: listen}
	isRemoteSOCKS := allowConfigFormat && kind == ForwardRemote && len(targetParts) == 2 &&
		targetParts[0] == "socks" && targetParts[1] == "0"
	if len(targetParts) != 0 && !isRemoteSOCKS {
		target, err := parseEndpoint(targetParts, false)
		if err != nil {
			return Forward{}, fmt.Errorf("target endpoint: %w", err)
		}
		forward.Target = &target
	}
	return forward, forward.Validate()
}

func (f Forward) Validate() error {
	if f.Listen.Port == 0 && f.Kind != ForwardRemote {
		return errors.New("listen port must be greater than zero")
	}
	if f.Listen.Host != "" && f.Listen.Host != "*" && !validHost(f.Listen.Host) {
		return errors.New("invalid listen host")
	}
	switch f.Kind {
	case ForwardLocal:
		if f.Target == nil {
			return errors.New("local forward needs a target")
		}
	case ForwardRemote:
	case ForwardDynamic:
		if f.Target != nil {
			return errors.New("dynamic forward cannot have a target")
		}
	default:
		return fmt.Errorf("unknown forward kind %q", f.Kind)
	}
	if f.Target != nil && (!validHost(f.Target.Host) || f.Target.Port == 0) {
		return errors.New("invalid target endpoint")
	}
	return nil
}

func splitForward(s string) ([]string, error) {
	var parts []string
	for {
		if strings.HasPrefix(s, "[") {
			index := strings.IndexByte(s, ']')
			if index < 1 || (index+1 < len(s) && s[index+1] != ':') {
				return nil, errors.New("invalid bracketed host")
			}
			parts = append(parts, s[1:index])
			if index+1 == len(s) {
				return parts, nil
			}
			s = s[index+2:]
			continue
		}
		part, rest, more := strings.Cut(s, ":")
		if strings.ContainsAny(part, "[]") {
			return nil, errors.New("invalid bracketed host")
		}
		parts = append(parts, part)
		if !more {
			return parts, nil
		}
		s = rest
	}
}

func parseEndpoint(parts []string, listen bool) (Endpoint, error) {
	if len(parts) == 0 || len(parts) > 2 || (!listen && len(parts) != 2) {
		return Endpoint{}, errors.New("expected host:port, with IPv6 hosts in brackets")
	}
	var host string
	if len(parts) == 2 {
		host = parts[0]
		if listen && host == "" {
			host = "*"
		}
	}
	value := parts[len(parts)-1]
	if value == "" || strings.IndexFunc(value, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
		return Endpoint{}, errors.New("expected numeric port")
	}
	port, err := strconv.ParseUint(value, 10, 16)
	if err != nil {
		return Endpoint{}, errors.New("port is out of range")
	}
	return Endpoint{Host: host, Port: uint16(port)}, nil
}

func validHost(host string) bool {
	if host == "" || strings.HasPrefix(host, "-") {
		return false
	}
	if strings.Contains(host, ":") {
		addr, err := netip.ParseAddr(host)
		return err == nil && addr.Is6() && strings.IndexFunc(addr.Zone(), invalidNameChar) < 0
	}
	return strings.IndexFunc(host, invalidNameChar) < 0
}

func invalidNameChar(r rune) bool {
	return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '.' && r != '-' && r != '_'
}
