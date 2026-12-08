package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/mmgghh/ssh-proxy/internal/control"
	"github.com/mmgghh/ssh-proxy/internal/profile"
)

func exportProfiles(ctx context.Context, client control.Client, args []string, out io.Writer) error {
	flags := newFlags("export", "[--output FILE] [PROFILE ...]")
	path := flags.String("output", "", "Write to a new file (defaults to standard output)")
	help, err := parse(flags, args, out)
	if err != nil || help {
		return err
	}
	if flags.NFlag() != 0 && *path == "" {
		return usageError("--output requires a nonempty file path")
	}
	bundle, err := client.ExportProfiles(ctx, flags.Args())
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if len(data) > profile.MaxBundleBytes {
		return errors.New("profile file exceeds 16 MiB; select fewer profiles")
	}
	if *path == "" {
		_, err := out.Write(data)
		return err
	}
	file, err := os.OpenFile(*path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	if closeErr := file.Close(); writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
		if err := os.Remove(*path); err != nil {
			return fmt.Errorf("write export %q: %w (could not remove incomplete file: %v)", *path, writeErr, err)
		}
		return fmt.Errorf("write export %q: %w", *path, writeErr)
	}
	_, err = fmt.Fprintf(out, "Exported %d profile(s) to %s\n", len(bundle.Profiles), *path)
	return err
}

func importProfiles(ctx context.Context, client control.Client, path string, out io.Writer) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	bundle, err := profile.DecodeBundle(file)
	if err != nil {
		return fmt.Errorf("read profile file %q: %w", path, err)
	}
	if err := client.ImportProfiles(ctx, bundle); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Imported %d profile(s) in the off state\n", len(bundle.Profiles))
	return err
}
