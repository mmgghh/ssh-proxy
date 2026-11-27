package profile

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strconv"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/sshconfig"
)

var (
	ErrMatchExecApproval = errors.New("SSH resolution needs approval to run configured Match exec commands")
	ErrImportUnresolved  = errors.New("one or more SSH aliases could not be resolved")
	ErrImportStale       = errors.New("SSH profiles changed since this preview; create a new preview")
)

type Importer struct {
	Resolver sshconfig.Resolver
}

type ImportOptions struct {
	// Aliases defaults to every discovered alias.
	Aliases []string
	Refresh bool
	// AllowMatchExec enables effective resolution through the OpenSSH client.
	AllowMatchExec bool
}

type ImportKind string

const (
	ImportAdded      ImportKind = "added"
	ImportUpdated    ImportKind = "updated"
	ImportMissing    ImportKind = "missing"
	ImportInactive   ImportKind = "inactive"
	ImportUnresolved ImportKind = "unresolved"
)

type ImportChange struct {
	Alias       string                 `json:"alias"`
	ID          ID                     `json:"id,omitempty"`
	Kind        ImportKind             `json:"kind"`
	Previous    *Baseline              `json:"previous,omitempty"`
	Baseline    *Baseline              `json:"baseline,omitempty"`
	Conflicts   []string               `json:"conflicts,omitempty"`
	Error       string                 `json:"error,omitempty"`
	Diagnostics []sshconfig.Diagnostic `json:"diagnostics,omitempty"`
}

type ImportPreview struct {
	ConfigPath       string              `json:"config_path"`
	Discovery        sshconfig.Discovery `json:"discovery"`
	NeedsApproval    bool                `json:"needs_approval"`
	ResolutionNotice string              `json:"resolution_notice"`
	Changes          []ImportChange      `json:"changes"`
	ready            bool
	unresolved       bool
	nameConflict     error
	updates          []importUpdate
}

type importUpdate struct {
	id     ID
	before *Source
	after  Source
}

// RegisterManual adds an off profile and leaves saving to the state owner.
func RegisterManual(state State, name string, connection Connection, overrides Overrides) (State, Profile, error) {
	return Register(state, name, connection, overrides, nil)
}

// Register adds an off profile with an optional command destination.
func Register(state State, name string, connection Connection, overrides Overrides, destination *CommandDestination) (State, Profile, error) {
	id, err := NewID()
	if err != nil {
		return state, Profile{}, err
	}
	p := Profile{ID: id, Name: name, Manual: connection, Overrides: overrides, CommandDestination: destination}
	if err := p.Validate(); err != nil {
		return state, Profile{}, err
	}
	if err := state.CheckNewName(p.ID, p.Name); err != nil {
		return state, Profile{}, err
	}
	state.Profiles = append(append([]Profile(nil), state.Profiles...), p)
	return state, p, nil
}

// WithReplacementForwards seeds an independent editor copy of the effective forwards.
func (p Profile) WithReplacementForwards() Profile {
	p.Overrides.Forwards = &ForwardSet{Items: p.Effective().Forwards}
	return p
}

// Preview discovers aliases before resolving them. Refresh also identifies previously
// imported aliases that disappeared. Choices are scoped to the selected config path.
func (i Importer) Preview(ctx context.Context, state State, configPath string, opts ImportOptions) (ImportPreview, error) {
	if configPath == "" {
		return ImportPreview{}, errors.New("SSH config path is required")
	}
	path, err := filepath.Abs(configPath)
	if err != nil {
		return ImportPreview{}, err
	}
	discovery, err := sshconfig.Discover(path)
	preview := ImportPreview{
		ConfigPath: path, Discovery: discovery,
		ResolutionNotice: "OpenSSH can run commands from Match exec rules when resolving effective settings.",
	}
	if err != nil {
		return preview, err
	}
	if !opts.AllowMatchExec {
		preview.NeedsApproval = true
		return preview, nil
	}

	tracked := importedFrom(state, path)
	present := make(map[string]bool, len(discovery.Aliases))
	for _, alias := range discovery.Aliases {
		present[alias.Name] = true
	}
	selection := make(map[string]bool, len(opts.Aliases))
	for _, alias := range opts.Aliases {
		if selection[alias] {
			continue
		}
		selection[alias] = true
		_, alreadyImported := tracked[alias]
		if !present[alias] && !(opts.Refresh && alreadyImported) {
			preview.addUnresolved(alias, nil, fmt.Errorf("alias is absent from %s", path))
		}
	}
	selected := func(alias string) bool { return len(selection) == 0 || selection[alias] }

	resolved := false
	inactive := make(map[string]bool)
	for _, alias := range discovery.Aliases {
		existing := tracked[alias.Name]
		if !selected(alias.Name) || (len(existing) != 0 && !opts.Refresh) {
			continue
		}
		resolver := i.Resolver
		resolver.TraceHostMatches = alias.Conditional
		effective, err := resolveImport(ctx, resolver, path, alias.Name)
		if err != nil {
			preview.addUnresolved(alias.Name, effective.Diagnostics, err)
			continue
		}
		resolved = true
		if alias.Conditional && !matchedAlias(alias, effective) {
			inactive[alias.Name] = true
			if len(existing) == 0 {
				preview.Changes = append(preview.Changes, ImportChange{
					Alias: alias.Name, Kind: ImportInactive, Error: "OpenSSH did not apply the alias's Host declaration",
					Diagnostics: effective.Diagnostics,
				})
			}
			continue
		}
		if len(existing) == 0 {
			existing = []Profile{{}}
		}
		baseline, err := importBaseline(effective)
		if err != nil {
			preview.addUnresolved(alias.Name, effective.Diagnostics, err)
			continue
		}
		for _, p := range existing {
			if err := preview.addBaseline(alias.Name, p, baseline, effective.Diagnostics); err != nil {
				preview.addUnresolved(alias.Name, effective.Diagnostics, err)
			}
		}
	}

	if opts.Refresh {
		for _, p := range state.Profiles {
			source := p.Source
			if source == nil || source.ConfigPath != path || source.Missing ||
				(present[source.Alias] && !inactive[source.Alias]) || !selected(source.Alias) {
				continue
			}
			// If no remaining alias exercised the OpenSSH parser, validate the
			// source before interpreting its lack of aliases as a removal.
			if !resolved && !preview.unresolved {
				effective, err := resolveImport(ctx, i.Resolver, path, source.Alias)
				if err != nil {
					preview.addUnresolved(source.Alias, effective.Diagnostics, err)
					continue
				}
				resolved = true
			}
			after := *source
			after.Missing = true
			preview.updates = append(preview.updates, importUpdate{id: p.ID, before: cloneSource(source), after: after})
			preview.Changes = append(preview.Changes, ImportChange{
				Alias: source.Alias, ID: p.ID, Kind: ImportMissing, Previous: cloneBaseline(source.Baseline),
			})
		}
	}
	if err := ctx.Err(); err != nil {
		return preview, err
	}
	preview.reviewAdditionNames(state)
	preview.ready = true
	return preview, nil
}

func (p *ImportPreview) reviewAdditionNames(state State) {
	state.Profiles = append([]Profile(nil), state.Profiles...)
	for _, change := range p.Changes {
		if change.Kind == ImportAdded {
			state.Profiles = append(state.Profiles, Profile{ID: change.ID, Name: change.Alias})
		}
	}
	for i, change := range p.Changes {
		if change.Kind != ImportAdded {
			continue
		}
		if err := state.CheckNewName(change.ID, change.Alias); err != nil {
			p.Changes[i].Error = err.Error()
			if p.nameConflict == nil {
				p.nameConflict = err
			}
		}
	}
}

func resolveImport(ctx context.Context, resolver sshconfig.Resolver, configPath, alias string) (sshconfig.Effective, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return resolver.Resolve(ctx, configPath, alias)
}

func matchedAlias(alias sshconfig.Alias, effective sshconfig.Effective) bool {
	for _, declaration := range alias.Locations {
		for _, match := range effective.Matched {
			if declaration.Line == match.Line && filepath.Clean(declaration.Path) == filepath.Clean(match.Path) {
				return true
			}
		}
	}
	return false
}

func (p *ImportPreview) addBaseline(alias string, existing Profile, baseline Baseline, diagnostics []sshconfig.Diagnostic) error {
	source := Source{ConfigPath: p.ConfigPath, Alias: alias, Baseline: baseline}
	if existing.Source != nil && reflect.DeepEqual(*existing.Source, source) {
		return nil
	}
	entry := existing
	entry.Source = &source
	change := ImportChange{Alias: alias, Kind: ImportUpdated, Baseline: cloneBaseline(baseline), Diagnostics: diagnostics}
	if existing.Source == nil {
		id, err := NewID()
		if err != nil {
			return err
		}
		entry.ID, entry.Name = id, alias
		change.Kind = ImportAdded
	} else {
		change.Previous = cloneBaseline(existing.Source.Baseline)
		change.Conflicts = importConflicts(existing, baseline)
	}
	if err := entry.Validate(); err != nil {
		return err
	}
	change.ID = entry.ID
	p.Changes = append(p.Changes, change)
	p.updates = append(p.updates, importUpdate{id: entry.ID, before: cloneSource(existing.Source), after: source})
	return nil
}

func (p *ImportPreview) addUnresolved(alias string, diagnostics []sshconfig.Diagnostic, err error) {
	p.unresolved = true
	p.Changes = append(p.Changes, ImportChange{
		Alias: alias, Kind: ImportUnresolved, Error: err.Error(), Diagnostics: diagnostics,
	})
}

// Apply installs the reviewed baselines as one update. It keeps the current
// overrides and desired state, and detects overlapping baseline refreshes.
func (p ImportPreview) Apply(state State) (State, error) {
	if p.NeedsApproval {
		return state, ErrMatchExecApproval
	}
	if !p.ready || p.unresolved {
		return state, ErrImportUnresolved
	}
	if p.nameConflict != nil {
		return state, p.nameConflict
	}
	if len(p.updates) == 0 {
		return state, nil
	}
	tracked := importedFrom(state, p.ConfigPath)
	next := state
	next.Profiles = append([]Profile(nil), state.Profiles...)
	index := make(map[ID]int, len(state.Profiles))
	for n, profile := range state.Profiles {
		index[profile.ID] = n
	}
	for _, update := range p.updates {
		n, exists := index[update.id]
		source := cloneSource(&update.after)
		if update.before == nil {
			if exists || len(tracked[update.after.Alias]) != 0 {
				return state, ErrImportStale
			}
			if err := next.CheckNewName(update.id, source.Alias); err != nil {
				return state, err
			}
			next.Profiles = append(next.Profiles, Profile{ID: update.id, Name: source.Alias, Source: source})
			index[update.id] = len(next.Profiles) - 1
		} else {
			if !exists || n >= len(state.Profiles) || !reflect.DeepEqual(state.Profiles[n].Source, update.before) {
				return state, ErrImportStale
			}
			next.Profiles[n].Source = source
		}
	}
	return next, nil
}

func importedFrom(state State, path string) map[string][]Profile {
	result := make(map[string][]Profile)
	for _, profile := range state.Profiles {
		if profile.Source == nil || profile.Source.ConfigPath != path {
			continue
		}
		alias := profile.Source.Alias
		result[alias] = append(result[alias], profile)
	}
	return result
}

func importBaseline(effective sshconfig.Effective) (Baseline, error) {
	connection, err := ConnectionFromConfig(effective)
	if err != nil {
		return Baseline{}, err
	}
	base := Baseline{Connection: connection, Options: make(map[string][]string)}
	for _, option := range effective.Options {
		base.Options[option.Key] = append(base.Options[option.Key], option.Value)
		var kind ForwardKind
		switch option.Key {
		case "localforward":
			kind = ForwardLocal
		case "remoteforward":
			kind = ForwardRemote
		case "dynamicforward":
			kind = ForwardDynamic
		default:
			continue
		}
		forward, err := ParseForward(kind, option.Value)
		if err != nil {
			return Baseline{}, fmt.Errorf("unsupported %s %q: %w", option.Key, option.Value, err)
		}
		base.Forwards = append(base.Forwards, forward)
	}
	return base, nil
}

// ConnectionFromConfig extracts numeric destination settings from ssh -G.
func ConnectionFromConfig(effective sshconfig.Effective) (Connection, error) {
	port, err := strconv.ParseUint(effective.First("port"), 10, 16)
	if err != nil || port == 0 {
		return Connection{}, errors.New("OpenSSH returned an invalid destination port")
	}
	return Connection{Host: effective.First("hostname"), User: effective.First("user"), Port: uint16(port)}, nil
}

func importConflicts(p Profile, next Baseline) []string {
	prior := p.Source.Baseline
	var conflicts []string
	if p.Overrides.Connection != nil && prior.Connection != next.Connection {
		conflicts = append(conflicts, "connection")
	}
	if p.Overrides.Route.Mode != RouteInherit &&
		(optionsChanged(prior, next, "proxycommand") || optionsChanged(prior, next, "proxyjump")) {
		conflicts = append(conflicts, "route")
	}
	if p.Overrides.Forwards != nil && !reflect.DeepEqual(prior.Forwards, next.Forwards) {
		conflicts = append(conflicts, "forwards")
	}
	if p.Overrides.Policy != nil &&
		(optionsChanged(prior, next, "serveraliveinterval") || optionsChanged(prior, next, "serveralivecountmax")) {
		conflicts = append(conflicts, "policy")
	}
	return conflicts
}

func optionsChanged(prior, next Baseline, name string) bool {
	return !reflect.DeepEqual(prior.Options[name], next.Options[name])
}

func cloneBaseline(b Baseline) *Baseline {
	b.Options = cloneOptions(b.Options)
	b.Forwards = cloneForwards(b.Forwards)
	return &b
}

func cloneSource(s *Source) *Source {
	if s == nil {
		return nil
	}
	copy := *s
	copy.Baseline = *cloneBaseline(s.Baseline)
	return &copy
}
