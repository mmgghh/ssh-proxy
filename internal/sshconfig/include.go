package sshconfig

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

func includePattern(name, home string) (string, error) {
	if name == "" {
		return "", errors.New("empty path")
	}
	switch {
	case filepath.IsAbs(name):
		return name, nil
	case name[0] != '~':
		// Relative paths in user configs, even nested files and configs
		// selected with -F, are relative to ~/.ssh.
		return filepath.Join(home, ".ssh") + "/" + name, nil
	default:
		account, rest, _ := strings.Cut(name[1:], "/")
		if account != "" {
			u, err := user.Lookup(account)
			if err != nil {
				if _, unknown := err.(user.UnknownUserError); unknown {
					return name, nil // A missing tilde expansion never matches.
				}
				return "", err
			}
			home = u.HomeDir
		}
		if rest == "" {
			return home, nil
		}
		return home + "/" + rest, nil
	}
}

func globInclude(pattern string) ([]string, error) {
	if !filepath.IsAbs(pattern) {
		return nil, nil
	}
	segments := strings.Split(strings.TrimPrefix(pattern, "/"), "/")
	for i, segment := range segments {
		normalized, err := normalizeIncludeSegment(segment)
		if err != nil {
			return nil, err
		}
		segments[i] = normalized
	}
	paths, err := expandInclude("/", segments)
	sort.Strings(paths)
	return paths, err
}

// OpenSSH uses libc glob, whose bracket-negation marker is !. Go uses ^.
// Report unsupported expressions up front, even when the path has no matches.
func normalizeIncludeSegment(segment string) (string, error) {
	if !strings.ContainsAny(segment, "[\\") {
		return segment, nil
	}
	var normalized strings.Builder
	inBracket, first := false, false
	for i := 0; i < len(segment); i++ {
		char := segment[i]
		if char == '\\' && i+1 < len(segment) {
			normalized.WriteString(segment[i : i+2])
			i++
			first = false
			continue
		}
		if !inBracket && char == '[' {
			normalized.WriteByte(char)
			inBracket, first = true, true
			if i+1 < len(segment) && (segment[i+1] == '!' || segment[i+1] == '^') {
				normalized.WriteByte('^')
				i++
			}
			continue
		}
		if inBracket && char == '[' && i+1 < len(segment) && strings.ContainsRune(":.=", rune(segment[i+1])) {
			return "", fmt.Errorf("unsupported POSIX bracket expression in Include glob %q", segment)
		}
		if inBracket && char == ']' {
			if first {
				normalized.WriteByte('\\')
			} else {
				inBracket = false
			}
		}
		normalized.WriteByte(char)
		first = false
	}
	result := normalized.String()
	if _, err := filepath.Match(result, ""); err != nil {
		return "", fmt.Errorf("invalid Include glob %q: %w", segment, err)
	}
	return result, nil
}

// filepath.Glob ignores directory read errors and matches hidden names. Use
// filepath.Match on each segment and retain errors so refresh can fail safely.
func expandInclude(parent string, segments []string) ([]string, error) {
	if len(segments) == 0 {
		_, err := os.Lstat(parent)
		if missingPath(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return []string{parent}, nil
	}
	segment := segments[0]
	rest := segments[1:]
	prefix := parent
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	if !strings.ContainsAny(segment, "*?[\\") {
		return expandInclude(prefix+segment, rest)
	}
	names, err := os.ReadDir(parent)
	if missingPath(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, entry := range names {
		name := entry.Name()
		if strings.HasPrefix(name, ".") && !strings.HasPrefix(segment, ".") && !strings.HasPrefix(segment, "\\.") {
			continue
		}
		match, err := filepath.Match(segment, name)
		if err != nil {
			return nil, fmt.Errorf("invalid glob %q: %w", segment, err)
		}
		if match {
			paths, err := expandInclude(prefix+name, rest)
			if err != nil {
				return nil, err
			}
			out = append(out, paths...)
		}
	}
	return out, nil
}

func missingPath(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}
