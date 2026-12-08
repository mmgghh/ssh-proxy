package supervisor

import (
	"fmt"

	"github.com/mmgghh/ssh-proxy/internal/profile"
)

func (m *Manager) ExportProfiles(selectors []string) (profile.Bundle, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	selected := m.state.Profiles
	if len(selectors) != 0 {
		selected = make([]profile.Profile, 0, len(selectors))
		seen := make(map[profile.ID]bool, len(selectors))
		for _, selector := range selectors {
			p, err := m.resolveProfile(selector)
			if err != nil {
				return profile.Bundle{}, fmt.Errorf("select profile %q: %w", selector, err)
			}
			if !seen[p.ID] {
				selected = append(selected, p)
				seen[p.ID] = true
			}
		}
	}
	bundle := profile.Bundle{Version: profile.BundleVersion, Profiles: make([]profile.Profile, len(selected))}
	for index, p := range selected {
		p.DesiredOn = false
		bundle.Profiles[index] = p.Clone()
	}
	return bundle, nil
}

func (m *Manager) ImportProfiles(bundle profile.Bundle) error {
	if err := bundle.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	next := m.state
	next.Profiles = make([]profile.Profile, len(m.state.Profiles), len(m.state.Profiles)+len(bundle.Profiles))
	copy(next.Profiles, m.state.Profiles)
	names := make(map[string]bool, cap(next.Profiles))
	for _, p := range next.Profiles {
		names[p.Name] = true
	}
	for _, p := range bundle.Profiles {
		if m.entries[p.ID] != nil {
			return fmt.Errorf("profile ID %q already exists", p.ID)
		}
		if m.deleting[p.ID] {
			return fmt.Errorf("profile ID %q is still shutting down; retry after deletion completes", p.ID)
		}
		if names[p.Name] {
			return next.CheckNewName(p.ID, p.Name)
		}
		p.DesiredOn = false
		next.Profiles = append(next.Profiles, p.Clone())
		names[p.Name] = true
	}
	return m.save(next)
}
