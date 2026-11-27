package profile

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

// ParseJumpRoute accepts an OpenSSH ProxyJump list.
func ParseJumpRoute(value string) (Route, error) {
	route := Route{Mode: RouteJump}
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		jump := Connection{}
		if user, host, ok := strings.Cut(item, "@"); ok {
			if user == "" {
				return Route{}, fmt.Errorf("jump user is empty")
			}
			item, jump.User = host, user
		}
		switch {
		case strings.HasPrefix(item, "[") && strings.HasSuffix(item, "]"):
			jump.Host = item[1 : len(item)-1]
		case strings.HasPrefix(item, "[") || strings.Count(item, ":") == 1:
			host, value, err := net.SplitHostPort(item)
			if err != nil {
				return Route{}, fmt.Errorf("invalid jump address %q", item)
			}
			port, err := strconv.ParseUint(value, 10, 16)
			if err != nil || port == 0 {
				return Route{}, fmt.Errorf("jump host %q: port must be between 1 and 65535", host)
			}
			jump.Host, jump.Port = host, uint16(port)
		default:
			jump.Host = item
		}
		route.Jumps = append(route.Jumps, jump)
	}
	return route, route.validate()
}
