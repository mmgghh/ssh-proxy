package supervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/profile"
)

// Each session occupies the profile's listener until Close returns.
type recordingTransport struct {
	mu         sync.Mutex
	active     map[profile.ID]bool
	starts     map[profile.ID][]profile.Effective
	duplicates int
}

type recordingSession struct {
	done  chan error
	close func()
}

func (s *recordingSession) Done() <-chan error { return s.done }
func (s *recordingSession) Close()             { s.close() }

func newRecordingTransport() *recordingTransport {
	return &recordingTransport{active: make(map[profile.ID]bool), starts: make(map[profile.ID][]profile.Effective)}
}

func (t *recordingTransport) Start(ctx context.Context, id profile.ID, settings profile.Effective) (Session, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if t.active[id] {
		t.duplicates++
		return nil, ErrForward
	}
	t.active[id] = true
	t.starts[id] = append(t.starts[id], settings)
	return &recordingSession{done: make(chan error), close: func() {
		t.mu.Lock()
		delete(t.active, id)
		t.mu.Unlock()
	}}, nil
}

func openTestManager(t *testing.T, store profile.Store, transport Transport) *Manager {
	t.Helper()
	manager, err := OpenManager(store, transport, RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	return manager
}

func managerState(t *testing.T, m *Manager, id profile.ID, want State) View {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		view, err := m.Status(id)
		if err != nil {
			t.Fatal(err)
		}
		if view.Status.State == want {
			return view
		}
		if time.Now().After(deadline) {
			t.Fatalf("wanted %s, got %+v", want, view.Status)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestManagerRestoresDesiredStateAndPinsSettings(t *testing.T) {
	store := profile.Store{Path: filepath.Join(t.TempDir(), "state.json")}
	transport := newRecordingTransport()
	m := openTestManager(t, store, transport)
	policy := profile.DefaultPolicy()
	p, err := m.Register("fixture", profile.Connection{Host: "original.example"}, profile.Overrides{Policy: &policy})
	if err != nil {
		t.Fatal(err)
	}
	p.Overrides.Policy.Keepalive.Count = 10
	policy.Keepalive.Count = 7
	if m.State().Profiles[0].Overrides.Policy.Keepalive.Count != 3 {
		t.Fatal("registration retained caller-owned policy")
	}
	if err := m.SetDesired(p.ID, true); err != nil {
		t.Fatal(err)
	}
	managerState(t, m, p.ID, StateRunning)
	overrides := m.State().Profiles[0].Overrides
	overrides.Connection = &profile.Connection{Host: "updated.example"}
	if err := m.Edit(p.ID, "updated", overrides); err != nil {
		t.Fatal(err)
	}
	overrides.Connection.Host = "mutated.example"
	transport.mu.Lock()
	initial := transport.starts[p.ID]
	transport.mu.Unlock()
	if len(initial) != 1 || initial[0].Connection.Host != "original.example" {
		t.Fatalf("edit changed active snapshot: %+v", initial)
	}
	if err := m.Reconnect(p.ID); err != nil {
		t.Fatal(err)
	}
	managerState(t, m, p.ID, StateRunning)
	m.Close()
	m = openTestManager(t, store, transport)
	managerState(t, m, p.ID, StateRunning)
	if err := m.SetDesired(p.ID, false); err != nil {
		t.Fatal(err)
	}
	m.Close()
	m = openTestManager(t, store, transport)
	v := managerState(t, m, p.ID, StateOff)
	if v.Profile.DesiredOn || v.Status.DesiredOn || v.Profile.Name != "updated" {
		t.Fatalf("restored %+v", v)
	}
	if !errors.Is(m.Reconnect(p.ID), ErrDisabled) {
		t.Fatal("reconnect enabled an off profile")
	}
	transport.mu.Lock()
	defer transport.mu.Unlock()
	starts := transport.starts[p.ID]
	if len(starts) != 3 || starts[1].Connection.Host != "updated.example" || starts[2].Connection.Host != "updated.example" || transport.duplicates != 0 || len(transport.active) != 0 {
		t.Fatalf("launches=%d duplicates=%d active=%v", len(starts), transport.duplicates, transport.active)
	}
}

func TestManagerConcurrentToggleRefreshAndShutdown(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "config")
	write := func(host string) {
		t.Helper()
		if err := os.WriteFile(config, []byte("Host fixture\n Hostname "+host+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("before.example")
	store := profile.Store{Path: filepath.Join(dir, "state.json")}
	transport := newRecordingTransport()
	m := openTestManager(t, store, transport)
	preview := func() profile.ImportPreview {
		t.Helper()
		p, err := (profile.Importer{}).Preview(context.Background(), m.State(), config, profile.ImportOptions{AllowMatchExec: true, Refresh: true})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if err := m.Apply(preview()); err != nil {
		t.Fatal(err)
	}
	id := m.List()[0].Profile.ID
	write("after.example")
	refresh := preview()
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				var err error
				switch i % 4 {
				case 0:
					err = m.SetDesired(id, (j+i)%2 == 0)
				case 1:
					err = m.Reconnect(id)
					if errors.Is(err, ErrDisabled) {
						err = nil
					}
				case 2:
					err = m.Apply(refresh)
					if errors.Is(err, profile.ErrImportStale) {
						err = nil
					}
				case 3:
					// Returned definitions and history belong to the caller.
					m.List()[0].Profile.Source.Baseline.Options["user"] = []string{"observer"}
					_, err = m.History(id)
				}
				if err != nil {
					t.Errorf("concurrent operation: %v", err)
				}
			}
		}(i)
	}
	wg.Wait()
	if err := m.SetDesired(id, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Reconnect(id); err != nil {
		t.Fatal(err)
	}
	managerState(t, m, id, StateRunning)
	if err := os.WriteFile(config, []byte("Host another\n Hostname another.example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.Apply(preview()); err != nil {
		t.Fatal(err)
	}
	v := managerState(t, m, id, StateRunning)
	if !v.Profile.Source.Missing || v.Profile.Source.Baseline.Connection.Host != "after.example" {
		t.Fatalf("missing source not retained: %+v", v)
	}
	m.Close()
	if err := m.SetDesired(id, false); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed manager returned %v", err)
	}
	m = openTestManager(t, store, transport)
	v = managerState(t, m, id, StateFailed)
	if !v.Status.DesiredOn || v.Status.LastError != FailureSourceMissing {
		t.Fatalf("missing restore: %+v", v.Status)
	}
	if err := m.SetDesired(id, false); err != nil {
		t.Fatal(err)
	}
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if transport.duplicates != 0 || len(transport.active) != 0 {
		t.Fatalf("duplicates=%d active=%v", transport.duplicates, transport.active)
	}
}

func TestManagerSaveFailurePreservesRuntime(t *testing.T) {
	dir := t.TempDir()
	store := profile.Store{Path: filepath.Join(dir, "state.json")}
	m := openTestManager(t, store, newRecordingTransport())
	p, err := m.Register("fixture", profile.Connection{Host: "host.example"}, profile.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	if err := m.SetDesired(p.ID, true); !errors.Is(err, profile.ErrUnsafeState) {
		t.Fatalf("enable with unsafe directory: %v", err)
	}
	v := managerState(t, m, p.ID, StateOff)
	if v.Profile.DesiredOn {
		t.Fatal("failed save changed desired state")
	}
}

func TestManagerResolvesExactIDNameAndAlias(t *testing.T) {
	store := profile.Store{Path: filepath.Join(t.TempDir(), "state.json")}
	first := profile.Profile{ID: "0123456789abcdef0123456789abcdef", Name: "ops / internal", Manual: profile.Connection{Host: "host.example"}}
	second := profile.Profile{
		ID: "0123456789abcdef0123456789abcdee", Name: "shared",
		Source: &profile.Source{ConfigPath: "/home/test/config", Alias: "shared", Baseline: profile.Baseline{Connection: first.Manual}},
	}
	third := profile.Profile{ID: "0123456789abcdef0123456789abcded", Name: string(first.ID), Manual: first.Manual}
	fourth := profile.Profile{ID: "0123456789abcdef0123456789abcdec", Name: first.Name, Manual: first.Manual}
	if err := store.Save(profile.State{Version: profile.CurrentVersion, Profiles: []profile.Profile{first, second, third, fourth}}); err != nil {
		t.Fatal(err)
	}
	m := openTestManager(t, store, newRecordingTransport())

	_, err := m.Resolve(first.Name)
	if !errors.Is(err, ErrAmbiguous) || !strings.Contains(err.Error(), string(first.ID)) ||
		!strings.Contains(err.Error(), string(fourth.ID)) || !strings.Contains(err.Error(), first.Name) {
		t.Fatalf("ambiguous legacy name: %v", err)
	}
	for selector, want := range map[string]profile.ID{string(first.ID): first.ID, "shared": second.ID} {
		view, err := m.Resolve(selector)
		if err != nil || view.Profile.ID != want {
			t.Fatalf("resolve %q: %+v (%v), want %s", selector, view, err, want)
		}
	}
	if err := m.Edit(second.ID, "Another / Name", profile.Overrides{}); err != nil {
		t.Fatal(err)
	}
	for _, selector := range []string{"Another / Name", "shared", string(second.ID)} {
		view, err := m.Resolve(selector)
		if err != nil || view.Profile.ID != second.ID {
			t.Fatalf("resolve %q after rename: %+v (%v)", selector, view, err)
		}
	}
	if _, err := m.Resolve("another / name"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("case-insensitive lookup: %v", err)
	}
}

func TestManagerConcurrentNamesHaveOneOwner(t *testing.T) {
	for _, rename := range []bool{false, true} {
		name := "register versus register"
		if rename {
			name = "rename versus register"
		}
		t.Run(name, func(t *testing.T) {
			m := openTestManager(t, profile.Store{Path: filepath.Join(t.TempDir(), "state.json")}, newRecordingTransport())
			conn := profile.Connection{Host: "host.example"}
			existing, err := m.Register("Original", conn, profile.Overrides{})
			if err != nil {
				t.Fatal(err)
			}
			start := make(chan struct{})
			results := make(chan error, 2)
			go func() {
				<-start
				_, err := m.Register("Shared", conn, profile.Overrides{})
				results <- err
			}()
			go func() {
				<-start
				if rename {
					results <- m.Edit(existing.ID, "Shared", profile.Overrides{})
					return
				}
				_, err := m.Register("Shared", conn, profile.Overrides{})
				results <- err
			}()
			close(start)

			var successes, conflicts int
			for j := 0; j < 2; j++ {
				err := <-results
				switch {
				case err == nil:
					successes++
				case strings.Contains(err.Error(), "Shared"):
					conflicts++
				default:
					t.Fatalf("unexpected operation result: %v", err)
				}
			}
			if successes != 1 || conflicts != 1 {
				t.Fatalf("successes %d, conflicts %d, want one of each", successes, conflicts)
			}
			if _, err := m.Register("shared", conn, profile.Overrides{}); err != nil {
				t.Fatalf("case-sensitive distinct name: %v", err)
			}
		})
	}
}

func TestManagerCanRepairLegacyDuplicateNames(t *testing.T) {
	store := profile.Store{Path: filepath.Join(t.TempDir(), "state.json")}
	conn := profile.Connection{Host: "host.example"}
	first := profile.Profile{ID: "0123456789abcdef0123456789abcdef", Name: "legacy", Manual: conn}
	second := profile.Profile{ID: "0123456789abcdef0123456789abcdee", Name: "legacy", Manual: conn}
	if err := store.Save(profile.State{Version: profile.CurrentVersion, Profiles: []profile.Profile{first, second}}); err != nil {
		t.Fatal(err)
	}
	m := openTestManager(t, store, newRecordingTransport())
	if err := m.Edit(first.ID, "legacy", profile.Overrides{Route: profile.Route{Mode: profile.RouteDirect}}); err != nil {
		t.Fatalf("edit that preserves the existing name: %v", err)
	}
	if _, err := m.Register("unrelated", conn, profile.Overrides{}); err != nil {
		t.Fatalf("unrelated registration: %v", err)
	}
	if err := m.Edit(second.ID, "fixed", profile.Overrides{}); err != nil {
		t.Fatalf("repair duplicate name by ID: %v", err)
	}
	current, err := m.Resolve("legacy")
	if err != nil || current.Profile.ID != first.ID {
		t.Fatalf("legacy name after repair: %+v (%v)", current, err)
	}
}

func TestManagerDeletesAndCleansUpOnlyAfterSave(t *testing.T) {
	dir := t.TempDir()
	store := profile.Store{Path: filepath.Join(dir, "state.json")}
	transport := newRecordingTransport()
	m := openTestManager(t, store, transport)
	conn := profile.Connection{Host: "host.example"}
	active, err := m.Register("active", conn, profile.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	off, err := m.Register("off", conn, profile.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	survivor, err := m.Register("survivor", conn, profile.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetDesired(active.ID, true); err != nil {
		t.Fatal(err)
	}
	managerState(t, m, active.ID, StateRunning)
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	if err := m.Delete(active.ID); !errors.Is(err, profile.ErrUnsafeState) {
		t.Fatalf("delete with unsafe directory: %v", err)
	}
	managerState(t, m, active.ID, StateRunning)
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := m.Delete(active.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.Delete(off.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.Delete(active.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing profile: %v", err)
	}
	transport.mu.Lock()
	activeAfterDelete := transport.active[active.ID]
	transport.mu.Unlock()
	if activeAfterDelete {
		t.Fatal("deleted tunnel still holds its listener")
	}
	view, err := m.Status(survivor.ID)
	if err != nil || view.Profile.Name != "survivor" {
		t.Fatalf("following entry lost its profile: %+v (%v)", view, err)
	}
	m.Close()
	restarted := openTestManager(t, store, transport)
	if views := restarted.List(); len(views) != 1 || views[0].Profile.ID != survivor.ID {
		t.Fatalf("restart loaded deleted profiles: %+v", views)
	}
}

func TestManagerConcurrentDeleteAndSwitch(t *testing.T) {
	transport := newRecordingTransport()
	m := openTestManager(t, profile.Store{Path: filepath.Join(t.TempDir(), "state.json")}, transport)
	p, err := m.Register("fixture", profile.Connection{Host: "host.example"}, profile.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 12)
	for i := 0; i < cap(results); i++ {
		go func(i int) {
			<-start
			switch i % 3 {
			case 0:
				results <- m.Delete(p.ID)
			case 1:
				results <- m.SetDesired(p.ID, true)
			default:
				results <- m.SetDesired(p.ID, false)
			}
		}(i)
	}
	close(start)
	for i := 0; i < cap(results); i++ {
		if err := <-results; err != nil && !errors.Is(err, ErrNotFound) {
			t.Fatalf("concurrent action: %v", err)
		}
	}
	if len(m.List()) != 0 {
		t.Fatal("concurrent operations left the profile registered")
	}
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if len(transport.active) != 0 {
		t.Fatalf("concurrent operations leaked a tunnel: %v", transport.active)
	}
}

func TestManagerDeleteCancelsRetry(t *testing.T) {
	store := profile.Store{Path: filepath.Join(t.TempDir(), "state.json")}
	clock := newTestClock()
	m, err := OpenManager(store, testTransport(func(context.Context, profile.ID, profile.Effective) (Session, error) {
		return nil, ErrForward
	}), RuntimeOptions{Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	p, err := m.Register("retrying", profile.Connection{Host: "host.example"}, profile.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetDesired(p.ID, true); err != nil {
		t.Fatal(err)
	}
	managerState(t, m, p.ID, StateBackoff)
	if err := m.Delete(p.ID); err != nil {
		t.Fatal(err)
	}
	clock.mu.Lock()
	defer clock.mu.Unlock()
	if len(clock.timers) != 0 {
		t.Fatalf("deletion left %d retry timers active", len(clock.timers))
	}
}
