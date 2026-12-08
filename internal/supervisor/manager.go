// The manager owns the persisted definitions and one runtime per profile.
package supervisor

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/mmgghh/ssh-proxy/internal/profile"
)

var (
	ErrNotFound  = errors.New("profile not found")
	ErrAmbiguous = errors.New("ambiguous profile selector")
	ErrDisabled  = errors.New("profile is switched off")
	ErrClosed    = errors.New("supervisor is closed")
)

type View struct {
	Profile        profile.Profile `json:"profile"`
	Status         Status          `json:"status"`
	AllocatedPorts map[int]uint16  `json:"allocated_ports,omitempty"`
	SSHCommands    *CommandView    `json:"ssh_commands,omitempty"`
}

type managed struct {
	// Serialize persistence and the subsequent runtime action for this ID.
	// The index is guarded by Manager.mu.
	action sync.Mutex
	index  int
	run    *Runtime
}

type Manager struct {
	mu        sync.Mutex
	store     profile.Store
	state     profile.State
	entries   map[profile.ID]*managed
	transport Transport
	options   RuntimeOptions
	closed    bool
	done      chan struct{}
	deleting  map[profile.ID]bool
	deletions sync.WaitGroup
}

// OpenManager loads state and begins restoring enabled profiles asynchronously.
// The daemon acquires its single-instance lock before opening a manager.
func OpenManager(store profile.Store, transport Transport, opts RuntimeOptions) (*Manager, error) {
	if transport == nil {
		return nil, errors.New("SSH transport is required")
	}
	state, err := store.Load()
	if err != nil {
		return nil, err
	}
	m := &Manager{
		store: store, transport: transport, options: opts,
		done: make(chan struct{}), deleting: make(map[profile.ID]bool),
	}
	m.adopt(state)
	for _, p := range state.Profiles {
		if p.DesiredOn {
			launchProfile(m.entries[p.ID].run, p, false)
		}
	}
	return m, nil
}

func launchProfile(r *Runtime, p profile.Profile, reconnect bool) {
	if p.Source != nil && p.Source.Missing {
		r.Missing()
	} else if reconnect {
		r.Reconnect(p.Effective())
	} else {
		r.Start(p.Effective())
	}
}

// Close waits for every attempt and child without changing saved desired state.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		<-m.done
		return
	}
	m.closed = true
	entries := make([]*managed, 0, len(m.entries))
	for _, entry := range m.entries {
		entries = append(entries, entry)
	}
	m.mu.Unlock()

	var stopped sync.WaitGroup
	for _, entry := range entries {
		stopped.Add(1)
		go func(entry *managed) {
			defer stopped.Done()
			entry.action.Lock()
			defer entry.action.Unlock()
			entry.run.Off()
		}(entry)
	}
	stopped.Wait()
	m.deletions.Wait()
	close(m.done)
}

// State returns an independent snapshot for import previews outside the writer lock.
func (m *Manager) State() profile.State {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := profile.State{Version: m.state.Version, Profiles: make([]profile.Profile, len(m.state.Profiles))}
	for i, p := range m.state.Profiles {
		s.Profiles[i] = p.Clone()
	}
	return s
}

func (m *Manager) Register(name string, conn profile.Connection, overrides profile.Overrides) (profile.Profile, error) {
	return m.RegisterDestination(name, conn, overrides, nil)
}

func (m *Manager) RegisterDestination(name string, conn profile.Connection, overrides profile.Overrides, destination *profile.CommandDestination) (profile.Profile, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return profile.Profile{}, ErrClosed
	}
	next, p, err := profile.Register(m.state, name, conn, overrides, destination)
	if err != nil {
		return profile.Profile{}, err
	}
	next.Profiles[len(next.Profiles)-1] = p.Clone()
	if err := m.save(next); err != nil {
		return profile.Profile{}, err
	}
	return p.Clone(), nil
}

// Edit replaces the editable name and overrides. A running session retains its
// current settings until Reconnect or the next explicit off/on.
func (m *Manager) Edit(id profile.ID, name string, overrides profile.Overrides) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	e := m.entries[id]
	if e == nil {
		return ErrNotFound
	}
	p := m.state.Profiles[e.index]
	if p.Name != name {
		if err := m.state.CheckNewName(id, name); err != nil {
			return err
		}
	}
	p.Name, p.Overrides = name, overrides
	if err := p.Validate(); err != nil {
		return err
	}
	return m.save(m.replacing(e.index, p.Clone()))
}

func (m *Manager) Apply(preview profile.ImportPreview) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	next, err := preview.Apply(m.state)
	if err != nil {
		return err
	}
	return m.save(next)
}

// SetDesired persists the choice before starting a tunnel or stopping its children.
// Enabling returns after scheduling startup. Disabling waits for cleanup.
func (m *Manager) SetDesired(id profile.ID, on bool) error { return m.switchProfile(id, on, false) }

// Reconnect installs a fresh settings snapshot after the previous attempt is reaped.
func (m *Manager) Reconnect(id profile.ID) error { return m.switchProfile(id, true, true) }

// lockAction returns with both the entry action lock and m.mu held.
func (m *Manager) lockAction(id profile.ID) (*managed, error) {
	m.mu.Lock()
	e := m.entries[id]
	m.mu.Unlock()
	if e == nil {
		return nil, ErrNotFound
	}
	e.action.Lock()
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		e.action.Unlock()
		return nil, ErrClosed
	}
	if m.entries[id] != e {
		m.mu.Unlock()
		e.action.Unlock()
		return nil, ErrNotFound
	}
	return e, nil
}

func (m *Manager) switchProfile(id profile.ID, on, reconnect bool) error {
	e, err := m.lockAction(id)
	if err != nil {
		return err
	}
	defer e.action.Unlock()
	p := m.state.Profiles[e.index]
	if reconnect && !p.DesiredOn {
		m.mu.Unlock()
		return ErrDisabled
	}
	if !reconnect && p.DesiredOn == on {
		m.mu.Unlock()
		return nil
	}
	if p.DesiredOn != on {
		p.DesiredOn = on
		err = m.save(m.replacing(e.index, p))
	}
	committed := m.state.Profiles[e.index].DesiredOn == on
	m.mu.Unlock()
	if committed {
		if on {
			launchProfile(e.run, p, reconnect)
		} else {
			e.run.Off()
		}
	}
	return err
}

// Delete removes the saved definition before releasing its runtime resources.
func (m *Manager) Delete(id profile.ID) error {
	e, err := m.lockAction(id)
	if err != nil {
		return err
	}
	defer e.action.Unlock()

	next := m.state
	next.Profiles = append([]profile.Profile(nil), next.Profiles[:e.index]...)
	next.Profiles = append(next.Profiles, m.state.Profiles[e.index+1:]...)
	err = m.save(next)
	if m.entries[id] == e {
		m.mu.Unlock()
		return err
	}
	// Close shares the manager lock and must also wait for removed runtimes.
	m.deleting[id] = true
	m.deletions.Add(1)
	m.mu.Unlock()
	defer m.deletions.Done()
	e.run.Off()
	m.mu.Lock()
	delete(m.deleting, id)
	m.mu.Unlock()
	return err
}

func (m *Manager) replacing(index int, p profile.Profile) profile.State {
	next := m.state
	next.Profiles = append([]profile.Profile(nil), next.Profiles...)
	next.Profiles[index] = p
	return next
}

// save runs under mu. A directory sync error can occur after atomic replacement.
// In that case adopt the visible state and return the original durability error.
func (m *Manager) save(next profile.State) error {
	if reflect.DeepEqual(m.state, next) {
		return nil
	}
	if err := m.store.Save(next); err != nil {
		visible, reloadErr := m.store.Load()
		if reloadErr == nil && reflect.DeepEqual(visible, next) {
			m.adopt(visible)
		}
		return err
	}
	m.adopt(next)
	return nil
}

func (m *Manager) adopt(next profile.State) {
	entries := make(map[profile.ID]*managed, len(next.Profiles))
	for i, p := range next.Profiles {
		entry := m.entries[p.ID]
		if entry == nil {
			entry = &managed{run: NewRuntime(p.ID, m.transport, m.options)}
		}
		entry.index = i
		entries[p.ID] = entry
	}
	m.entries = entries
	m.state = next
}

func (m *Manager) view(e *managed) View {
	p := m.state.Profiles[e.index]
	status, ports, commands := e.run.snapshot()
	status.DesiredOn = p.DesiredOn
	view := View{Profile: p.Clone(), Status: status, AllocatedPorts: ports}
	if len(commands) != 0 {
		view.SSHCommands = &CommandView{Recorded: true, Commands: commands}
	} else if transport, ok := m.transport.(CommandTransport); ok {
		view.SSHCommands = &CommandView{Commands: transport.PlannedCommands(p.Effective())}
	}
	return view
}

func (m *Manager) List() []View {
	m.mu.Lock()
	defer m.mu.Unlock()
	views := make([]View, 0, len(m.state.Profiles))
	for _, p := range m.state.Profiles {
		views = append(views, m.view(m.entries[p.ID]))
	}
	return views
}

func (m *Manager) Status(id profile.ID) (View, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.entries[id]; e != nil {
		return m.view(e), nil
	}
	return View{}, ErrNotFound
}

// Resolve accepts an exact ID, display name, or OpenSSH source alias.
func (m *Manager) Resolve(selector string) (View, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, err := m.resolveProfile(selector)
	if err != nil {
		return View{}, err
	}
	return m.view(m.entries[p.ID]), nil
}

// resolveProfile runs with mu held.
func (m *Manager) resolveProfile(selector string) (profile.Profile, error) {
	if e := m.entries[profile.ID(selector)]; e != nil {
		return m.state.Profiles[e.index], nil
	}
	var matches []profile.Profile
	for _, p := range m.state.Profiles {
		if p.Name == selector || (p.Source != nil && p.Source.Alias == selector) {
			matches = append(matches, p)
		}
	}
	switch len(matches) {
	case 0:
		return profile.Profile{}, ErrNotFound
	case 1:
		return matches[0], nil
	default:
		labels := make([]string, 0, len(matches))
		for _, p := range matches {
			labels = append(labels, fmt.Sprintf("%s (%q)", p.ID, p.Name))
		}
		return profile.Profile{}, fmt.Errorf("%w %q: %s; use a profile ID", ErrAmbiguous, selector, strings.Join(labels, ", "))
	}
}

func (m *Manager) History(id profile.ID) ([]Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.entries[id]; e != nil {
		return e.run.History(), nil
	}
	return nil, ErrNotFound
}
