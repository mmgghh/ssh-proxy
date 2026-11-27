// Package sshconfig discovers literal aliases in OpenSSH user configuration
// and delegates effective configuration resolution to the installed client.
package sshconfig

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"unicode"
)

// Location identifies a source directive.
type Location struct {
	Path string
	Line int
}

// Alias names a literal Host entry and records all its declarations.
type Alias struct {
	Name        string
	Path        string
	Line        int
	Locations   []Location
	Conditional bool // All declarations require checking which blocks OpenSSH applies.
}

// Diagnostic is a message with an optional source location.
type Diagnostic struct {
	Path    string
	Line    int
	Message string
}

// Discovery contains candidate aliases and notices for the import preview.
type Discovery struct {
	Aliases     []Alias
	Diagnostics []Diagnostic
	MayExecute  bool
}

// Discover reads the supplied OpenSSH user config and its Includes. It does
// not invoke OpenSSH or evaluate Match commands. A discovery error means the
// aliases may be incomplete and must not be used to detect removed profiles.
func Discover(configPath string) (Discovery, error) {
	home, err := sshHome()
	if err != nil {
		return Discovery{}, err
	}
	return discover(configPath, home)
}

func discover(configPath, home string) (Discovery, error) {
	path, err := absoluteConfig(configPath)
	if err != nil {
		return Discovery{}, err
	}
	state := discoveryScan{
		home:      home,
		openFiles: make(map[string]bool),
		names:     make(map[string]int),
	}
	if path == filepath.Join(home, ".ssh", "config") {
		state.result.MayExecute = true
		state.note(path, 0, "Resolving the default user configuration also reads system configuration, which may contain Match exec")
	}
	if err := state.readFile(path, nil); err != nil {
		return state.result, err
	}
	for _, alias := range state.result.Aliases {
		if alias.Conditional {
			state.note(alias.Path, alias.Line, fmt.Sprintf("Alias %q depends on conditional Host or Match rules", alias.Name))
		}
	}
	return state.result, nil
}

type condition struct {
	hosts []string
	match bool
}

type discoveryScan struct {
	home      string
	openFiles map[string]bool
	names     map[string]int
	result    Discovery
}

func (scan *discoveryScan) readFile(path string, parents []condition) error {
	if len(scan.openFiles) > 16 {
		return fmt.Errorf("%s: too many recursive configuration includes", path)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if scan.openFiles[resolved] {
		return fmt.Errorf("%s: configuration include cycle", path)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s: expected a regular SSH configuration file", path)
	}
	file, err := os.Open(resolved)
	if err != nil {
		return err
	}
	defer file.Close()
	scan.openFiles[resolved] = true
	defer delete(scan.openFiles, resolved)

	current := condition{}
	reader := bufio.NewScanner(file)
	reader.Buffer(make([]byte, 4096), 1024*1024)
	for line := 1; reader.Scan(); line++ {
		key, rest := configDirective(reader.Text())
		switch key {
		case "host", "include", "match":
		default:
			continue
		}
		args, err := configArguments(rest)
		if err != nil {
			return fmt.Errorf("%s:%d: %s: %w", path, line, key, err)
		}
		if len(args) == 0 {
			return fmt.Errorf("%s:%d: %s requires an argument", path, line, key)
		}
		switch key {
		case "host":
			for _, arg := range args {
				if arg == "" {
					return fmt.Errorf("%s:%d: empty Host pattern", path, line)
				}
			}
			current = condition{hosts: args}
			scan.addAliases(path, line, args, parents)
		case "match":
			current = condition{match: len(args) != 1 || !strings.EqualFold(args[0], "all")}
			if hasMatchExec(rest) {
				scan.result.MayExecute = true
				scan.note(path, line, "Resolving effective options may execute Match exec")
			}
		case "include":
			if err := scan.includeFiles(args, append(parents, current)); err != nil {
				return fmt.Errorf("%s:%d: Include: %w", path, line, err)
			}
		}
	}
	if err := reader.Err(); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func (scan *discoveryScan) addAliases(path string, line int, patterns []string, parents []condition) {
	for _, name := range patterns {
		if strings.HasPrefix(name, "!") || strings.ContainsAny(name, "*?") {
			continue
		}
		if !validAlias(name) {
			scan.note(path, line, fmt.Sprintf("Unsupported literal SSH alias %q", name))
			continue
		}
		conditional := !matchesHost(name, patterns)
		for _, parent := range parents {
			conditional = conditional || parent.match || len(parent.hosts) != 0 && !matchesHost(name, parent.hosts)
		}
		location := Location{Path: path, Line: line}
		if index, exists := scan.names[name]; exists {
			alias := &scan.result.Aliases[index]
			alias.Conditional = alias.Conditional && conditional
			for _, declaration := range alias.Locations {
				if declaration == location {
					location = Location{}
					break
				}
			}
			if location.Path != "" {
				alias.Locations = append(alias.Locations, location)
			}
			continue
		}
		scan.names[name] = len(scan.result.Aliases)
		scan.result.Aliases = append(scan.result.Aliases, Alias{
			Name: name, Path: path, Line: line, Locations: []Location{location}, Conditional: conditional,
		})
	}
}

func (scan *discoveryScan) includeFiles(patterns []string, parents []condition) error {
	for _, name := range patterns {
		pattern, err := includePattern(name, scan.home)
		if err != nil {
			return err
		}
		paths, err := globInclude(pattern)
		if err != nil {
			return err
		}
		for _, path := range paths {
			if err := scan.readFile(path, parents); err != nil {
				return err
			}
		}
	}
	return nil
}

func (scan *discoveryScan) note(path string, line int, message string) {
	scan.result.Diagnostics = append(scan.result.Diagnostics, Diagnostic{Path: path, Line: line, Message: message})
}

func sshHome() (string, error) {
	// OpenSSH gets the user's home directory from the account record.
	account, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("find OpenSSH home directory: %w", err)
	}
	return account.HomeDir, nil
}

// DefaultConfigPath returns the user config path that OpenSSH loads without -F.
func DefaultConfigPath() (string, error) {
	home, err := sshHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".ssh", "config"), nil
}

func absoluteConfig(path string) (string, error) {
	if path == "" {
		return "", errors.New("SSH config path is required")
	}
	return filepath.Abs(path)
}

func validAlias(name string) bool {
	return name != "" && !strings.HasPrefix(name, "-") && !strings.ContainsAny(name, "/@") &&
		strings.IndexFunc(name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) == -1
}
