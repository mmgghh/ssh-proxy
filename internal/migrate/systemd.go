package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

const manager = "org.freedesktop.systemd1"

type Unit struct {
	Name         string    `json:"name"`
	LoadState    string    `json:"load_state"`
	ActiveState  string    `json:"active_state"`
	FileState    string    `json:"unit_file_state"`
	FragmentPath string    `json:"fragment_path"`
	NeedReload   bool      `json:"needs_daemon_reload,omitempty"`
	TriggeredBy  []string  `json:"triggered_by,omitempty"`
	DropInPaths  []string  `json:"drop_in_paths"`
	ExecStart    []Command `json:"exec_start,omitempty"`
	User         string    `json:"user,omitempty"`
	DynamicUser  bool      `json:"dynamic_user,omitempty"`
	Restart      string    `json:"restart,omitempty"`
}

type Command struct {
	Path          string   `json:"path"`
	Argv          []string `json:"argv"`
	IgnoreFailure bool     `json:"ignore_failure,omitempty"`
}

// ValidUnitName requires a literal qualified unit name, so it can never
// be interpreted as a command option or a pattern.
func ValidUnitName(name string, serviceOnly bool) bool {
	return len(name) <= 255 && unitName.MatchString(name) && (!serviceOnly || strings.HasSuffix(name, ".service"))
}

var unitName = regexp.MustCompile(`^(?:[A-Za-z0-9_.:@]|\\x[0-9a-fA-F]{2})(?:[A-Za-z0-9_.:@-]|\\x[0-9a-fA-F]{2})*\.(service|timer|path|socket|target|scope|slice|mount|automount|swap|device)$`)

type bus struct{ system bool }

func (b bus) query(ctx context.Context, signature string, target any, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	scope := "--user"
	if b.system {
		scope = "--system"
	}
	command := exec.CommandContext(ctx, "busctl", append([]string{scope, "--json=short"}, args...)...)
	raw, err := command.Output()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		if failed, ok := err.(*exec.ExitError); ok && len(failed.Stderr) > 0 {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(failed.Stderr)))
		}
		return err
	}
	var response struct {
		Type string
		Data json.RawMessage
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return fmt.Errorf("decode busctl response: %w", err)
	}
	if response.Type != signature || len(response.Data) == 0 || string(response.Data) == "null" {
		return fmt.Errorf("expected D-Bus type %s, received %q", signature, response.Type)
	}
	return json.Unmarshal(response.Data, target)
}

func (b bus) readUnit(ctx context.Context, name string, service bool) (Unit, []string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	unit := Unit{Name: name}
	var paths []string
	// LoadUnit asks systemd to resolve the unit and its drop-ins, including
	// inactive units. It does not start the unit or reload the manager.
	err := b.query(ctx, "o", &paths, "call", manager, "/org/freedesktop/systemd1",
		manager+".Manager", "LoadUnit", "s", name)
	if err != nil {
		return unit, nil, fmt.Errorf("read %s: %w", name, err)
	}
	if len(paths) != 1 || !strings.HasPrefix(paths[0], "/org/freedesktop/systemd1/unit/") {
		return unit, nil, fmt.Errorf("systemd returned an invalid path for %s", name)
	}
	prop := func(iface, key, typ string, dst any) error {
		if err := b.query(ctx, typ, dst, "get-property", manager, paths[0], manager+"."+iface, key); err != nil {
			return fmt.Errorf("read %s property %s: %w", name, key, err)
		}
		return nil
	}
	for _, field := range []struct {
		name string
		typ  string
		dst  any
	}{
		{"LoadState", "s", &unit.LoadState},
		{"ActiveState", "s", &unit.ActiveState},
		{"UnitFileState", "s", &unit.FileState},
		{"FragmentPath", "s", &unit.FragmentPath},
		{"DropInPaths", "as", &unit.DropInPaths},
		{"NeedDaemonReload", "b", &unit.NeedReload},
		{"TriggeredBy", "as", &unit.TriggeredBy},
	} {
		if err := prop("Unit", field.name, field.typ, field.dst); err != nil {
			return unit, nil, err
		}
	}
	if !service || unit.LoadState != "loaded" {
		return unit, nil, nil
	}
	var (
		execStart   [][]json.RawMessage
		workingDir  string
		rootDir     string
		rootImage   string
		group       string
		privateNet  bool
		environment []string
		envFiles    [][]json.RawMessage
		passEnv     []string
		unsetEnv    []string
		suppGroups  []string
	)
	for _, field := range []struct {
		name string
		typ  string
		dst  any
	}{
		{"ExecStart", "a(sasbttttuii)", &execStart},
		{"User", "s", &unit.User},
		{"DynamicUser", "b", &unit.DynamicUser},
		{"Restart", "s", &unit.Restart},
		{"Group", "s", &group},
		{"SupplementaryGroups", "as", &suppGroups},
		{"WorkingDirectory", "s", &workingDir},
		{"RootDirectory", "s", &rootDir},
		{"RootImage", "s", &rootImage},
		{"PrivateNetwork", "b", &privateNet},
		{"Environment", "as", &environment},
		{"EnvironmentFiles", "a(sb)", &envFiles},
		{"PassEnvironment", "as", &passEnv},
		{"UnsetEnvironment", "as", &unsetEnv},
	} {
		if err := prop("Service", field.name, field.typ, field.dst); err != nil {
			return unit, nil, err
		}
	}
	for _, row := range execStart {
		if len(row) != 10 {
			return unit, nil, fmt.Errorf("invalid ExecStart entry for %s", name)
		}
		var command Command
		for index, target := range []any{&command.Path, &command.Argv, &command.IgnoreFailure} {
			if err := json.Unmarshal(row[index], target); err != nil {
				return unit, nil, fmt.Errorf("decode ExecStart entry for %s: %w", name, err)
			}
		}
		unit.ExecStart = append(unit.ExecStart, command)
	}
	var review []string
	if len(environment)+len(envFiles)+len(passEnv)+len(unsetEnv) != 0 {
		review = append(review, "Unit configures its environment. Compare HOME, SSH_AUTH_SOCK and any other required variables before cutover.")
	}
	if workingDir != "" || rootDir != "" || rootImage != "" || privateNet {
		review = append(review, "Unit customizes its working directory, root or network namespace. Check the filesystem and network available to the new profile.")
	}
	if group != "" || len(suppGroups) != 0 {
		review = append(review, "Unit configures execution groups. Verify the new profile can access the required files and sockets.")
	}
	return unit, review, nil
}
