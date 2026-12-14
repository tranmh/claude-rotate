# claude-rotate

Keeps a pool of Claude Code sign-ins and switches the active one automatically when it reaches 90% of its 5-hour or weekly usage limit. Optionally shares the pool between several of your own PCs through a network folder.

It is a single Go program with no dependencies outside the standard library.

> Rotating accounts to get past usage limits may conflict with Anthropic's terms or your organization's seat policy. Use it only with accounts that are yours.

## Requirements

- Go 1.27 or newer (to build)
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

Neither needs administrator rights. Both can be run again to update.

The Windows installer and the Windows-specific code compile but have not been run on a Windows machine yet.

## Adding accounts

Run `/login` in Claude Code as each account while claude-rotate is running. Each one is captured into the pool within one check (5 minutes). Nothing else is needed.

## How it works

Every 5 minutes:

1. **Capture.** The credential in `~/.claude/.credentials.json` is copied into the pool, `~/.claude/.credentials.rotation.json`.
2. **Measure.** `claude -p "/usage"` is run and the `Current session` (5-hour) and `Current week` percentages are read. The weekly figure is the highest of the weekly lines.
3. **Rotate.** If either figure is at or above the threshold, the next account in the pool that is below it is written into `.credentials.json` and measured straight away. If it turns out to be full too, the one after it is tried.
4. **All full.** If every usable account is at or above the threshold, the least-used one is activated and a warning is sent: a log line, a desktop notification, and an entry in the log file. The warning repeats at most once an hour.

Usage can only be measured for the active account, so figures for the others are last-known values. A stored 5-hour figure older than 5 hours, or a weekly figure older than 7 days, counts as reset.

### Valid and invalid credentials

A credential is used only if it passes two checks:

- **Structure:** it has an access token, a refresh token and an account id, and its refresh token has not expired.
- **Live:** when it is switched in, the usage check must succeed. If it fails while the previous account worked seconds earlier, the credential is treated as rejected.

A credential that fails stays in the pool marked `"invalid": true` with a reason and a date, and is never activated. It becomes valid again when you `/login` as that account. One that has been invalid for more than 60 days is deleted, locally and on the share.

A sign-in lasts about a month (the access token 8 hours, renewed automatically; the sign-in end date is fixed), so each account needs a fresh `/login` roughly monthly.

## Sharing the pool between PCs

Point every PC at the same folder on a network share, either with the installer argument or with the `CLAUDE_ROTATE_SHARE` environment variable. Then create the pool file on the share once, from one PC, with the background copy stopped:

```bash
claude-rotate -once -share /path/to/share -share-init
```

After that, on every check each PC:

- adds the share's accounts to its local pool, and its own accounts to the share;
- keeps, per account, the most recently refreshed copy and the most recent usage figure;
- writes a newer copy of its *active* account into `.credentials.json` if another PC produced one.

Details:

- **Standalone when the share is away.** If the share is unmounted, unreadable or corrupt, this is logged once and the local pool carries on. Every share operation has a 15-second timeout. A corrupt share file is never overwritten.
- **No accidental creation.** The share file is only created with `-share-init`, so an unmounted mount point never gets credentials written into the empty local folder.
- **Cross-PC lock.** Updating the share is a read-merge-write under a lock file (`.credentials.rotation.json.lock`) that only one PC can create at a time. A PC waits up to 10 seconds for it, then retries on the next check. A lock left by a crashed PC is removed after 2 minutes, measured on the file server's clock.
- **Deleting an account.** The sync never deletes valid accounts. To remove one, delete it from the share file and from every PC's local pool.

**Security:** the share file contains the refresh tokens of every account. Anyone who can read that folder has full access to those accounts. Restrict the folder to yourself.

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
| `~/.claude/credentials-rotation.log` | log; contains no tokens |
| `~/.claude/.credentials.rotation.lock` | single-instance lock |
| `~/.config/claude-rotate.env` | Linux: share path for the service |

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
- The account name and email shown in Claude Code come from `~/.claude.json`, which claude-rotate does not touch, so the display can lag behind the active account.
- If the *active* account's usage check fails, a rejected sign-in cannot be told from a network outage, so claude-rotate logs the error and retries instead of switching.
- If the same account is active on two PCs at once and one refreshes its token, the other may hold an outdated token until its next sync.
- The usage figures are parsed from the text of `claude -p "/usage"`. If that text changes, checks fail with a logged error and no switching happens.

## Development

```bash
go vet ./... && go test -race ./...
GOOS=windows go build -o /dev/null .    # check that the Windows build still compiles
```

| File | Contents |
|---|---|
| `main.go` | flags, logging, the loop |
| `rotate.go` | one check: capture, measure, rotate |
| `creds.go` | credential and pool files, validity, purging |
| `usage.go` | running and parsing `claude -p "/usage"` |
| `share.go` | merging and syncing with the network share |
| `sharelock.go` | the cross-PC lock |
| `os_unix.go`, `os_windows.go` | single-instance lock and desktop notification per system |
