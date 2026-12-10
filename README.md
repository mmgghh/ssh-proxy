# SSH Proxy – OpenSSH tunnel manager for Linux and Android

Save, start, and monitor SSH port forwards from a terminal dashboard or CLI.
A daemon supervises OpenSSH and restores enabled tunnel profiles when it
restarts. On Linux it can run as a systemd user service. On Android it runs
in Termux.

- Manage local TCP, remote TCP, and dynamic SOCKS forwarding, with direct
  connections or OpenSSH jump hosts.
- Import an existing `~/.ssh/config` host alias, save an `ssh` command as a
  profile, or enter the connection details manually.
- Check tunnel status from the dashboard or scripts. Preview and rehearse
  a move from an existing systemd tunnel unit before switching over.

Use it to reach a development service through an SSH host you administer or to
keep frequently used port forwards running after you close the dashboard.

[Android / Termux](#install-on-android-with-termux) · [Quick start](#quick-start) ·
[Build from source](#build-and-install-on-debian) · [Export and import profiles](#export-and-import-saved-profiles) ·
[Forwarding examples](#forwarding-examples) · [Troubleshooting](#operate-and-troubleshoot-tunnels) ·
[Migrate a systemd tunnel](#preview-and-rehearse-a-migration)

## Install on Debian or Ubuntu

The release package is built for **amd64**. On Debian 12 or later, or a
compatible Ubuntu release, download the `.deb` from the
[latest release](https://github.com/mmgghh/ssh-proxy/releases/latest), then
install it from the directory where you downloaded it:

```sh
sudo apt install ./ssh-proxy_*_amd64.deb
systemctl --user daemon-reload
systemctl --user enable --now ssh-proxy.service
ssh-proxy dashboard
```

Use the normal login account that will own the tunnels for the `systemctl`
and `ssh-proxy` commands; only the APT command needs `sudo`. APT installs
the required OpenSSH, systemd, D-Bus user session, and `iproute2` packages.
The service keeps enabled tunnels running after the dashboard closes.

## Quick start

Suppose an SSH host you can reach as `devhost` runs a development web service
on its loopback port 8000. With the daemon running, save a local port
forward, start it, and check its status.

```sh
ssh-proxy register --name dev-web -- ssh -NT -L 127.0.0.1:8080:127.0.0.1:8000 devhost
ssh-proxy on dev-web
ssh-proxy status --text dev-web
```

When the tunnel is running, open `http://127.0.0.1:8080`. Run
`ssh-proxy off dev-web` when you no longer need it. Replace `devhost` with
your own OpenSSH alias and choose a free local port.

SSH Proxy needs noninteractive OpenSSH authentication and a verified server
host key. If you already store your forwards in `~/.ssh/config`, see
[Import from OpenSSH config](#import-from-openssh-config).

## Update from a release

Download the new `.deb` from the [releases page](https://github.com/mmgghh/ssh-proxy/releases)
and install it with `sudo apt install ./ssh-proxy_*_amd64.deb`. Then run
`systemctl --user restart ssh-proxy.service` as the tunnel owner. This briefly
reconnects active tunnels; saved profiles remain in the user's state directory.

## Install on Android with Termux

Install the standard Termux app (`com.termux`) from [F-Droid][termux-fdroid]
or [Termux's GitHub releases][termux-releases]. SSH Proxy runs inside
Termux without root or systemd.

### 1. Install SSH Proxy

Open Termux and paste this block. It builds SSH Proxy in Termux's private
home directory and installs it as the `ssh-proxy` command.

```sh
pkg update && pkg install git golang openssh &&
  cd "$HOME" &&
  git clone https://github.com/mmgghh/ssh-proxy.git &&
  cd ssh-proxy &&
  go build -o "$PREFIX/bin/ssh-proxy" ./cmd/ssh-proxy
```

Confirm the installation with `ssh-proxy --help`.

### 2. Open the dashboard

In the first Termux session, start the daemon that manages the tunnels.
Leave this session open. It is normal for the command to stay running
without showing a prompt.

```sh
export XDG_RUNTIME_DIR="$HOME/.run"
mkdir -m 700 -p "$XDG_RUNTIME_DIR" && ssh-proxy daemon
```

Swipe in from the left edge of Termux and tap **New session**. In the new
session, use the same runtime directory and open the dashboard.

```sh
export XDG_RUNTIME_DIR="$HOME/.run"
ssh-proxy dashboard
```

Press `n` to add a profile, `i` to import one from `~/.ssh/config`, or
`q` to return to the shell. You can also manage profiles with the CLI from
this session. If you see “daemon unavailable,” check that the first session
is still running and both sessions use the same `XDG_RUNTIME_DIR`.

### 3. Try a tunnel

From the second session, run `ssh user@server.example.com exit` with your
own SSH login or alias. Verify the server's fingerprint before accepting a
new host key. Then try `ssh -o BatchMode=yes user@server.example.com exit`
with that same login. It should finish without asking for a password or
passphrase. If you use an SSH agent, start the daemon from a session that can
access it.

For example, if your SSH server runs a web service on its loopback port
8000, forward port 8080 on your phone to it. Replace the example SSH login
with your own.

```sh
ssh-proxy register --name phone-web -- ssh -NT -L 127.0.0.1:8080:127.0.0.1:8000 user@server.example.com
ssh-proxy on phone-web
ssh-proxy status --text phone-web
```

Once the profile is running, open `http://127.0.0.1:8080` in your phone's
browser. Run `ssh-proxy off phone-web` to turn the tunnel off.

### Stop, restart, or update

Quitting the dashboard leaves tunnels running. To stop the daemon and all
active tunnels, return to its session and press **Ctrl+C**. If Android stops
Termux or you reboot, repeat step 2. The daemon reconnects profiles you
left turned on.

To update, stop the daemon, then run this block before repeating step 2.
Saved profiles are kept.

```sh
cd "$HOME/ssh-proxy" &&
  git pull --ff-only &&
  go build -o "$PREFIX/bin/ssh-proxy" ./cmd/ssh-proxy
```

[termux-fdroid]: https://f-droid.org/packages/com.termux/
[termux-releases]: https://github.com/termux/termux-app/releases

## Build and install on Debian

Build from a source checkout on Debian 12 or later with Go 1.19 or later.

```sh
git clone https://github.com/mmgghh/ssh-proxy.git
cd ssh-proxy
```

```sh
sudo apt install build-essential dpkg-dev golang-go
dpkg-buildpackage -us -uc -b
sudo apt install "../ssh-proxy_$(dpkg-parsechangelog -SVersion)_$(dpkg --print-architecture).deb"
```

APT installs `iproute2` for the migration preview's local port conflict check.

From a login session under the account that will own the tunnels, run these
commands as that user.

```sh
systemctl --user daemon-reload
systemctl --user enable --now ssh-proxy.service
```

If the user bus is unavailable immediately after installing the dependencies,
log out and log back in. If you use an SSH agent, make sure its socket is
available to the user service. For an agent configured in the current shell,
run `systemctl --user import-environment SSH_AUTH_SOCK` and restart the service.
Authentication uses OpenSSH in batch mode. Set up your keys and verify the
server host key with OpenSSH before enabling a profile.

### Upgrade or reinstall an existing installation

From the updated source directory, rebuild the package. The build writes the
new `.deb` to the parent directory. Use `--reinstall` so APT installs the
fresh build even when its version matches the installed version.

```sh
dpkg-buildpackage -us -uc -b
sudo apt install --reinstall "../ssh-proxy_$(dpkg-parsechangelog -SVersion)_$(dpkg --print-architecture).deb"
```

After installation, run the following as the user who owns the tunnels.
Restarting loads the new daemon, briefly disconnects active tunnels and
reconnects profiles marked on. Saved profiles are preserved.

```sh
systemctl --user daemon-reload
systemctl --user restart ssh-proxy.service
ssh-proxy list --text
```

## Choose how to add a profile

| Starting point | Workflow |
| --- | --- |
| You already have a `Host` alias in OpenSSH config | [Import the alias](#import-from-openssh-config). |
| You already have an `ssh` tunnel command | [Register the SSH command](#register-from-ssh-arguments). |
| You know the server address, SSH user and port | [Register a manual profile](#register-a-manual-profile). |
| You have an SSH Proxy export file | [Import saved profiles](#export-and-import-saved-profiles). |
| You already have a profile and want to change it | [Edit the profile](#edit-a-profile). |
| A systemd unit already runs the tunnel | [Preview and rehearse a migration](#preview-and-rehearse-a-migration). |

New profiles start off. Profile commands accept a stable ID, an exact
display name, or an imported OpenSSH alias. Names and aliases are
case-sensitive. Quote names containing spaces and use
`ssh-proxy list --text` to find an ID.

Each new profile and rename needs an available display name. If an import
or refresh would add a profile whose name is already taken, rename the
existing profile or choose a different alias before applying. If a
selector matches multiple profiles, use an ID from the error or the list.
Repair duplicate names from older stores by running
`ssh-proxy edit PROFILE_ID --name 'New unique name'` for each profile you
want to rename.

Hostnames under `example.com` and the LAN addresses are examples. Use the
actual SSH endpoint, service address and port for your setup.

## Export and import saved profiles

Use a JSON file to back up profiles or move them between installations,
including Termux. Run each command while its local daemon is running.

```sh
ssh-proxy export --output work.json 'Work tunnel'
ssh-proxy export --output selected.json 'Work tunnel' 'Home SOCKS'
ssh-proxy export --output all-profiles.json
ssh-proxy import --file selected.json
```

Select profiles by exact name, ID, or OpenSSH alias. Leave out the selectors
to export all profiles. `--output` creates a private file and refuses to
overwrite an existing one. Omit it to write the JSON to standard output.

An import adds every profile in the file in the off state. A duplicate
name or ID rejects the entire import. If an older installation exported
profiles with the same name, give each a unique `name` in the JSON file.
Use `ssh-proxy list --text` to see the results and `ssh-proxy on PROFILE`
to start the tunnel you want.

The file includes saved connection settings, forwards, policy, and
references to local SSH config or identity files. Set up those files and
server host keys on the destination. If the paths differ, update
`config_path` or `identity_file` in the exported JSON before importing.
Only import files you trust and keep exports private. They can contain
SSH options and private hostnames. Private key files are never copied.

## Import from OpenSSH config

Import reads literal `Host` aliases in the user's `~/.ssh/config` and its
`Include` files. Wildcard blocks such as `Host *.example.com` contribute
settings to matching aliases. Create a literal `Host` entry if you want to
import a name currently covered only by a wildcard. OpenSSH resolves the
destination, configured forwarding, connection route and keepalive values.

For example, if both aliases already exist, add these two directives inside
the existing `Host moj.netherlands` block to keep the jump and SOCKS settings
in OpenSSH config.

```sshconfig
    ProxyJump tehran.tunnel
    DynamicForward 127.0.0.1:60890
```

To register the alias in one command, use `--allow-match-exec --apply`.
OpenSSH may run configured `Match exec` commands during resolution, so
use this with trusted config and include files.

```sh
ssh-proxy import --alias moj.netherlands --allow-match-exec --apply
ssh-proxy status --text moj.netherlands
```

For discovery only, run `ssh-proxy import --alias moj.netherlands`. To
review the resolved changes before saving, add `--allow-match-exec` and
omit `--apply`. You can apply that exact preview later with
`ssh-proxy apply TOKEN`, using the token from its JSON output.
Check the route and other OpenSSH options with
`ssh -G moj.netherlands` if needed. That command can also run `Match exec`.
For an alternate config, use `ssh -F "$HOME/.ssh/work.conf" -G work`.

Use repeated `--alias` flags to choose several aliases. Omit them to select
all discovered aliases. The jump alias can stay in SSH config as a connection
hop.

```sh
ssh-proxy import --alias work --alias staging
ssh-proxy import --alias work --alias staging --allow-match-exec
ssh-proxy import
ssh-proxy import --allow-match-exec
```

For an alternate file, carry the same `--config` path through discovery,
resolution and any later refresh. An alternate file follows the OpenSSH
`-F` behavior and skips the system SSH config.

Use `--apply` with `--allow-match-exec` to print the review and apply that
preview in one invocation.

```sh
ssh-proxy import --config "$HOME/.ssh/work.conf" --alias work --allow-match-exec --apply
```

Use `refresh` after editing the SSH config or its includes. Import adds new
aliases and skips existing imports from the selected path. Refresh can add
new aliases, update existing baselines, and mark missing or inactive sources.
It preserves profile IDs, names, desired state and overrides. Review
`conflicts` where an override covers a changed baseline value. A profile
marked `source_missing` remains in the list and is blocked from running
until its alias is restored and refreshed. An unresolved alias can prevent
the preview from being applied. Fix the reported problem or preview a
smaller selection. Generate a fresh preview if its token is stale, expired
or already used.

```sh
ssh-proxy refresh --alias moj.netherlands
ssh-proxy refresh --alias moj.netherlands --allow-match-exec --apply
```

In `ssh-proxy dashboard`, use `i` to import or `u` to refresh. Leave the
config path blank for the default, and enter space-separated aliases or leave
the selection blank for all. Press Enter for discovery, `y` to allow
resolution for trusted config, and `a` to apply the reviewed preview.

## Register from SSH arguments

If your usual command is `ssh -J tehran.tunnel -D 60890 moj.netherlands`,
put it after `--` and give the profile a unique name. Pass the command as
separate shell arguments. Registration saves the profile in the off state.

```sh
ssh-proxy register --name 'SOCKS via Tehran' -- ssh -J tehran.tunnel -D 60890 moj.netherlands
ssh-proxy status --text 'SOCKS via Tehran'
ssh-proxy on 'SOCKS via Tehran'
```

Use the display name for subsequent commands. The first status check shows
the planned SSH commands. Run it again after startup to see the commands
the daemon launched.

To combine local TCP, remote TCP and SOCKS forwarding, supply each forward
on the same command line. You can repeat each flag.

```sh
ssh-proxy register --name work -- ssh -NT -J bastion -L 8080:localhost:80 -R 0:localhost:3000 -D 1080 workhost
ssh-proxy status --text work
ssh-proxy on work
```

This opens local port 8080, requests an available remote port for the
service on port 3000, and opens a local SOCKS listener on port 1080.
Use `ssh-proxy status work` to see the server-assigned remote port in
`allocated_ports` while the tunnel is running.

Supply a destination key using `-i`, quoting the path if it contains spaces.

```sh
ssh-proxy register --name 'Work SOCKS' -- ssh -NT -i "$HOME/.ssh/work key" -D 127.0.0.1:1081 workhost
```

The profile stores the key path. OpenSSH reads the key and any configured
identities when it connects. Relative paths are resolved from the directory
where you run the CLI.

This example uses a nonstandard destination port, two jump hosts and custom keepalives.

```sh
ssh-proxy register --name staging -- ssh -NT -J ops@entry,relay \
  -p 2222 -o ServerAliveInterval=15 -o ServerAliveCountMax=3 \
  -L 127.0.0.1:15432:db.internal:5432 deploy@staging.example.com
```

OpenSSH uses matching config for unspecified destination settings at launch.
Pass `--allow-match-exec` before `--` to resolve and pin the destination
when registering. You can also supply `--config PATH` with that flag.
Use trusted config because OpenSSH can run configured `Match exec` rules
during resolution or launch. Run `ssh-proxy register --help` for the
supported SSH options.

## Register a manual profile

Pass the actual destination host, optional SSH login user and optional SSH
port. The port defaults to 22. If a username is omitted, OpenSSH supplies
the user according to its configuration and defaults. Use import for an
alias whose `HostName` or `Port` should come from OpenSSH config.

```sh
ssh-proxy register --name 'Build dashboard' --host build.example.com \
  --user deploy --port 2222 -i "$HOME/.ssh/deploy_key" -L 127.0.0.1:8080:127.0.0.1:80
```

You can register first and set the forwards later, or supply any combination
of repeatable `-L`, `-R` and `-D` options and an optional `--overrides`
object in one command. This registers a SOCKS tunnel to a server addressed
by hostname through an existing jump alias.

```sh
ssh-proxy register --name 'tehran.netherlands' --host netherlands \
  --overrides '{"connection":{"host":"netherlands","port":50500,"user":"siav"},"route":{"mode":"jump","jumps":[{"host":"tehran.tunnel"}]}}' \
  -D 0.0.0.0:60601
```

In the dashboard, press `n` to register, then select the profile and press
`e` to configure it.

## Edit a profile

Use `ssh-proxy status PROFILE` to review the current profile, its
effective settings and its `overrides`. Rename it with `--name`.

```sh
ssh-proxy edit moj.netherlands --name 'Netherlands SOCKS'
ssh-proxy edit 'Netherlands SOCKS' --identity-file "$HOME/.ssh/netherlands key"
ssh-proxy edit 'Netherlands SOCKS' --identity-file ''
```

Use an empty identity path to clear the profile's identity override.

Each `edit` command with `-L`, `-R` or `-D` replaces the entire forward
list. Include every forward you want to keep in that command. Other
overrides persist when you edit with these flags alone.

`--overrides` replaces the entire override object. Start with the existing
`overrides` from `status` when you want to retain custom settings. Edit the
JSON and pass it with `--overrides "$(cat overrides.json)"`. If you also
pass any forwarding flags, those flags supply the full forward list.

### Routes and connection overrides

For a fresh import of `moj.netherlands`, the following sets the equivalent
of `ssh -J tehran.tunnel -D 60890 moj.netherlands`. The explicit loopback
bind keeps the SOCKS listener local.

```sh
ssh-proxy edit PROFILE_ID \
  --overrides '{"route":{"mode":"jump","jumps":[{"host":"tehran.tunnel"}]}}' \
  -D 127.0.0.1:60890
```

Use `"route":{"mode":"direct"}` to bypass a configured proxy route. Omit
`route` or set it to `{}` to inherit. An imported profile inherits the
route resolved at import or refresh, including `ProxyJump` or
`ProxyCommand`. A manual profile can use the route configured for its
destination in the default OpenSSH config.

For multiple hops, list jump hosts in connection order. Each hop can specify
`user` and `port`. Leaving them out lets OpenSSH look them up for the jump
host. This example also shows how to override the destination with a complete
`connection` object. Omitting the destination port in that object uses 22.

```json
{
  "connection": {"host": "build.example.com", "user": "deploy", "port": 2222},
  "route": {
    "mode": "jump",
    "jumps": [
      {"host": "tehran.tunnel"},
      {"host": "bastion.example.com", "user": "ops", "port": 2222}
    ]
  }
}
```

The connection override replaces the destination settings as a whole. An
imported profile keeps its original alias for matching OpenSSH config.
Omit `connection` to use the imported baseline or manual registration again.

### Forward replacement and inheritance

In an override object, use `"forwards":{"items":[]}` to run with zero
forwards. Omit the `forwards` member to inherit the imported list. A manual
profile has an empty inherited list. To restore all inherited settings on
a profile, run `ssh-proxy edit PROFILE_ID --overrides '{}'`.

For example, this JSON sets one IPv4 SOCKS listener with no fixed target.
A fixed forward also has a `target` object with `host` and `port`.

```json
{
  "forwards": {
    "items": [
      {"kind": "dynamic", "listen": {"host": "0.0.0.0", "port": 60890}}
    ]
  }
}
```

### Keepalive, retry and health checks

The default keepalive sends a check every 15 seconds with a count of 2.
Imported OpenSSH keepalive values take precedence when they differ from
OpenSSH's unset values (`ServerAliveInterval 0` and `ServerAliveCountMax 3`).
To intentionally disable keepalives, set a profile policy override with an
interval of zero. The default retry policy starts at 1 second, caps the delay
at 15 seconds, resets the backoff after a 30-second stable run and uses 20%
jitter.

An explicit `policy` replaces that full policy. JSON durations are integers
in nanoseconds. The following example gives an HTTP health check on a local
HTTP forward at `127.0.0.1:8080`. HTTP probes expect a 2xx status. Omit
`path` for a TCP connection probe or omit `probe` to disable probing.

```json
{
  "policy": {
    "keepalive": {"interval_ns": 30000000000, "count": 3},
    "retry": {
      "enabled": true,
      "initial_delay_ns": 1000000000,
      "max_delay_ns": 60000000000,
      "stable_after_ns": 30000000000,
      "jitter": 0.2
    },
    "probe": {
      "endpoint": {"host": "127.0.0.1", "port": 8080},
      "path": "/health",
      "interval_ns": 10000000000,
      "timeout_ns": 2000000000,
      "failure_threshold": 3
    }
  }
}
```

### Edit in the dashboard

Select a profile and press `e`. Use `n` to change its display name, `i`
for the identity file, `r` for the route, `f` for forwards or `p` for
policy. Use Tab to move through form fields and Enter to finish a form. For a jump route, enter mode `jump`
and comma-separated hops in the form `[user@]host[:port]`. For policies,
use durations such as `10s` or `1m`.

In **Forwards**, press `r` if the list is inherited. This copies the current
list into an editable replacement. Press `a` to add a forward, `e` to edit
the selected forward, `x` to remove it, or `i` to restore inheritance.
In the forward form, choose `local`, `remote` or `dynamic`. Enter the same
endpoint spec as in the CLI examples below. You can also separate the listen
and target endpoints with a space, such as `127.0.0.1:8080 127.0.0.1:80`.
Press Esc to return to the editor, then `s` to save. Use CLI JSON to edit
the destination connection.

## Forwarding examples

These examples use `edit`. The same forward flags work with `register`.

| Type | Flag and example | Where traffic goes |
| --- | --- | --- |
| Local TCP | `-L 127.0.0.1:8080:127.0.0.1:80` | Listens on the SSH Proxy machine. The SSH server connects to its own port 80. |
| Remote TCP | `-R 127.0.0.1:9090:127.0.0.1:3000` | Listens on the SSH server. The SSH Proxy machine connects to its own port 3000. |
| Local SOCKS | `-D 127.0.0.1:60890` | Listens on the SSH Proxy machine. The SSH server connects to the destination requested by the SOCKS client. |
| Remote SOCKS | `-R 127.0.0.1:1080` | Listens on the SSH server. The SSH Proxy machine connects to the destination requested by the SOCKS client. |
| Server-assigned remote port | `-R 127.0.0.1:0:127.0.0.1:3000` | The SSH server chooses the listen port. Read `allocated_ports` in `status`, keyed by the forward's zero-based index. Port `0` also works for remote SOCKS. |

A fixed target can also be a different machine reachable from the side
making the connection. Use numeric ports and bracket IPv6 addresses in
endpoint specs. For example, `-L '[::1]:8080:[::1]:80'` binds to IPv6
loopback and targets IPv6 loopback on the server. SSH Proxy supports TCP
forwards. Unix-domain socket forwards are unsupported.

A port alone, such as `-D 60890`, uses the OpenSSH default bind behavior.
Use `127.0.0.1` for explicit IPv4 loopback, `[::1]` for IPv6 loopback,
or `0.0.0.0` for all IPv4 interfaces. The wildcard `*` requests all
addresses allowed for that forward. Quote specs containing `*` or IPv6
brackets in the shell.

Pass several flags in one edit to install a mixed set.

```sh
ssh-proxy edit PROFILE_ID \
  -L 127.0.0.1:8080:internal.example.com:80 \
  -R 127.0.0.1:9090:127.0.0.1:3000 \
  -D 127.0.0.1:60890
```

In OpenSSH config, the equivalent directives go under the destination alias.

```sshconfig
    LocalForward 127.0.0.1:8080 internal.example.com:80
    RemoteForward 127.0.0.1:9090 127.0.0.1:3000
    DynamicForward 127.0.0.1:60890
```

For a remote SOCKS listener, use `RemoteForward 127.0.0.1:1080` with just
the listen endpoint. Import or refresh the alias and use inherited forwards
to take the list from the config file.
[OpenSSH forwarding syntax](https://man.openbsd.org/ssh.1)

### Make a forwarded port accessible from the LAN

For a local SOCKS port, bind the listener to `0.0.0.0` to listen on all
IPv4 interfaces of the machine running SSH Proxy. For local TCP forwarding,
put `0.0.0.0` in the same first position. These are alternative edits.
Combine flags in one command if you want both listeners.

```sh
ssh-proxy edit PROFILE_ID -D 0.0.0.0:60890
ssh-proxy edit PROFILE_ID -L 0.0.0.0:8080:127.0.0.1:80
```

For an imported profile that inherits forwards, the SSH config directives
are `DynamicForward 0.0.0.0:60890` and
`LocalForward 0.0.0.0:8080 127.0.0.1:80`. In the dashboard, set **Endpoints**
to `0.0.0.0:60890` for a dynamic forward or
`0.0.0.0:8080 127.0.0.1:80` for a local forward.

Turn on the profile, or reconnect if it is already running. On the SSH Proxy
machine, run `ss -ltn 'sport = :60890'` to check for the IPv4 listener.
From another LAN device, use the SSH Proxy machine's LAN IP, such as
`192.168.1.20`, as the SOCKS host or HTTP address. Test the SOCKS listener
with curl.

```sh
curl --proxy socks5h://192.168.1.20:60890 https://example.com/
```

For the HTTP example, use `curl http://192.168.1.20:8080/`. A wildcard bind
also listens on other IPv4 interfaces. Limit inbound access to the trusted
LAN, especially for SOCKS, which allows reachable clients to use the proxy
without a separate login. You can bind to a single LAN interface by using
its address, such as `-D 192.168.1.20:60890`, and allow the port through the
host firewall for the intended clients.

For a **remote** forward, the LAN-facing listener belongs to the SSH server.
Use `-R 0.0.0.0:9090:127.0.0.1:3000` for fixed TCP or
`-R 0.0.0.0:1080` for remote SOCKS. The server must allow remote forwarding
and permit the requested bind address, typically with
`GatewayPorts clientspecified` in `sshd_config`. Check the listener and
firewall on that server and connect to its LAN IP.
[OpenSSH server forwarding settings](https://man.openbsd.org/sshd_config.5#GatewayPorts)

## Operate and troubleshoot tunnels

Use `ssh-proxy list --text` for a table with profile IDs, SSH aliases,
desired and observed state, probe health, the last error category, and the
configured forwarding endpoints. Each forward shows its kind, listener,
and fixed target or SOCKS mode. A remote listen port of `0` requests a
server-assigned port.

```sh
ssh-proxy list --text
ssh-proxy on 'Netherlands SOCKS'
ssh-proxy status --text moj.netherlands
ssh-proxy history 'Netherlands SOCKS'
ssh-proxy reconnect moj.netherlands
ssh-proxy off moj.netherlands
ssh-proxy delete 'Netherlands SOCKS'
```

Tunnel commands acknowledge a request. Check `status` for the result.
Reconnect a running tunnel to apply edits or an accepted refresh, then test
traffic through the forward. Deletion stops the tunnel, releases its
listeners and removes the managed profile from saved state. An imported
profile's source alias remains in OpenSSH config.

`status --text` and dashboard details show the commands in startup order,
including the master, readiness check and one command per forward.
The master uses a generated config with the profile policy and any matching
OpenSSH settings. The command view redacts inherited native proxy options.
Planned commands show placeholders for the config and socket. After a
launch, the view shows the paths and arguments from that attempt,
even after the tunnel stops and those files are removed. A new attempt
updates the view.

In the dashboard, use the arrow keys to select
a profile, Enter for details, `o` to turn it on, `x` to turn it off,
`r` to reconnect, `h` for history and `q` to quit. Tunnels keep running
while the daemon is active.

If a tunnel fails to start, use `history` to distinguish configuration,
authentication, host key and forwarding problems. For a forwarding error,
check for a port already in use on the listener's machine and confirm the
server allows the requested forwarding. If the listener is up but traffic
fails, test the fixed target from the side that makes the connection. For
a LAN connection, also check the bind address and the firewall on the
listener's machine.

### Use JSON in scripts and agents

`ssh-proxy list --json` writes an array of profile views, or `[]` when
there are no profiles. `ssh-proxy status --json PROFILE` writes one profile
view. Plain `list` and `status` produce the same JSON as their explicit
`--json` forms. Choose one output flag per command.

```sh
ssh-proxy list --json | jq '.[] | {id, name, forwards: (.forwards // []), status}'
ssh-proxy status --json PROFILE_ID
ssh-proxy history PROFILE_ID
```

Check the CLI exit code before consuming its output. Successful JSON
commands write to stdout and errors go to stderr. Exit code `1` indicates
an operational failure and `2` indicates invalid usage. When using a shell
pipeline, enable pipeline failure propagation if your shell supports it.

`status.desired_on` is the requested state and `status.state` is the
observed state. `forwards` contains the effective saved configuration.
`allocated_ports`, when present, maps zero-based forward indexes from the
running session's launch configuration to server-assigned ports. Saved
forwards can differ from launch settings after an edit or refresh.

The [SSH Proxy agent skill](skills/ssh-proxy/SKILL.md) documents how to
inspect profiles, interpret tunnel status and make changes through the CLI.
Load it from the repository or place its `ssh-proxy` directory in your
agent's skills directory.

## Preview and rehearse a migration

Run the preview from the account that will own the new profile. Select a
literal service name and any known restarter in the same manager. Repeat
`--unit` or `--watchdog` to inspect multiple units. This example uses
invented unit names.

```sh
ssh-proxy migrate --unit legacy-tunnel.service --watchdog legacy-watchdog.timer
```

Add `--system` for system units. The preview reads the manager's loaded
configuration and socket state without changing service or profile state.
It reports effective `ExecStart` argument boundaries, the main unit
fragment, and the applied drop-in paths. It also shows possible overlaps
between selected forwards and TCP listeners in the current network
namespace. A listener owned by the legacy tunnel can appear as an
overlap until cutover. Check remote listeners directly on the destination
and investigate activation by timers, NetworkManager dispatcher scripts,
or other schedulers. Use the correct manager for each restarter.

For a trusted configuration, rerun with `--allow-match-exec` to resolve
the alias and see the combined forward list and keepalive settings.
OpenSSH can execute configured `Match exec` commands during this step.
The preview uses the service's absolute `-F` path or the user's usual SSH
config. Use `--config /path/to/config` to check that the path is the one
you intend to review. Preview output can contain private hostnames, command
arguments, and key paths. Keep saved results in a private directory.

Read each candidate's `review` entries before using its `overrides`.
Manually review wrappers, unsupported service options, account and
environment changes, and privileged or wildcard listeners. In particular,
if the legacy unit passes `-J` or `-o ProxyJump`, compare the command's
route with the inherited alias route and set a jump-chain override if
needed. Review command-line identity or host-key options against the
profile's SSH config before starting the candidate.

### Cut over one profile

Rehearse this sequence on disposable units and endpoints first. The
following commands assume the legacy service and restarter are user
units. Use the matching manager if either belongs to the system manager.

1. Capture the former service and restarter state in a private directory.
   Record effective unit definitions, whether each unit is active or
   enabled, other activation mechanisms, and a successful data transfer
   through the old tunnel.

   ```sh
   work=$(mktemp -d)
   systemctl --user cat legacy-tunnel.service legacy-watchdog.timer > "$work/units.txt"
   systemctl --user show -p LoadState -p ActiveState -p SubState -p UnitFileState \
     -p FragmentPath -p DropInPaths -p TriggeredBy \
     legacy-tunnel.service legacy-watchdog.timer > "$work/state.txt"
   ```

2. Import the verified alias with `ssh-proxy import --alias ALIAS --allow-match-exec --apply`.
   Add `--config /path/to/config` for an alternate config. The imported
   profile starts off. Apply the reviewed candidate overrides using the alias
   with `ssh-proxy edit ALIAS --overrides "$overrides"`,
   where `overrides` holds the candidate's JSON `overrides` object. If the
   profile already exists, reconcile its current overrides and confirm it
   is off before editing.

3. After explicit approval for the cutover, suspend every independent
   restarter for this one tunnel. For a dedicated timer, stop it with
   `systemctl --user stop legacy-watchdog.timer` and confirm any handler
   already in flight has finished. Stop the old tunnel with
   `systemctl --user stop legacy-tunnel.service`. Confirm it remains
   inactive and its listeners have been released.

4. Run `ssh-proxy on ALIAS` and use `ssh-proxy status ALIAS` to
   confirm it reaches the running state. Repeat the same application-level
   transfer from step 1 and compare the result. If the service has several
   forwards, verify each one you expect to retain. Keep the legacy
   restarter suspended for as long as the new profile owns the ports.

### Roll back

1. Run `ssh-proxy off ALIAS`. Wait until it is off and its listeners
   have been released.
2. Restore the legacy unit to the prior active state you recorded. If it
   was active, start it with `systemctl --user start legacy-tunnel.service`
   and repeat the application-level transfer.
3. Restore each restarter to its prior state. For a previously active
   dedicated timer, run `systemctl --user start legacy-watchdog.timer`.
   Compare final unit and restarter states with the recorded snapshot.
   The rehearsal uses runtime stop and start operations. Review persistent
   activation separately before relying on this arrangement across reboots.

## Service maintenance and removal

```sh
systemctl --user status ssh-proxy.service
journalctl --user -u ssh-proxy.service
systemctl --user restart ssh-proxy.service
```

A restart disconnects active tunnels, then restores the profiles marked on.
To remove the package, first stop and disable the service in each account
that enabled it. Run the user commands from those accounts.

```sh
systemctl --user disable --now ssh-proxy.service
sudo apt remove ssh-proxy
systemctl --user daemon-reload
```

Package removal keeps profile data at
`${XDG_STATE_HOME:-$HOME/.local/state}/ssh-proxy/state.json`.

## Development

Update the [SSH Proxy agent skill](skills/ssh-proxy/SKILL.md) in the same
change whenever new development affects the CLI, JSON fields, profile
workflows, or tunnel diagnostics. Check the README examples and skill
commands against the current CLI before merging.

## License

[MIT](LICENSE)
