package profile

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type ID string

func NewID() (ID, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate profile ID: %w", err)
	}
	return ID(hex.EncodeToString(value[:])), nil
}

type Profile struct {
	ID                 ID                  `json:"id"`
	Name               string              `json:"name"`
	DesiredOn          bool                `json:"desired_on"`
	Source             *Source             `json:"source,omitempty"`
	CommandDestination *CommandDestination `json:"command_destination,omitempty"`
	Manual             Connection          `json:"manual"`
	Overrides          Overrides           `json:"overrides"`
}

// CommandDestination preserves native OpenSSH destination selection until it
// is explicitly resolved. Alias is set when the resolved connection is pinned.
type CommandDestination struct {
	Alias      string `json:"alias,omitempty"`
	ConfigPath string `json:"config_path,omitempty"`
}

func (d CommandDestination) validate() error {
	if (d.Alias != "" && !validSourceAlias(d.Alias)) ||
		(d.ConfigPath != "" && (d.Alias == "" || !filepath.IsAbs(d.ConfigPath) ||
			strings.IndexFunc(d.ConfigPath, unicode.IsControl) >= 0)) {
		return errors.New("invalid SSH command destination")
	}
	return nil
}

type Source struct {
	ConfigPath string   `json:"config_path"`
	Alias      string   `json:"alias"`
	Baseline   Baseline `json:"baseline"`
	Missing    bool     `json:"missing,omitempty"`
}

type Baseline struct {
	Connection Connection          `json:"connection"`
	Forwards   []Forward           `json:"forwards"`
	Options    map[string][]string `json:"options"`
}

type Connection struct {
	Host string `json:"host"`
	User string `json:"user,omitempty"`
	Port uint16 `json:"port,omitempty"`
}

type Overrides struct {
	IdentityFile string      `json:"identity_file,omitempty"`
	Connection   *Connection `json:"connection,omitempty"`
	Route        Route       `json:"route"`
	Forwards     *ForwardSet `json:"forwards,omitempty"`
	Policy       *Policy     `json:"policy,omitempty"`
}

// ForwardSet is a complete replacement, including when Items is empty.
type ForwardSet struct {
	Items []Forward `json:"items"`
}

type RouteMode string

const (
	RouteInherit RouteMode = ""
	RouteDirect  RouteMode = "direct"
	RouteJump    RouteMode = "jump"
)

type Route struct {
	Mode RouteMode `json:"mode,omitempty"`
	// A zero jump port lets OpenSSH use the jump alias's configured port.
	Jumps []Connection `json:"jumps"`
}

type Policy struct {
	Keepalive KeepalivePolicy `json:"keepalive"`
	Probe     *ProbePolicy    `json:"probe,omitempty"`
	Retry     RetryPolicy     `json:"retry"`
}

type KeepalivePolicy struct {
	Interval time.Duration `json:"interval_ns"`
	Count    int           `json:"count"`
}

type ProbePolicy struct {
	Endpoint Endpoint `json:"endpoint"`
	// Path selects an HTTP health check. An empty path uses a TCP connection check.
	Path             string        `json:"path,omitempty"`
	Interval         time.Duration `json:"interval_ns"`
	Timeout          time.Duration `json:"timeout_ns"`
	FailureThreshold int           `json:"failure_threshold"`
}

type RetryPolicy struct {
	Enabled      bool          `json:"enabled"`
	InitialDelay time.Duration `json:"initial_delay_ns"`
	MaxDelay     time.Duration `json:"max_delay_ns"`
	StableAfter  time.Duration `json:"stable_after_ns"`
	Jitter       float64       `json:"jitter"`
}

func DefaultPolicy() Policy {
	return Policy{
		Keepalive: KeepalivePolicy{Interval: 15 * time.Second, Count: 2},
		Retry: RetryPolicy{
			Enabled: true, InitialDelay: time.Second, MaxDelay: 15 * time.Second,
			StableAfter: 30 * time.Second, Jitter: 0.2,
		},
	}
}

// Effective contains the owned snapshot used to prepare a connection.
type Effective struct {
	IdentityFile      string
	NativeDestination bool
	Connection        Connection
	Route             Route
	Forwards          []Forward
	Policy            Policy
	ConfigPath        string
	Alias             string
	Options           map[string][]string
}

func (p Profile) Effective() Effective {
	effective := Effective{Connection: p.Manual, IdentityFile: p.Overrides.IdentityFile, Route: p.Overrides.Route, Policy: DefaultPolicy()}
	if p.Source != nil {
		effective.Connection = p.Source.Baseline.Connection
		effective.Forwards = p.Source.Baseline.Forwards
		effective.ConfigPath = p.Source.ConfigPath
		effective.Alias = p.Source.Alias
		effective.Options = cloneOptions(p.Source.Baseline.Options)
		interval, hasInterval := optionInt(effective.Options, "serveraliveinterval")
		if hasInterval && interval != 0 {
			effective.Policy.Keepalive.Interval = time.Duration(interval) * time.Second
		}
		if count, ok := optionInt(effective.Options, "serveralivecountmax"); ok && (count != 3 || hasInterval && interval != 0) {
			effective.Policy.Keepalive.Count = count
		}
	}
	if p.Overrides.Connection != nil {
		effective.Connection = *p.Overrides.Connection
	}
	if p.CommandDestination != nil {
		effective.ConfigPath = p.CommandDestination.ConfigPath
		effective.Alias = p.CommandDestination.Alias
		effective.NativeDestination = effective.Alias == "" && p.Overrides.Connection == nil
	}
	if p.Overrides.Forwards != nil {
		effective.Forwards = p.Overrides.Forwards.Items
	}
	if p.Overrides.Policy != nil {
		effective.Policy = *p.Overrides.Policy
	}
	if !effective.NativeDestination {
		effective.Connection = effective.Connection.withDefaultPort()
	}
	if effective.Route.Jumps != nil {
		effective.Route.Jumps = append([]Connection{}, effective.Route.Jumps...)
	}
	effective.Forwards = cloneForwards(effective.Forwards)
	if effective.Policy.Probe != nil {
		probe := *effective.Policy.Probe
		effective.Policy.Probe = &probe
	}
	return effective
}

func (p Profile) Validate() error {
	if len(p.ID) == 0 || len(p.ID) > 64 || strings.IndexFunc(string(p.ID), func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '-' || r == '_')
	}) >= 0 {
		return errors.New("invalid profile ID")
	}
	if strings.TrimSpace(p.Name) == "" || strings.IndexFunc(p.Name, unicode.IsControl) >= 0 {
		return errors.New("invalid profile name")
	}
	if p.CommandDestination != nil {
		if p.Source != nil {
			return errors.New("imported profile cannot have a command destination")
		}
		if err := p.CommandDestination.validate(); err != nil {
			return err
		}
	}
	if p.Source == nil {
		if err := p.Manual.validate(); err != nil {
			return fmt.Errorf("manual connection: %w", err)
		}
	} else {
		if !validSourceAlias(p.Source.Alias) ||
			strings.TrimSpace(p.Source.ConfigPath) == "" || strings.IndexFunc(p.Source.ConfigPath, unicode.IsControl) >= 0 {
			return errors.New("invalid SSH config source")
		}
		if p.Manual != (Connection{}) {
			return errors.New("imported profile cannot have a manual connection")
		}
		if err := p.Source.Baseline.Connection.validate(); err != nil {
			return fmt.Errorf("imported connection: %w", err)
		}
		if err := validateForwards(p.Source.Baseline.Forwards); err != nil {
			return fmt.Errorf("imported forwards: %w", err)
		}
	}
	return p.Overrides.validate()
}

func validSourceAlias(alias string) bool {
	return alias != "" && !strings.HasPrefix(alias, "-") && !strings.HasPrefix(alias, "!") &&
		!strings.ContainsAny(alias, "/@*?") &&
		strings.IndexFunc(alias, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

func (c Connection) validate() error {
	if !validHost(c.Host) {
		return errors.New("invalid host")
	}
	if strings.HasPrefix(c.User, "-") ||
		strings.IndexFunc(c.User, func(r rune) bool { return r != '+' && invalidNameChar(r) }) >= 0 {
		return errors.New("invalid user")
	}
	return nil
}

func (c Connection) withDefaultPort() Connection {
	if c.Port == 0 {
		c.Port = 22
	}
	return c
}

func (o Overrides) validate() error {
	if err := ValidateIdentityFile(o.IdentityFile); err != nil {
		return err
	}
	if o.Connection != nil {
		if err := o.Connection.validate(); err != nil {
			return fmt.Errorf("connection override: %w", err)
		}
	}
	if err := o.Route.validate(); err != nil {
		return err
	}
	if o.Forwards != nil {
		if err := validateForwards(o.Forwards.Items); err != nil {
			return fmt.Errorf("replacement forwards: %w", err)
		}
	}
	if o.Policy != nil {
		return o.Policy.validate()
	}
	return nil
}

func (r Route) validate() error {
	switch r.Mode {
	case RouteInherit, RouteDirect:
		if len(r.Jumps) != 0 {
			return errors.New("jump hosts require a jump route")
		}
	case RouteJump:
		if len(r.Jumps) == 0 {
			return errors.New("jump route needs at least one jump host")
		}
		for i, jump := range r.Jumps {
			if err := jump.validate(); err != nil {
				return fmt.Errorf("jump host %d: %w", i+1, err)
			}
		}
	default:
		return fmt.Errorf("unknown route mode %q", r.Mode)
	}
	return nil
}

func (p Policy) validate() error {
	if p.Keepalive.Interval < 0 || p.Keepalive.Interval%time.Second != 0 || p.Keepalive.Count < 0 {
		return errors.New("invalid keepalive settings")
	}
	if p.Probe != nil && (!validHost(p.Probe.Endpoint.Host) || p.Probe.Endpoint.Port == 0 ||
		!validProbePath(p.Probe.Path) ||
		p.Probe.Interval <= 0 || p.Probe.Timeout <= 0 || p.Probe.FailureThreshold <= 0) {
		return errors.New("invalid health probe settings")
	}
	r := p.Retry
	if r.InitialDelay < 0 || r.MaxDelay < r.InitialDelay || r.StableAfter < 0 ||
		!(r.Jitter >= 0 && r.Jitter <= 1) || (r.Enabled && r.InitialDelay == 0) {
		return errors.New("invalid retry settings")
	}
	return nil
}

func validProbePath(path string) bool {
	return path == "" || (strings.HasPrefix(path, "/") &&
		strings.IndexFunc(path, unicode.IsControl) < 0)
}

func validateForwards(forwards []Forward) error {
	for i, forward := range forwards {
		if err := forward.Validate(); err != nil {
			return fmt.Errorf("forward %d: %w", i+1, err)
		}
	}
	return nil
}

func optionInt(options map[string][]string, key string) (int, bool) {
	values := options[key]
	if len(values) == 0 {
		return 0, false
	}
	value, err := strconv.ParseUint(values[0], 10, 31)
	return int(value), err == nil
}

func cloneForwards(forwards []Forward) []Forward {
	if forwards == nil {
		return nil
	}
	result := append([]Forward{}, forwards...)
	for i := range result {
		if result[i].Target != nil {
			target := *result[i].Target
			result[i].Target = &target
		}
	}
	return result
}

func cloneOptions(options map[string][]string) map[string][]string {
	if options == nil {
		return nil
	}
	result := make(map[string][]string, len(options))
	for key, values := range options {
		if values != nil {
			values = append([]string{}, values...)
		}
		result[key] = values
	}
	return result
}

// Clone returns an independent definition for an editor or state snapshot.
func (p Profile) Clone() Profile {
	p.Source = cloneSource(p.Source)
	if p.CommandDestination != nil {
		destination := *p.CommandDestination
		p.CommandDestination = &destination
	}
	if p.Overrides.Connection != nil {
		connection := *p.Overrides.Connection
		p.Overrides.Connection = &connection
	}
	if jumps := p.Overrides.Route.Jumps; jumps != nil {
		p.Overrides.Route.Jumps = append([]Connection{}, jumps...)
	}
	if forwards := p.Overrides.Forwards; forwards != nil {
		p.Overrides.Forwards = &ForwardSet{Items: cloneForwards(forwards.Items)}
	}
	if p.Overrides.Policy != nil {
		policy := *p.Overrides.Policy
		if policy.Probe != nil {
			probe := *policy.Probe
			policy.Probe = &probe
		}
		p.Overrides.Policy = &policy
	}
	return p
}
