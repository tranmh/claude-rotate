# claude-rotate

Keeps a pool of Claude Code sign-ins and switches the active one automatically when it reaches 90% of its 5-hour or weekly usage limit. Optionally shares the pool between several of your own PCs through a network folder.

It is a single Go program with no dependencies outside the standard library.

> Rotating accounts to get past usage limits may conflict with Anthropic's terms or your organization's seat policy. Use it only with accounts that are yours.

## Requirements

- Go 1.22 or newer (to build); the `golang-go` package of Ubuntu 24.04 LTS is new enough
- The `claude` command on `PATH`
- Linux or Windows. macOS is not supported: Claude Code keeps its credentials in the Keychain there, not in a file.

## Install

Linux:

```bash
./install.sh                  # build, install to ~/.local/bin, start as a systemd user service
./install.sh /path/to/share   # the same, and sync with a network share
```

Windows:

```bat
install.bat                   rem build, install to %LOCALAPPDATA%\claude-rotate, start, start at logon
install.bat \\server\share    rem the same, and sync with a network share
```

Neither needs administrator rights. Both can be run again to update. Run again without a share path, they keep the share set earlier; to change it, pass the new path.

`install.bat` only starts `install.ps1`, which does the work and is written for Windows PowerShell 5.1, the version every Windows 10 and 11 has.

The Windows installer and the Windows-specific code have not been run on a Windows machine yet. The code compiles for Windows, and the installer's logic is tested on Linux with the registry, the user environment and process handling replaced by stand-ins (see Development).

## Adding accounts

Run `/login` (without a `/logout` before it, see [below](#a-pc-that-is-not-logged-in)) in Claude Code as each account while claude-rotate is running. Each one is captured into the pool within one check (5 minutes). Nothing else is needed.

## How it works

Every 5 minutes:

1. **Capture.** The credential in `~/.claude/.credentials.json` is copied into the pool, `~/.claude/.credentials.rotation.json`.
2. **Measure.** `claude -p "/usage"` is run and the `Current session` (5-hour) and `Current week` percentages are read. The weekly figure is the highest of the weekly lines.
3. **Rotate.** If either figure is at or above the threshold, the next account in the pool that is below it is written into `.credentials.json` and measured straight away. The switch also removes `oauthAccount` and `cachedUsageUtilization` from Claude Code's state file (`~/.claude.json`): Claude Code rebuilds both from the new credential, and with them left in place `/usage` would go on reporting the previous account's figures for about a minute. If it turns out to be full too, the one after it is tried.
4. **All full.** If every usable account is at or above the threshold, the least-used one is activated and a warning is sent: a log line, a desktop notification, and an entry in the log file. The warning repeats at most once an hour.

`/usage` reports the active account, so the figures of the others are last-known values: from when the account was last active on this PC or, with a share, from the PC it is active on now.

An account that nobody has measured for an hour is measured on the side, without making it active: `claude -p "/usage"` is run against a throwaway config directory (`.rotation-measure-*` inside `~/.claude`, deleted straight after) that holds only a copy of that credential. This happens before the rotation decision, so a switch goes to an account that is known to be free. Details:

- Accounts active on another PC arrive through the share every few minutes and are therefore never measured here. Only accounts that are active nowhere are.
- If the account's access token had expired, the CLI renews it during the check; the renewed copy replaces the old one in the pool and on the share.
- If the CLI cannot sign in with the credential (the server refuses to renew it, for example after a `/logout`), the account is marked invalid, as described under [Valid and invalid credentials](#valid-and-invalid-credentials). Any other failure, such as a timeout or a 429, is logged, changes nothing about the account, and is tried again after an hour.
- `-idle-interval` sets the hour (for example `-idle-interval 30m`); `-idle-interval 0` turns this off. The usage service refuses clients that ask too often (HTTP 429), so do not set it low.

A stored 5-hour figure older than 5 hours, or a weekly figure older than 7 days, counts as reset.

Every check ends with one log line listing the last-known usage of all accounts, so the log file shows how usage develops over time:

```
usage: 81dc3c0d/a19bd524 5h 10% week 19% (now) active | 81dc3c0d/54c391ef 5h 4% week 11% (3m ago) | 8fd66472/54c391ef 5h 0% week 0% (40m ago)
```

Accounts are named by the first eight characters of their account and organization id and, once known, by e-mail address and organization name:

```
account 81dc3c0d/54c391ef (jane@example.com, Example GmbH) (not active) marked invalid and will not be used: ...
```

The names come from Claude Code's own state file (`~/.claude.json`), which knows them for every account that has been logged in on that PC. They are stored in the pool, so with a share every PC shows them. An account whose name no PC knows yet is shown by its ids alone. The pool file, the share file and the log file therefore contain these e-mail addresses.

The time in brackets is the age of the figure; with a share, the figures of accounts that are active on other PCs come from those PCs. `grep 'usage:' ~/.claude/credentials-rotation.log` shows only these lines.

### Valid and invalid credentials

A credential is used only if it passes two checks:

- **Structure:** it has an access token, a refresh token and an account id, and its refresh token has not expired.
- **Live:** when it is switched in, or measured on the side while idle, the CLI must be able to sign in with it. When it is switched in, the usage check must succeed. If it fails while the previous account worked seconds earlier, the credential is treated as rejected. A check that says nothing about the credential does not count: a timeout, or `/usage` printing its first line but no figures, which is what happens when the usage service answers 429 (too many requests). In that case the previous account is switched back in and the next check tries again.

A credential that fails stays in the pool marked `"invalid": true` with a reason and a date, and is never activated. It becomes valid again when you `/login` as that account. One that has been invalid for more than 60 days is deleted, locally and on the share.

A sign-in lasts about a month (the access token 8 hours, renewed automatically; the sign-in end date is fixed), so each account needs a fresh `/login` roughly monthly.

### A PC that is not logged in

If there is no usable active credential, claude-rotate logs the PC in with the least-used valid account in the pool, then measures it as usual. A new PC that is set up with the share therefore needs no `/login` of its own: the first check copies the share into the local pool and the pool's best account into `.credentials.json`.

This happens when:

- `~/.claude` or `.credentials.json` does not exist (Claude Code was never started or never logged in);
- `.credentials.json` is empty, or has no `claudeAiOauth` entry, or an empty one;
- the active credential fails the structure check above, for example because its refresh token has expired.

The log line names the reason and the account, for example `no usable active credential: .credentials.json does not exist; logged in with account 8fd66472/54c391ef from the pool`.

It does not happen when:

- the pool has no valid account (nothing local and the share is empty or unreachable): the error is logged and the next check tries again;
- `.credentials.json` exists but is not valid JSON: its content is unknown, so it is left alone and the error is logged. Delete the file to let claude-rotate log in.

A `/logout` is undone at the next check: the PC is logged in again with another account from the pool. Stop the service if you want the PC to stay logged out.

**Do not use `/logout` to change accounts.** `/logout` ends the sign-in on Anthropic's side, so the copy of that account in the pool, and on every other PC, stops working and the account needs a new `/login`. To add or change an account, run `/login` straight away, without logging out first.

## Sharing the pool between PCs

Point every PC at the same folder on a network share, either with the installer argument or with the `CLAUDE_ROTATE_SHARE` environment variable. Then create the pool file on the share once, from one PC, with the background copy stopped:

```bash
claude-rotate -once -share /path/to/share -share-init
```

After that, on every check each PC:

- adds the share's accounts to its local pool, and its own accounts to the share;
- keeps, per account and organization, the most recently refreshed copy and the most recent usage figure;
- writes a newer copy of its *active* account into `.credentials.json` if another PC produced one.
- logs itself in from the pool if nobody is logged in on that PC (see [A PC that is not logged in](#a-pc-that-is-not-logged-in)), so a new PC needs the share but no `/login`.

Details:

- **Standalone when the share is away.** If the share is unmounted, unreadable or corrupt, this is logged once and the local pool carries on. Every share operation has a 15-second timeout. A corrupt share file is never overwritten.
- **No accidental creation.** The share file is only created with `-share-init`, so an unmounted mount point never gets credentials written into the empty local folder.
- **Cross-PC lock.** Updating the share is a read-merge-write under a lock file (`.credentials.rotation.json.lock`) that only one PC can create at a time. A PC waits up to 10 seconds for it, then retries on the next check. A lock left by a crashed PC is removed after 2 minutes, measured on the file server's clock.
- **Deleting an account.** The sync never deletes valid accounts. To remove one, delete it from the share file and from every PC's local pool.

**Security:** the share file contains the refresh tokens of every account. Anyone who can read that folder has full access to those accounts. Restrict the folder to yourself.

## Example: a FRITZ!Box as the share

A FRITZ!Box can serve as the share, either on a USB stick plugged into it or on its built-in storage. The pool file is only a few kilobytes, so either has room.

| | USB stick | Built-in storage |
|---|---|---|
| Extra hardware | a stick | none |
| Path | `FRITZ.NAS\<stick name>\claude-rotate` | `FRITZ.NAS\claude-rotate` |
| Wear | on the stick, which is replaceable | on the router's own flash, which is not |
| Factory reset of the box | stick is untouched | may erase the folder; run `-share-init` again |

Each PC rewrites the pool file about every 5 minutes, roughly 290 small writes a day per PC. That is little, but it is the reason to prefer a stick. Not every FRITZ!Box has built-in storage; **Home Network → USB / Storage** lists it with its size if yours does (the 6690 Cable is reported to have about 3.4 GB).

The steps below use a stick. For the built-in storage, skip plugging one in, create the folder on the internal storage, and leave `<stick name>\` out of every path, for example `\\fritz.box\FRITZ.NAS\claude-rotate` and `//fritz.box/FRITZ.NAS/claude-rotate`. Confirm the exact path in Explorer or your file manager first.

These steps follow AVM's guides for FRITZ!OS in general; menu names can differ slightly between models and versions. Syncing and the share lock have been tested from Linux against the built-in storage of a FRITZ!Box 6690 Cable; the Windows and USB stick variants have not. Check the log for `share in sync` after the first start.

### 1. FRITZ!Box

1. Plug the stick into a USB port on the box (not needed for the built-in storage).
2. Open `http://fritz.box` and go to **Home Network → USB / Storage** (on some versions **Storage (NAS)**).
3. On the **Home Network Sharing** tab, enable **Access via network drive (SMB)**.
4. Under **System → FRITZ!Box Users**, create a dedicated user, for example `rotate`, with a strong password.
5. For that user, enable **Access to NAS contents** and add one directory on the stick (or the internal storage) with read and write permission. Leave **Access from the internet allowed** off.
6. Create a folder there for the pool, for example `claude-rotate`.

### 2. Each Windows PC

1. In Explorer, enter `\\fritz.box`, log in as the `rotate` user and tick **Remember my credentials**.
2. Find the folder; the path is typically `\\fritz.box\FRITZ.NAS\<stick name>\claude-rotate`.
3. Run:
   ```bat
   install.bat "\\fritz.box\FRITZ.NAS\<stick name>\claude-rotate"
   ```

### 3. Each Linux PC

AVM's guides do not cover Linux; this is standard CIFS practice.

1. Install the client: `sudo apt install cifs-utils`
2. Put the login in a file only you can read, `~/.config/.fritz-credentials` (`chmod 600`), next to `claude-rotate.env`:
   ```
   username=rotate
   password=...
   ```
3. Add one line to `/etc/fstab`, replacing `<stick name>` and `<user>`:
   ```
   //fritz.box/FRITZ.NAS/<stick name>/claude-rotate /mnt/claude-rotate cifs credentials=/home/<user>/.config/.fritz-credentials,uid=<user>,gid=<user>,file_mode=0600,dir_mode=0700,vers=3.0,noserverino,nofail,x-systemd.automount 0 0
   ```
4. Mount it and install:
   ```bash
   sudo mkdir -p /mnt/claude-rotate && sudo mount /mnt/claude-rotate
   ./install.sh /mnt/claude-rotate
   ```

`noserverino` is required. Without it, every file on the share becomes unreadable a few seconds after it is written (`Stale file handle`), and claude-rotate logs `share not usable, working standalone`.

`mount error(2): No such file or directory` means the login worked but the folder does not exist on the FRITZ!Box yet.

If the mount fails with `vers=3.0`, the FRITZ!OS version is too old: SMB 2 and 3 arrived with FRITZ!OS 7.20. Update the firmware instead of falling back to the insecure `vers=1.0`.

### 4. Create the pool file once

From one PC, with the background copy stopped, run the `-share-init` command the installer prints at the end.

### Limits of this setup

- **Home network only.** The FRITZ!Box offers its storage over the internet through the browser or FTP, not as a network drive. A PC outside the house needs the FRITZ!Box VPN (WireGuard) to see the share.
- **Nothing is encrypted.** The stick or the internal storage holds the sign-in tokens of every account. Anyone who pulls the stick, or knows the `rotate` password, has full access to them.

## Options

| Flag | Default | Purpose |
|---|---|---|
| `-interval` | `5m` | time between checks |
| `-threshold` | `90` | usage percentage that triggers rotation |
| `-once` | off | run one check and exit |
| `-dry-run` | off | log what would happen; change no credential or pool file |
| `-claude-dir` | `~/.claude` or `$CLAUDE_CONFIG_DIR` | Claude config directory |
| `-purge-invalid-after` | `1440h` (60 days) | delete credentials invalid for longer than this; `0` = never |
| `-share` | `$CLAUDE_ROTATE_SHARE` | network share: the pool file, or the folder holding it |
| `-share-init` | off | create the pool file on the share if it is missing |
| `-share-timeout` | `15s` | give up on a share operation after this long |

Only one copy can run per config directory; a second one exits with an error.

## Files

| File | Purpose |
|---|---|
| `~/.claude/.credentials.json` | the active credential (owned by Claude Code) |
| `~/.claude/.credentials.rotation.json` | the pool |
| `~/.claude/credentials-rotation.log` | log; contains no tokens. Kept below 5 MB: when it gets there, the oldest lines are dropped and the newest 2.5 MB (about a month with three accounts at one check every 5 minutes) stay |
| `~/.claude/.credentials.rotation.lock` | single-instance lock |
| `~/.config/claude-rotate.env` | Linux: share path for the service |
| `~/.config/.fritz-credentials` | Linux, FRITZ!Box share only: the login `/etc/fstab` uses to mount it |

All are created readable by you only. On Windows, replace `~` with `%USERPROFILE%`.

## Running and stopping

Linux:

```bash
systemctl --user status claude-rotate
journalctl --user -u claude-rotate -f
systemctl --user stop claude-rotate
```

The service stops when you log out unless you run `loginctl enable-linger $USER`.

Windows: the background copy is `claude-rotatew.exe` (no console window), started at logon from the `Run` registry key. Stop it with `taskkill /IM claude-rotatew.exe /F`. `claude-rotate.exe` is the same program with console output, for `-once`, `-dry-run` and `-share-init`.

## Known limits

- A Claude Code session that is already open may keep using the previous account after a switch. Only sessions started afterwards are guaranteed to use the new one.
- If the *active* account's sign-in is refused (the CLI prints its cost summary instead of the usage lines), claude-rotate measures the other accounts on the side. The first one that answers proves that the CLI works; the active account is then marked invalid and that one is switched in. If none answers, nothing is marked: the error is logged at every check until somebody runs `/login`.
- Any other failure of the active account's usage check, such as a timeout or a 429, is logged and retried without switching.
- If the same account is active on two PCs at once and one refreshes its token, the other may hold an outdated token until its next sync.
- Several PCs that log themselves in from the pool at the same moment pick the same least-used account. They spread out only once its usage reaches the threshold.
- A PC is logged in from the pool according to last-known usage figures, which can be out of date for accounts that are active elsewhere.
- An idle account is measured once an hour. After its 5-hour window resets, a PC can believe for up to an hour that it is still full, and stay on a full account that long although another one is free.
- A `/login` is captured at the next check. Two `/login`s on one PC within five minutes lose the first one. The same holds for a sign-in that Claude Code renewed in those five minutes before a `/login` as another account; if Anthropic accepts a refresh token only once, that account then needs a new `/login`.
- Files left by a rotator that was killed (temp files, a measuring directory) are removed at the next check; on the share only once they are an hour old.
- The usage figures are parsed from the text of `claude -p "/usage"`. If that text changes, checks fail with a logged error and no switching happens.

## Development

```bash
go vet ./... && go test ./...             # unit tests and the simulation, about three minutes
go test -skip TestSim ./...               # unit tests only, seconds
go test -race -short -timeout 25m ./...   # with the race detector
GOOS=windows go build -o /dev/null .    # check that the Windows build still compiles
pwsh -NoProfile -File install_test.ps1  # test the Windows installer's logic (PowerShell 7 on any system)

# run the cross-PC lock test against a real share (uses made-up accounts in a temporary subfolder)
CLAUDE_ROTATE_TEST_SHARE_DIR=/mnt/claude-rotate go test -count=1 -run TestShareConcurrentMachinesLoseNothing ./...
```

The simulation runs whole installations (up to 10 PCs and 20 licenses) against a simulated `claude` and a simulated Anthropic service on a virtual clock. [e2e/README.md](e2e/README.md) describes the strategy, the scenarios and what they do not cover.

| File | Contents |
|---|---|
| `main.go` | flags, logging, the loop |
| `rotate.go` | one check: capture, measure, rotate |
| `creds.go` | credential and pool files, validity, purging |
| `usage.go` | running and parsing `claude -p "/usage"` |
| `e2e/sim` | the simulated `claude` CLI and Anthropic service of the simulation tests |
| `sim*_test.go` | the simulation: harness, oracle, scenarios |
| `share.go` | merging and syncing with the network share |
| `sharelock.go` | the cross-PC lock |
| `os_unix.go`, `os_windows.go` | single-instance lock and desktop notification per system |
| `logfile.go` | the size-capped log file |
| `install.sh` | Linux installer |
| `install.bat`, `install.ps1` | Windows installer: the wrapper and the work |
| `install_test.ps1` | tests for `install.ps1` |
