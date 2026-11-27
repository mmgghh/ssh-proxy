package profile

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestStoreRoundTrip(t *testing.T) {
	store := Store{Path: filepath.Join(t.TempDir(), "private", "state.json")}
	profile := exampleImportedProfile(t)
	profile.Overrides.Forwards = &ForwardSet{}
	policy := DefaultPolicy()
	policy.Probe = &ProbePolicy{Endpoint: Endpoint{Host: "::1", Port: 8080}, Interval: 12 * time.Second, Timeout: 2 * time.Second, FailureThreshold: 3}
	profile.Overrides.Policy = &policy
	profile.Overrides.Route = Route{Mode: RouteDirect, Jumps: []Connection{}}
	want := State{Version: CurrentVersion, Profiles: []Profile{profile}}
	if err := store.Save(want); err != nil {
		t.Fatal(err)
	}
	got, err := store.Load()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Load() = %#v, %v, want %#v", got, err, want)
	}
	for path, expected := range map[string]os.FileMode{store.Path: 0600, filepath.Dir(store.Path): 0700} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != expected {
			t.Errorf("%s mode = %04o, want %04o", filepath.Base(path), mode, expected)
		}
	}
}

func TestStoreIgnoresInterruptedReplacement(t *testing.T) {
	store := Store{Path: filepath.Join(t.TempDir(), "state.json")}
	if err := os.WriteFile(filepath.Join(filepath.Dir(store.Path), ".state.json.partial"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	state, err := store.Load()
	if err != nil || state.Version != CurrentVersion || len(state.Profiles) != 0 {
		t.Fatalf("Load() after interrupted first save = %#v, %v", state, err)
	}
	profile := exampleImportedProfile(t)
	accepted := State{Version: CurrentVersion, Profiles: []Profile{profile}}
	if err := store.Save(accepted); err != nil {
		t.Fatal(err)
	}
	invalid := accepted
	invalid.Profiles = []Profile{{}}
	if err := store.Save(invalid); err == nil {
		t.Fatal("invalid replacement was accepted")
	}
	got, err := store.Load()
	if err != nil || !reflect.DeepEqual(got, accepted) {
		t.Fatalf("last completed save = %#v, %v", got, err)
	}
}

func TestStoreRejectsUnsupportedOrUnsafeState(t *testing.T) {
	store := Store{Path: filepath.Join(t.TempDir(), "state.json")}
	if err := os.WriteFile(store.Path, []byte(`{"version":99,"profiles":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("unsupported state: %v", err)
	}
	if err := os.Chmod(store.Path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(); !errors.Is(err, ErrUnsafeState) {
		t.Fatalf("public state: %v", err)
	}
	link := Store{Path: filepath.Join(filepath.Dir(store.Path), "link.json")}
	if err := os.Symlink(store.Path, link.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := link.Load(); !errors.Is(err, ErrUnsafeState) {
		t.Fatalf("symlink state: %v", err)
	}
}

func TestDefaultStatePath(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	got, err := DefaultStatePath()
	if want := filepath.Join(stateHome, "ssh-proxy", "state.json"); err != nil || got != want {
		t.Fatalf("DefaultStatePath() = %q, %v, want %q", got, err, want)
	}
	t.Setenv("XDG_STATE_HOME", "relative")
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	got, err = DefaultStatePath()
	if want := filepath.Join(userHome, ".local", "state", "ssh-proxy", "state.json"); err != nil || got != want {
		t.Fatalf("relative XDG_STATE_HOME: got %q, %v, want %q", got, err, want)
	}
}
