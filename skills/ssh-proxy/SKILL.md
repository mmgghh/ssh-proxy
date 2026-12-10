---
name: ssh-proxy
description: Inspect and manage saved tunnels with the ssh-proxy CLI. Use for SSH Proxy profile inventory, TCP or SOCKS forwarding, tunnel state and diagnostics, profile edits, and OpenSSH imports.
---

# SSH Proxy

Use the CLI from the account that owns the running daemon. It reads the
daemon socket for status and applies profile changes through the daemon.
Run `ssh-proxy COMMAND --help` to check the installed version's options.
If the daemon is unavailable, check that it is running and that both
processes use the same `XDG_RUNTIME_DIR`. In standard Android Termux,
leave it unset in both sessions to use the app-private default.

## Inspect profiles and tunnels

1. Run `ssh-proxy list --json` for an inventory. It returns an array,
   including `[]` for an empty inventory. Use each profile's `id` in
   follow-up commands. If starting with a name or SSH alias, resolve it with
   `ssh-proxy status --json PROFILE` and use the returned ID. Names and
   aliases are case-sensitive and can be ambiguous.
2. Read `status.desired_on` as the requested state and `status.state` as
   the observed state. For `backoff` or `failed`, check
   `status.last_error` and run `ssh-proxy history PROFILE_ID` for recent
   events. `status.retry_at` is useful when a retry is scheduled.
   `status.health` reports the application probe, which may be disabled.
3. Use `forwards` for effective saved settings. Treat a null list as empty.
   Each item has `kind` (`local`, `remote`, or `dynamic`), a `listen`
   endpoint and an optional fixed `target`. An omitted listen host uses
   OpenSSH's default bind address. `*` requests a wildcard bind.
   A dynamic forward or remote forward without a target is SOCKS.
4. For a remote listen port of `0`, check `allocated_ports` for the
   assigned port while running. The object's string keys are zero-based
   indexes into the launch configuration. After saved settings change,
   those indexes may differ from the current `forwards`. Use the recorded
   launch commands in `ssh-proxy status --text PROFILE_ID` to inspect the
   running attempt's forwards.

Check the command's exit code before decoding stdout. Exit code `1`
signals an operational failure such as an unavailable daemon. Code `2`
signals invalid usage. Read stderr for the error. On older releases that
lack `--json`, plain `list` and `status PROFILE` return the same JSON.

## Apply requested changes

- Use `register --name NAME --host HOST` for a manual profile or
  `register --name NAME -- ssh [OPTIONS] DESTINATION` for an existing SSH
  command. New profiles start off.
- Review current `overrides` with `status --json` before editing.
  `edit PROFILE_ID --overrides JSON` replaces the entire override object.
  The `-L`, `-R`, and `-D` edit flags together replace the forward list.
  Preserve prior settings outside the requested change.
- Use `import --alias ALIAS` for OpenSSH discovery and `refresh --alias ALIAS`
  for changes to an imported source. OpenSSH resolution with
  `--allow-match-exec` can execute config commands. Use it when that
  execution is authorized, review the resolved preview, and apply the reviewed
  token with `apply TOKEN`. Use `export --output FILE [PROFILE ...]` and
  `import --file FILE` for saved-profile transfers.
- After `on`, `off`, or `reconnect`, recheck the observed state. An
  acknowledgment means the daemon accepted the request. Reconnect applies
  saved changes to a running tunnel and briefly interrupts traffic.
  Verify forwarding by testing traffic from the listener's intended side
  when the task calls for a connectivity check.
