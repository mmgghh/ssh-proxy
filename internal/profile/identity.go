package profile

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"unicode"
)

// ResolveIdentityFile expands a home-directory prefix and anchors a relative
// path in the client's working directory. An empty path clears the override.
func ResolveIdentityFile(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	if path[0] == '~' {
		name, rest, _ := strings.Cut(path[1:], "/")
		var home string
		if name == "" {
			var err error
			home, err = os.UserHomeDir()
			if err != nil {
				return "", err
			}
		} else {
			account, err := user.Lookup(name)
			if err != nil {
				return "", fmt.Errorf("expand identity path: %w", err)
			}
			home = account.HomeDir
		}
		path = filepath.Join(home, rest)
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return absolute, ValidateIdentityFile(absolute)
}

func ValidateIdentityFile(path string) error {
	if path != "" && (!filepath.IsAbs(path) || strings.IndexFunc(path, unicode.IsControl) >= 0) {
		return errors.New("identity file must be an absolute path without control characters")
	}
	return nil
}
