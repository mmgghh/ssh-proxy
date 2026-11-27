package profile

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const CurrentVersion = 1

var (
	ErrUnsupportedVersion = errors.New("unsupported state version")
	ErrUnsafeState        = errors.New("unsafe state path")
	ErrNameConflict       = errors.New("profile display name already in use")
)

type State struct {
	Version  int       `json:"version"`
	Profiles []Profile `json:"profiles"`
}

// CheckNewName checks an added or renamed profile against other owners.
// Unchanged names on loaded profiles may include legacy duplicates.
func (s State) CheckNewName(id ID, name string) error {
	var owners []string
	for _, p := range s.Profiles {
		if p.ID != id && p.Name == name {
			owners = append(owners, string(p.ID))
		}
	}
	if len(owners) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %q belongs to %s; choose another name", ErrNameConflict, name, strings.Join(owners, ", "))
}

// Store persists a state snapshot. The supervisor serializes changes to the snapshot.
type Store struct {
	Path string
}

func DefaultStatePath() (string, error) {
	if dir := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, "ssh-proxy", "state.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve state directory: %w", err)
	}
	return filepath.Join(home, ".local", "state", "ssh-proxy", "state.json"), nil
}

func (s Store) Load() (State, error) {
	if s.Path == "" {
		return State{}, errors.New("state file path is empty")
	}
	file, err := os.OpenFile(s.Path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		// Temporary files from incomplete replacements were never committed.
		return State{Version: CurrentVersion}, nil
	}
	if errors.Is(err, syscall.ELOOP) {
		return State{}, fmt.Errorf("%w: state file is a symlink", ErrUnsafeState)
	}
	if err != nil {
		return State{}, fmt.Errorf("open state file: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return State{}, fmt.Errorf("inspect state file: %w", err)
	}
	if info.Mode() != 0600 || !ownedByUser(info) {
		return State{}, fmt.Errorf("%w: state file must be a regular file owned by the user with mode 0600", ErrUnsafeState)
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return State{}, fmt.Errorf("read state file: %w", err)
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return State{}, fmt.Errorf("decode state file: %w", err)
	}
	if err := state.Validate(); err != nil {
		return State{}, err
	}
	return state, nil
}

// Save replaces the committed state atomically. If synchronizing the directory
// fails after replacement, reload the state to reconcile the caller's snapshot.
func (s Store) Save(state State) error {
	if s.Path == "" {
		return errors.New("state file path is empty")
	}
	if err := state.Validate(); err != nil {
		return err
	}
	dir := filepath.Dir(s.Path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	directory, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open state directory: %w", err)
	}
	defer directory.Close()
	info, err := directory.Stat()
	if err != nil {
		return fmt.Errorf("inspect state directory: %w", err)
	}
	if !info.IsDir() || !ownedByUser(info) || info.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("%w: state directory must be owned by the user and writable only by the owner", ErrUnsafeState)
	}
	file, err := os.CreateTemp(dir, "."+filepath.Base(s.Path)+".*")
	if err != nil {
		return fmt.Errorf("create temporary state file: %w", err)
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if err := file.Chmod(0600); err != nil {
		return fmt.Errorf("restrict temporary state permissions: %w", err)
	}
	if err := json.NewEncoder(file).Encode(state); err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync temporary state file: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close temporary state file: %w", err)
	}
	if err := os.Rename(file.Name(), s.Path); err != nil {
		return fmt.Errorf("replace state file: %w", err)
	}
	if err := directory.Sync(); err != nil {
		return fmt.Errorf("sync state directory after replacing state file: %w", err)
	}
	return nil
}

func (s State) Validate() error {
	if s.Version != CurrentVersion {
		return fmt.Errorf("%w: %d", ErrUnsupportedVersion, s.Version)
	}
	seen := make(map[ID]bool, len(s.Profiles))
	for i, profile := range s.Profiles {
		if err := profile.Validate(); err != nil {
			return fmt.Errorf("profile %d: %w", i+1, err)
		}
		if seen[profile.ID] {
			return fmt.Errorf("duplicate profile ID %q", profile.ID)
		}
		seen[profile.ID] = true
	}
	return nil
}

func ownedByUser(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid())
}
