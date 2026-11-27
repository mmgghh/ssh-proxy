// Package migrate previews selected systemd SSH units for an operator-led cutover.
package migrate

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mmgghh/ssh-proxy/internal/profile"
	"github.com/mmgghh/ssh-proxy/internal/sshconfig"
)

type Options struct {
	System         bool
	Units          []string
	Watchdogs      []string
	ConfigPath     string
	AllowMatchExec bool
}

type Result struct {
	Scope            string      `json:"scope"`
	ResolutionNotice string      `json:"resolution_notice"`
	Review           []string    `json:"review"`
	Watchdogs        []Unit      `json:"watchdogs"`
	Candidates       []Candidate `json:"candidates"`
}

type Candidate struct {
	Unit             Unit               `json:"unit"`
	Alias            string             `json:"alias,omitempty"`
	ConfigPath       string             `json:"config_path,omitempty"`
	AliasBaseline    *profile.Baseline  `json:"alias_baseline,omitempty"`
	CommandForwards  []profile.Forward  `json:"command_forwards,omitempty"`
	CommandKeepalive commandKeepalive   `json:"command_keepalive"`
	Overrides        *profile.Overrides `json:"overrides,omitempty"`
	NeedsApproval    bool               `json:"needs_approval,omitempty"`
	BindingConflicts []BindingConflict  `json:"binding_conflicts"`
	Review           []string           `json:"review"`
}

type commandKeepalive struct {
	IntervalSeconds *int `json:"interval_seconds,omitempty"`
	Count           *int `json:"count,omitempty"`
}

// Preview reads systemd properties and local listener state. SSH alias
// resolution runs only after the operator approves trusted Match exec rules.
func Preview(ctx context.Context, opts Options) (Result, error) {
	b := bus{system: opts.System}
	result := Result{
		Scope: "user", Watchdogs: []Unit{}, Candidates: []Candidate{},
		ResolutionNotice: "Resolving effective alias settings with OpenSSH can run configured Match exec commands. Use --allow-match-exec only with trusted configuration.",
		Review:           []string{"Identify all independent restarters, including timers, NetworkManager dispatcher scripts or external schedulers, and capture their state before cutover. Only explicitly selected watchdog units appear here."},
	}
	if opts.System {
		result.Scope = "system"
	}
	if opts.ConfigPath != "" {
		path, err := filepath.Abs(opts.ConfigPath)
		if err != nil {
			return result, err
		}
		opts.ConfigPath = path
	}
	seen := make(map[string]bool)
	for _, name := range opts.Watchdogs {
		if seen[name] {
			continue
		}
		seen[name] = true
		unit, _, err := b.readUnit(ctx, name, false)
		if err != nil {
			return result, err
		}
		result.Watchdogs = append(result.Watchdogs, unit)
		if unit.LoadState != "loaded" {
			result.Review = append(result.Review, fmt.Sprintf("Watchdog %s has load state %s. Verify its scope and ownership.", name, unit.LoadState))
		}
	}
	seen = make(map[string]bool)
	for _, name := range opts.Units {
		if seen[name] {
			continue
		}
		seen[name] = true
		unit, review, err := b.readUnit(ctx, name, true)
		if err != nil {
			return result, err
		}
		candidate := previewCandidate(ctx, opts, unit, review)
		if err := ctx.Err(); err != nil {
			return result, err
		}
		result.Candidates = append(result.Candidates, candidate)
	}
	current, err := localListeners(ctx)
	if err != nil {
		result.Review = append(result.Review, "Local TCP listener inspection is incomplete: "+err.Error())
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	result.addBindingConflicts(current)
	return result, nil
}

func previewCandidate(ctx context.Context, opts Options, unit Unit, review []string) Candidate {
	candidate := Candidate{Unit: unit, Review: append([]string{}, review...), BindingConflicts: []BindingConflict{}}
	if unit.LoadState != "loaded" {
		candidate.Review = append(candidate.Review, fmt.Sprintf("Unit load state is %s. Inspect the unit and drop-ins manually.", unit.LoadState))
		return candidate
	}
	if unit.NeedReload {
		candidate.Review = append(candidate.Review, "On-disk unit configuration changed. The preview reflects the manager’s currently loaded properties.")
	}
	if len(unit.TriggeredBy) > 0 {
		candidate.Review = append(candidate.Review, "Review activation by "+strings.Join(unit.TriggeredBy, ", ")+" before stopping the legacy service.")
	}
	if unit.Restart != "" && unit.Restart != "no" {
		candidate.Review = append(candidate.Review, "The legacy unit has a systemd Restart policy. Stop the unit explicitly during cutover.")
	}
	accountMatches, account := sameAccount(opts.System, unit)
	if !accountMatches {
		candidate.Review = append(candidate.Review, fmt.Sprintf("Service account %s differs from the preview account. Run the preview as the intended profile owner and review credentials and configuration manually.", account))
	}
	if len(unit.ExecStart) != 1 {
		candidate.Review = append(candidate.Review, "Review the unit manually. A candidate needs one effective ExecStart command.")
		return candidate
	}
	args := inspectCommand(unit.ExecStart[0])
	candidate.Review = append(candidate.Review, args.review...)
	candidate.Alias = args.alias
	candidate.CommandForwards = args.forwards
	if args.interval != nil {
		seconds := int(args.interval.Seconds())
		candidate.CommandKeepalive.IntervalSeconds = &seconds
	}
	candidate.CommandKeepalive.Count = args.count
	if args.alias == "" || !accountMatches {
		return candidate
	}
	defaultPath, err := sshconfig.DefaultConfigPath()
	if err != nil {
		candidate.Review = append(candidate.Review, err.Error())
		return candidate
	}
	path, err := args.configPath(opts.ConfigPath, defaultPath)
	if err != nil {
		candidate.Review = append(candidate.Review, err.Error())
		return candidate
	}
	candidate.ConfigPath = path
	if !opts.AllowMatchExec {
		candidate.NeedsApproval = true
		return candidate
	}
	preview, err := (profile.Importer{}).Preview(ctx, profile.State{}, path, profile.ImportOptions{
		Aliases: []string{args.alias}, AllowMatchExec: true,
	})
	if err != nil {
		candidate.Review = append(candidate.Review, "Cannot resolve the SSH config: "+err.Error())
		return candidate
	}
	for _, diagnostic := range preview.Discovery.Diagnostics {
		candidate.Review = append(candidate.Review, diagnostic.Message)
	}
	if len(preview.Changes) != 1 || preview.Changes[0].Baseline == nil {
		message := "SSH destination could not be imported as a literal alias."
		if len(preview.Changes) == 1 && preview.Changes[0].Error != "" {
			message += " " + preview.Changes[0].Error
		}
		candidate.Review = append(candidate.Review, message)
		return candidate
	}
	change := preview.Changes[0]
	for _, diagnostic := range change.Diagnostics {
		candidate.Review = append(candidate.Review, diagnostic.Message)
	}
	candidate.AliasBaseline = change.Baseline
	candidate.buildOverrides(args)
	return candidate
}

func sameAccount(system bool, unit Unit) (bool, string) {
	if unit.DynamicUser {
		return false, "DynamicUser"
	}
	account := unit.User
	if account == "" {
		if !system {
			return true, "current user"
		}
		account = "root"
	}
	uid := strconv.Itoa(os.Geteuid())
	if account == uid || account == "root" && uid == "0" {
		return true, account
	}
	current, err := user.LookupId(uid)
	return err == nil && current.Username == account, account
}

func (c *Candidate) buildOverrides(args arguments) {
	p := profile.Profile{
		ID: "preview", Name: c.Alias,
		Source: &profile.Source{Alias: c.Alias, ConfigPath: c.ConfigPath, Baseline: *c.AliasBaseline},
	}
	settings := p.Effective()
	if args.host != "" {
		settings.Connection.Host = args.host
	}
	if args.user != "" {
		settings.Connection.User = args.user
	}
	if args.port != 0 {
		settings.Connection.Port = args.port
	}
	if settings.Connection != c.AliasBaseline.Connection {
		c.Review = append(c.Review, "Destination overrides can change conditional SSH configuration. Compare effective connection options under the original arguments.")
		p.Overrides.Connection = &settings.Connection
	}
	if args.interval != nil || args.count != nil {
		if args.interval != nil {
			settings.Policy.Keepalive.Interval = *args.interval
		}
		if args.count != nil {
			settings.Policy.Keepalive.Count = *args.count
		}
		p.Overrides.Policy = &settings.Policy
	}
	forwards := append(append([]profile.Forward{}, settings.Forwards...), args.forwards...)
	if optionEnabled(args.clear, c.AliasBaseline.Options["clearallforwardings"]) {
		c.Review = append(c.Review, "ClearAllForwardings=yes suppresses both alias and command-line forwards.")
		forwards = []profile.Forward{}
	}
	gateway := optionEnabled(args.gateway, c.AliasBaseline.Options["gatewayports"])
	for index := range forwards {
		if gateway && forwards[index].Kind != profile.ForwardRemote && forwards[index].Listen.Host == "" {
			forwards[index].Listen.Host = "*"
		}
	}
	p.Overrides.Forwards = &profile.ForwardSet{Items: forwards}
	if err := p.Validate(); err != nil {
		c.Review = append(c.Review, "Cannot construct migration overrides: "+err.Error())
		return
	}
	c.Overrides = &p.Overrides
}

func optionEnabled(override *bool, baseline []string) bool {
	if override != nil {
		return *override
	}
	return len(baseline) != 0 && baseline[0] == "yes"
}

func (c Candidate) forwards() []profile.Forward {
	if c.Overrides != nil {
		return c.Overrides.Forwards.Items
	}
	if c.AliasBaseline != nil {
		return append(append([]profile.Forward{}, c.AliasBaseline.Forwards...), c.CommandForwards...)
	}
	return c.CommandForwards
}

func (c Candidate) remoteHost() string {
	if c.Overrides != nil && c.Overrides.Connection != nil {
		return c.Overrides.Connection.Host
	}
	if c.AliasBaseline != nil {
		return c.AliasBaseline.Connection.Host
	}
	return c.Alias
}
