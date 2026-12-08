package openssh

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/profile"
	"github.com/mmgghh/ssh-proxy/internal/sshconfig"
	"github.com/mmgghh/ssh-proxy/internal/supervisor"
)

const termuxAppDataDir = "/data/data/com.termux"

func validSettings(id profile.ID, settings profile.Effective) bool {
	p := profile.Profile{
		ID: id, Name: "tunnel", Manual: settings.Connection,
		Overrides: profile.Overrides{
			IdentityFile: settings.IdentityFile,
			Route:        settings.Route, Forwards: &profile.ForwardSet{Items: settings.Forwards},
			Policy: &settings.Policy,
		},
	}
	if settings.ConfigPath != "" {
		p.Manual = profile.Connection{}
		p.Source = &profile.Source{
			Alias: settings.Alias, ConfigPath: settings.ConfigPath,
			Baseline: profile.Baseline{Connection: settings.Connection},
		}
	} else if settings.Alias != "" {
		p.CommandDestination = &profile.CommandDestination{Alias: settings.Alias}
	}
	return p.Validate() == nil
}

func (c Client) makeAttemptDir() (string, error) {
	runtimeDir := c.RuntimeDir
	if runtimeDir == "" {
		root := os.Getenv("XDG_RUNTIME_DIR")
		if root == "" {
			return "", configurationError("private runtime directory is unavailable")
		}
		runtimeDir = filepath.Join(root, "ssh-proxy")
	}
	if !shellSafePath(runtimeDir) {
		return "", configurationError("runtime directory must have a shell-safe absolute path")
	}
	var sandbox string
	if runtime.GOOS == "android" {
		sandbox = termuxAppDataDir
	}
	if !privateAncestors(filepath.Dir(runtimeDir), sandbox) {
		return "", configurationError("runtime directory has an unsafe parent")
	}
	if err := os.Mkdir(runtimeDir, 0700); err != nil && !os.IsExist(err) {
		return "", configurationError("cannot create private runtime directory")
	}
	info, err := os.Lstat(runtimeDir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 || owner(info) != os.Geteuid() {
		return "", configurationError("runtime directory must be owner-only")
	}
	attempt, err := os.MkdirTemp(runtimeDir, "a")
	if err != nil {
		return "", configurationError("cannot create SSH attempt directory")
	}
	return attempt, nil
}

func owner(info os.FileInfo) int {
	return int(info.Sys().(*syscall.Stat_t).Uid)
}

func privateAncestors(path, appSandbox string) bool {
	for {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() ||
			(info.Mode().Perm()&0022 != 0 && (path != "/tmp" || info.Mode()&os.ModeSticky == 0)) {
			return false
		}
		// Android isolates this app-owned directory from other app UIDs.
		// Its system-managed parents do not follow Linux home permissions.
		uid := owner(info)
		if path == appSandbox {
			return uid == os.Geteuid()
		}
		// Standard system directories can appear under an unmapped
		// UID inside a Linux user namespace. Intermediate directories
		// must still belong to this user or to root.
		if uid != 0 && uid != os.Geteuid() && !systemAncestor(path, info.Mode()) {
			return false
		}
		parent := filepath.Dir(path)
		if parent == path {
			return true
		}
		path = parent
	}
}

func systemAncestor(path string, mode os.FileMode) bool {
	switch path {
	case "/", "/run", "/run/user":
		return true
	case "/tmp":
		return mode&os.ModeSticky != 0
	default:
		return false
	}
}

// OpenSSH 9.2 inserts its executable and -F path unquoted into the implicit
// shell command used for ProxyJump. Ensure our generated inputs stay literal.
func shellSafePath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path &&
		strings.IndexFunc(path, func(r rune) bool {
			return !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
				(r >= '0' && r <= '9') || strings.ContainsRune("/._-", r))
		}) < 0
}

func prepareConfig(dir string, settings profile.Effective) (string, error) {
	// Use native config parsing for all authentication and trust options:
	// ssh -G does not retain quoting for lists of paths with whitespace.
	// Native ProxyJump helpers inherit this same -F file.
	var config strings.Builder
	fmt.Fprintf(&config, `Host *
  ControlPath none
  ControlMaster no
  ControlPersist no
  ForkAfterAuthentication no
  BatchMode yes
  NumberOfPasswordPrompts 0
  ConnectTimeout %d
  ConnectionAttempts 1
  ClearAllForwardings yes
  ExitOnForwardFailure yes
  PermitLocalCommand no
  Tunnel no
  LogLevel ERROR
  ServerAliveInterval %d
  ServerAliveCountMax %d
`, connectSeconds, settings.Policy.Keepalive.Interval/time.Second, settings.Policy.Keepalive.Count)

	defaultPath, err := sshconfig.DefaultConfigPath()
	if err != nil {
		return "", supervisor.ErrConfiguration
	}
	source := settings.ConfigPath
	if source == "" {
		source = defaultPath
	}
	source, err = filepath.Abs(source)
	if err != nil {
		return "", supervisor.ErrConfiguration
	}
	info, err := os.Stat(source)
	if err == nil && info.Mode().IsRegular() {
		// An alias in the private directory lets OpenSSH Include the exact
		// path, including a path containing glob or whitespace characters.
		link := filepath.Join(dir, "source")
		if err := os.Symlink(source, link); err != nil {
			return "", supervisor.ErrConfiguration
		}
		fmt.Fprintf(&config, "  Include %s\n", link)
	} else if settings.ConfigPath != "" || !os.IsNotExist(err) {
		return "", configurationError("SSH source configuration is unavailable")
	}
	if source == defaultPath {
		systemConfig := "/etc/ssh/ssh_config"
		if runtime.GOOS == "android" {
			systemConfig = termuxAppDataDir + "/files/usr/etc/ssh/ssh_config"
		}
		fmt.Fprintf(&config, "  Include %s\n", systemConfig)
	}
	path := filepath.Join(dir, "config")
	if err := os.WriteFile(path, []byte(config.String()), 0600); err != nil {
		return "", supervisor.ErrConfiguration
	}
	return path, nil
}

func routeArgs(settings profile.Effective) []string {
	switch settings.Route.Mode {
	case profile.RouteDirect:
		// ProxyCommand=none, applied first, also suppresses ProxyJump.
		return []string{"-o", "ProxyCommand=none"}
	case profile.RouteJump:
		jumps := make([]string, 0, len(settings.Route.Jumps))
		for _, jump := range settings.Route.Jumps {
			host := strings.ReplaceAll(jump.Host, "%", "%%")
			if strings.Contains(host, ":") {
				host = "[" + host + "]"
			}
			if jump.User != "" {
				host = jump.User + "@" + host
			}
			if jump.Port != 0 {
				host += ":" + strconv.Itoa(int(jump.Port))
			}
			jumps = append(jumps, host)
		}
		return []string{"-J", strings.Join(jumps, ",")}
	default:
		// Imported baselines pin the chosen route even if the source
		// changes before the next attempt. Manual profiles can use native
		// route selection according to the matching user config.
		if settings.Options != nil {
			if jump := first(settings.Options, "proxyjump"); jump != "" {
				return []string{"-J", jump}
			}
			if command := first(settings.Options, "proxycommand"); command != "" {
				return []string{"-o", "ProxyCommand=" + command}
			}
			return []string{"-o", "ProxyCommand=none"}
		}
		return nil
	}
}

func first(options map[string][]string, name string) string {
	values := options[name]
	if len(values) > 0 {
		return values[0]
	}
	return ""
}
