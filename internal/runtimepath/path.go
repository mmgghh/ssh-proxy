package runtimepath

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
)

const TermuxAppDataDir = "/data/data/com.termux"

// Dir resolves the directory shared by the daemon and its clients.
func Dir() (string, error) {
	return resolveDir(runtime.GOOS, os.Getenv("XDG_RUNTIME_DIR"))
}

func resolveDir(goos, configured string) (string, error) {
	if configured == "" && goos == "android" {
		return filepath.Join(TermuxAppDataDir, ".ssh-proxy-run"), nil
	}
	if !filepath.IsAbs(configured) {
		return "", errors.New("XDG_RUNTIME_DIR must name an absolute user runtime directory")
	}
	return filepath.Join(configured, "ssh-proxy"), nil
}
