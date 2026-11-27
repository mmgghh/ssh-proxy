//go:build !linux

package tui

import (
	"context"
	"errors"
	"os"

	"github.com/mmgghh/ssh-proxy/internal/control"
)

// Run reports that the interactive dashboard requires Linux terminal support.
func Run(context.Context, control.Client, *os.File, *os.File) error {
	return errors.New("the dashboard requires a Linux terminal")
}
