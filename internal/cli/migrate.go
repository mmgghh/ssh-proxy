package cli

import (
	"context"
	"io"

	"github.com/mmgghh/ssh-proxy/internal/migrate"
)

func migrationPreview(ctx context.Context, args []string, out io.Writer) error {
	flags := newFlags("migrate", "--unit UNIT [OPTIONS]")
	var options migrate.Options
	flags.Var((*aliases)(&options.Units), "unit", "Service unit to inspect (repeatable)")
	flags.Var((*aliases)(&options.Watchdogs), "watchdog", "Independent restarter unit to inspect in the same systemd manager (repeatable)")
	flags.BoolVar(&options.System, "system", false, "Use the system manager (defaults to the user manager)")
	flags.StringVar(&options.ConfigPath, "config", "", "Expected trusted SSH config path (defaults to the unit's -F or the user's SSH config)")
	flags.BoolVar(&options.AllowMatchExec, "allow-match-exec", false, "Allow OpenSSH to run commands from trusted Match exec rules while resolving alias settings")
	help, err := parse(flags, args, out)
	if err != nil || help {
		return err
	}
	if flags.NArg() != 0 || len(options.Units) == 0 {
		return usageError("expected --unit UNIT (see migrate --help)")
	}
	for _, name := range options.Units {
		if !migrate.ValidUnitName(name, true) {
			return usageError("--unit requires a literal .service name")
		}
	}
	for _, name := range options.Watchdogs {
		if !migrate.ValidUnitName(name, false) {
			return usageError("--watchdog requires a literal systemd unit name")
		}
	}
	result, err := migrate.Preview(ctx, options)
	if err != nil {
		return err
	}
	return writeJSON(out, result)
}
