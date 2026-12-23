# claude-rotate

Keeps a pool of Claude Code sign-ins and switches the active one automatically when it reaches 90% of its 5-hour or weekly usage limit. Optionally shares the pool between several of your own PCs through a network folder, and makes sure that each sign-in is used on one PC at a time.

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

Run `/login` (without a `/logout` before it, see [below](#a-pc-without-a-sign-in)) in Claude Code as each account while claude-rotate is running. Each one is captured into the pool within two seconds as a new sign-in, held by the PC it was made on. Nothing else is needed.

### Sign-ins and accounts

Every `/login` makes a separate *sign-in*: its own pair of tokens, renewed on its own. An account can have several. The pool keeps sign-ins; usage figures, e-mail address and organization name belong to the account and are shared by all its sign-ins.

A sign-in may be used on one PC at a time. Claude Code renews a sign-in about every eight hours, and Anthropic can treat a refresh token that is used a second time as stolen and end the whole sign-in. Two PCs with one sign-in would sooner or later do exactly that. claude-rotate therefore gives each sign-in to one PC at a time, and takes it away from a PC only when no Claude Code process there can still be using it.

So you need as many sign-ins as PCs that run Claude Code at the same time. With fewer, a PC that starts Claude Code finds no free sign-in and says so (see [A PC without a sign-in](#a-pc-without-a-sign-in)). To add a sign-in for an account that already has one, run `/login` as that account once more, on a PC that holds no sign-in of it, for example the PC that is waiting. Whether Anthropic counts two sign-ins of one account against your seats or limits differently is not known; their usage is the same account's usage either way.

## How it works

### Every two seconds: the fast check

The fast check reads the credential file, the pool and the list of running processes; it never runs the `claude` command. Every 30 seconds it also reads the share. It:

- **captures** a `/login`: unknown tokens in `~/.claude/.credentials.json` are a new sign-in, added to the pool (`~/.claude/.credentials.rotation.v2.json`) and held by this PC. If this PC already held a sign-in of the same account, the new tokens replace it (Claude Code renewed it, or `/login` replaced it). Otherwise the sign-in this PC held before *drains*, see below;
- **gives the sign-in back** when no Claude Code process has run on the PC for 10 minutes (`-park-after`): `claudeAiOauth` is removed from the credential file, everything else in it stays, and the sign-in is free for other PCs. When Claude Code starts again, the PC takes the best free sign-in within two seconds: of the accounts below the threshold the least used, otherwise the least used of all;
- **ends a drain**: after a switch, the previous sign-in stays with this PC until every Claude Code process that was running at the switch has exited, because a session that is open keeps using the sign-in it started with. Then it is given back;
- **notices a `/logout`**: an empty credential file that claude-rotate did not empty means the sign-in was ended. It is marked invalid and given back;
- **empties the credential file** if it holds a sign-in that another PC holds, or one whose claim was removed with `-release` (see [Commands](#commands)), and tells you to restart Claude Code.

Claude Code processes are found by name: on Linux processes of the same user named `claude`, on Windows processes named `claude.exe`. If the list cannot be read, Claude Code counts as running, so nothing is given back.

### Every 5 minutes: the check

1. **Measure.** `claude -p "/usage"` is run and the `Current session` (5-hour) and `Current week` percentages are read. The weekly figure is the highest of the weekly lines.
2. **Rotate.** If either figure is at or above the threshold, the accounts below it that have a free sign-in are tried, the lowest first. Each candidate is measured on the side (see below) and only switched in if it really is below the threshold. The switch writes it into `.credentials.json` and removes `oauthAccount` and `cachedUsageUtilization` from Claude Code's state file (`~/.claude.json`): Claude Code rebuilds both from the new credential, and with them left in place `/usage` would go on reporting the previous account's figures for about a minute. The previous sign-in drains.
3. **All full.** If every usable account is at or above the threshold, the least-used account with a free sign-in is switched in if it is lower than the active one, and a warning is sent: a log line, a desktop notification, and an entry in the log file. If an account below the threshold exists but all its sign-ins are held by other PCs, the PC stays where it is and the warning says which account needs one more `/login`. The warning repeats at most once an hour.

While the active sign-in's access token has expired and Claude Code is running, the check does not measure it: renewing it here would leave the running Claude Code with a refresh token that is spent. Claude Code renews it the next time it is used, and the fast check stores the renewed copy.

`/usage` reports the active account, so the figures of the others are last-known values: from when the account was last active on this PC or, with a share, from the PC it is active on now.

An account that nobody has measured for an hour, and that has a free sign-in, is measured on the side, without making it active: the sign-in is claimed for the measurement, and `claude -p "/usage"` is run against a throwaway config directory (`.rotation-measure-*` inside `~/.claude`, deleted straight after) that holds only a copy of that credential. This happens before the rotation decision, so a switch goes to an account that is known to be free. Details:

- Accounts active on another PC arrive through the share every few minutes and are therefore never measured here. Only accounts that are active nowhere are.
- If the sign-in's access token had expired, the CLI renews it during the check; the renewed copy replaces the old one in the pool and on the share.
- If the CLI cannot sign in with the credential (the server refuses to renew it, for example after a `/logout`), the sign-in is marked invalid, as described under [Valid and invalid credentials](#valid-and-invalid-credentials). Any other failure, such as a timeout or a 429, is logged, changes nothing, and is tried again after an hour.
- `-idle-interval` sets the hour (for example `-idle-interval 30m`); `-idle-interval 0` turns this off. The usage service refuses clients that ask too often (HTTP 429), so do not set it low.

A stored 5-hour figure older than 5 hours, or a weekly figure older than 7 days, counts as reset.

Every check ends with one log line listing the last-known usage of all accounts, so the log file shows how usage develops over time. `invalid` marks an account all of whose sign-ins are invalid:

```
usage: 81dc3c0d/a19bd524 5h 10% week 19% (now) active | 81dc3c0d/54c391ef 5h 4% week 11% (3m ago) | 8fd66472/54c391ef 5h 0% week 0% (40m ago)
```

Accounts are named by the first eight characters of their account and organization id and, once known, by e-mail address and organization name; sign-ins by the first eight characters of their id and their account:

```
sign-in 3fa9c2d1 of account 81dc3c0d/54c391ef (jane@example.com, Example GmbH) (not active) marked invalid and will not be used: ...
```

The names come from Claude Code's own state file (`~/.claude.json`), which knows them for every account that has been logged in on that PC. They are stored in the pool, so with a share every PC shows them. An account whose name no PC knows yet is shown by its ids alone. The pool file, the share file and the log file therefore contain these e-mail addresses.

The time in brackets is the age of the figure; with a share, the figures of accounts that are active on other PCs come from those PCs. `grep 'usage:' ~/.claude/credentials-rotation.log` shows only these lines.

### Valid and invalid credentials

A credential is used only if it passes two checks:

- **Structure:** it has an access token, a refresh token and an account id, and its refresh token has not expired.
- **Live:** when it is measured on the side, before a switch or while idle, the CLI must be able to sign in with it. If it fails while the active account worked seconds earlier, the credential is treated as rejected. A check that says nothing about the credential does not count: a timeout, or `/usage` printing its first line but no figures, which is what happens when the usage service answers 429 (too many requests). In that case nothing is switched and the next check tries again.

A sign-in that fails stays in the pool marked `"invalid": true` with a reason and a date, and is never activated. A `/login` as that account makes a new sign-in, which is valid. One that has been invalid for more than 60 days is deleted, locally and on the share. A retired sign-in that was tested and refused (see [Known limits](#known-limits)) is deleted after a day already if its account has another valid sign-in.

A sign-in lasts about a month (the access token 8 hours, renewed automatically; the sign-in end date is fixed), so each account needs a fresh `/login` roughly monthly.

### A PC without a sign-in

A PC on which Claude Code runs and which holds no sign-in takes the best free sign-in of the pool within two seconds, as described above. A new PC that is set up with the share therefore needs no `/login` of its own, as long as a sign-in is free. The log line is `Claude is running and this PC held no sign-in; took sign-in 3fa9c2d1 of account 8fd66472/54c391ef ...`.

This happens when `.credentials.json` does not exist, is empty, or has no usable `claudeAiOauth` entry. Claude Code that was started before the sign-in arrived may need a restart to see it.

If no sign-in is free, the PC stays without one and a warning, at most once an hour, names the PCs that hold the sign-ins and the account for which one more `/login` on this PC would help most. A sign-in becomes free when the PC that holds it has not run Claude Code for 10 minutes, or with `-release`.

`.credentials.json` that exists but is not valid JSON is left alone and the error is logged: its content is unknown. Delete the file to let claude-rotate fill it.

A `/logout` marks the sign-in it ended invalid. If Claude Code is still running, the PC takes another free sign-in. Stop the service if you want the PC to stay logged out.

**Do not use `/logout` to change accounts.** `/logout` ends the sign-in on Anthropic's side, so it stops working everywhere. To add or change an account, run `/login` straight away, without logging out first.

## Sharing the pool between PCs

Point every PC at the same folder on a network share, either with the installer argument or with the `CLAUDE_ROTATE_SHARE` environment variable. Then create the pool file on the share once, from one PC, with the background copy stopped:

```bash
claude-rotate -once -share /path/to/share -share-init
```

After that, every 30 seconds and at every check, each PC:

- adds the share's sign-ins to its local pool, and its own to the share;
- keeps, per sign-in, the copy with the higher revision (the PC that holds a sign-in raises its revision whenever it stores new tokens) and the claim with the higher claim revision, and per account the most recent usage figure;
- takes a free sign-in from the pool if Claude Code runs on it and it holds none (see [A PC without a sign-in](#a-pc-without-a-sign-in)), so a new PC needs the share but no `/login`.

The share is the truth about who holds which sign-in. Every change of a claim (taking a sign-in, giving it back, a drain, a measurement on the side) is one transaction under the share lock: read the share, merge, change, write. Only when the write succeeded does the PC act on it. A PC never changes the credential file because of a copy another PC made: the PC that holds a sign-in is the only one that renews and stores it.

Details:

- **When the share is away.** If the share is unmounted, unreadable or corrupt, this is logged once. No claim changes until it is back: the PCs keep the sign-ins they hold and go on working with them, nobody takes or gives back a sign-in, and nobody rotates. A `/login` is still captured and held, and reaches the share when it is back. Every share operation has a 15-second timeout. A corrupt share file is never overwritten.
- **No accidental creation.** The share file is first created with `-share-init`, so an unmounted mount point never gets credentials written into the empty local folder.
- **A share that is emptied heals itself.** If the pool file is gone from a share that a PC has synced with before, for example because the file server cleans up every week, that PC creates it again from its local pool, which holds everything the share held. Its folder is created again too if it went with it, but only that one folder. The other PCs merge their pools in at their next sync, so nothing is lost. The log line is `share file is gone from ...; creating it again from the local pool`. To keep the rule above, the PC remembers which file system the share was on (in `.credentials.rotation.share.json`). On Linux it creates nothing if the folder is now on a different kind of file system, or on one of the PC's own disks under a new device number, which is what an unmounted share looks like. A PC that has never synced with the share, or whose `-share` path was changed, does not create the file.
- **Cross-PC lock.** Updating the share is a read-merge-write under a lock file (`.credentials.rotation.v2.json.lock`) that only one PC can create at a time. A PC waits up to 10 seconds for it, then retries later. A lock left by a crashed PC is removed after 2 minutes, measured on the file server's clock.
- **A PC that is silent keeps its sign-ins.** A PC that is switched off, asleep or cut off from the share keeps what it holds, because Claude Code may still be running there. Use `-release` to take a sign-in away from a PC that will not come back soon.
- **Deleting an account.** The sync never deletes valid sign-ins. To remove one, delete it from the share file and from every PC's local pool.

**Security:** the share file contains the refresh tokens of every account. Anyone who can read that folder has full access to those accounts. Restrict the folder to yourself.

## Example: a FRITZ!Box as the share

A FRITZ!Box can serve as the share, either on a USB stick plugged into it or on its built-in storage. The pool file is only a few kilobytes, so either has room.

| | USB stick | Built-in storage |
|---|---|---|
| Extra hardware | a stick | none |
| Path | `FRITZ.NAS\<stick name>\claude-rotate` | `FRITZ.NAS\claude-rotate` |
| Wear | on the stick, which is replaceable | on the router's own flash, which is not |
| Factory reset of the box | stick is untouched | may erase the folder; the PCs create the pool file again by themselves |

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

## Commands

```bash
claude-rotate -list                   # the accounts with their numbers, and which are available
claude-rotate -switch 2               # make account number 2 the active one on this PC
claude-rotate -switch "jane example"  # the same by name: words of the e-mail address, organization or id
claude-rotate -status                 # every sign-in: account, the PC that holds it, state, usage
claude-rotate -release <pc name>      # give back every sign-in that PC holds
claude-rotate -release <sign-in id>   # give back one sign-in (at least the first 4 characters of its id)
claude-rotate -release <account>      # give back the sign-ins of accounts whose label starts with this
```

All take `-share` (or `CLAUDE_ROTATE_SHARE`) and `-claude-dir` like the service, and can run while it runs. `-status` writes nothing; it shows the local pool merged with the share. Its states are `active`, `draining` (kept for a Claude Code session that is still open after a switch), `measuring` (claimed for a measurement on the side) and `free`.

`-list` numbers the accounts in the order in which they first appear in this PC's pool file, `.credentials.rotation.v2.json`, starting at 1. The order can differ between PCs, and numbers move up when an account is deleted, so look before you use one. It also shows when the 5-hour and the weekly window of each account end, in the time zone of this PC: `-` means that no window is running, and `(over)` that the window has ended since the figure was measured, so the real usage is lower.

`-switch` changes the account at once, whatever the usage of either. It takes a number from `-list`, or a name: upper and lower case are the same, and with several words all must match, which tells apart two organizations of one e-mail address. If nothing or more than one account matches, or the account is not available, nothing changes and the list is printed. An account is available if it has a sign-in that is valid and that no other PC holds. The running claude-rotate does the switch, usually within two seconds, or after its current check; if none runs, the command does it itself. The previous sign-in drains as after any switch, so **restart Claude Code** to use the new account. The account is not kept against the threshold: if it is at or above it, the next check switches away again when a less used account is free. With the share away, `-switch` fails.

`-release` removes the claims on the share, from any PC; without a share, from the local pool. Use it for a PC that is switched off or broken and holds sign-ins that others need. **Claude Code must not be running on the PC the sign-in is taken from**: a session there still has the sign-in and would end it for the next PC when it renews it. That PC empties its credential file as soon as its claude-rotate sees the release, within 30 seconds if it runs, otherwise when it starts, and tells you to restart Claude Code.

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
| `-share-init` | off | create the pool file on a share that never had one |
| `-share-timeout` | `15s` | give up on a share operation after this long |
| `-park-after` | `10m` | give the sign-in back after this long without a Claude Code process; `0` = never |
| `-status` | off | print every sign-in and exit, see [Commands](#commands) |
| `-list` | off | list the accounts and exit, see [Commands](#commands) |
| `-switch` | | switch to an account by number or name and exit, see [Commands](#commands) |
| `-release` | | remove claims and exit, see [Commands](#commands) |

Only one copy can run per config directory; a second one exits with an error.

## Files

| File | Purpose |
|---|---|
| `~/.claude/.credentials.json` | the active credential (owned by Claude Code) |
| `~/.claude/.credentials.rotation.v2.json` | the pool, and on the share the shared pool |
| `~/.claude/.credentials.rotation.json` | the pool of version 1; read once to migrate, never written |
| `~/.claude/.credentials.rotation.id` | this PC's id and name (the host name), as the claims show it |
| `~/.claude/credentials-rotation.log` | log; contains no tokens. Kept below 5 MB: when it gets there, the oldest lines are dropped and the newest 2.5 MB (about a month with three accounts at one check every 5 minutes) stay |
| `~/.claude/.credentials.rotation.share.json` | what the share looked like when it was last read, to create its pool file again if the share is emptied |
| `~/.claude/.credentials.rotation.switch.json` | a `-switch` request to the running claude-rotate and its answer; exists only for a moment, contains no tokens |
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

## Upgrading from version 1

Upgrade all PCs that share a pool together, and close Claude Code on them first. Version 1 used one sign-in per account on every PC; version 2 gives each sign-in to one PC. A PC still on version 1 keeps using the version 1 pool file and whatever sign-in it has, and can end it for the PC on version 2 that holds it.

At its first start, version 2 converts the version 1 pool (`.credentials.rotation.json`, locally and on the share) into the version 2 pool (`.credentials.rotation.v2.json`). The version 1 files are left as they were. Each account's sign-in keeps an id that depends only on the account, so PCs that convert separately agree. The first PC to start takes the sign-in in its credential file. A later PC whose credential file holds the same sign-in finds it held, empties the file and says so; it takes a free sign-in when Claude Code starts, or tells you which account needs one more `/login`.

## Known limits

- A Claude Code session that is open keeps using the sign-in it started with after a switch. That sign-in drains: it stays with the PC until the session has exited, so no other PC can take it meanwhile. Restart Claude Code after a switch to use the new account.
- A session that keeps running after a switch may renew the draining sign-in without writing the result anywhere claude-rotate sees it. If the sign-in's access token has expired by the time the drain ends, the sign-in is therefore retired: it is marked invalid, and the log says `is retired: its access token expired while Claude processes that held it were still running ...`. The copy in the pool may be spent. The next check on any PC that has just measured its active account tests the sign-in once, on the side: nobody uses it any more, so nothing is lost if the server ends it. If it works, it is free again (`the retired sign-in ... still works`). If it is refused, the renewed tokens ended with the session, and the account needs a new `/login` unless it has another sign-in. A test that shows neither, for example because of a timeout, is repeated after an hour. Restart Claude Code soon after a switch to avoid this. All PCs must run a version that does this test: an older one brings deleted sign-ins back.
- While the active sign-in's access token has expired and Claude Code is open but idle, the active account is not measured and not rotated. It is measured again once Claude Code has renewed the sign-in, which happens when it is used.
- A sign-in that Claude Code renewed is captured within two seconds. A `/login` as another account within those two seconds loses the renewal; if Anthropic accepts a refresh token only once, that account then needs a new `/login`.
- A PC that is switched off, asleep or cut off from the share keeps its sign-ins until it is back or `-release` is used.
- While the share is away, no PC takes, gives back or rotates a sign-in. A PC whose account fills up stays on it until the share is back.
- Claude Code processes are recognized by name. On Windows, `claude.exe` processes of every user count, so on a PC shared by several users the sign-in is given back only when none of them runs Claude Code.
- Claude Code that was started without a sign-in may need a restart once claude-rotate has put one into the credential file.
- If the *active* account's sign-in is refused (the CLI prints its cost summary instead of the usage lines), claude-rotate measures the other accounts on the side. The first one that answers proves that the CLI works; the active account is then marked invalid and that one is switched in. If none answers, nothing is marked: the error is logged at every check until somebody runs `/login`.
- Any other failure of the active account's usage check, such as a timeout or a 429, is logged and retried without switching.
- A PC takes a free sign-in according to last-known usage figures, which can be out of date for accounts that are active elsewhere. The next check corrects it.
- An idle account is measured once an hour. After its 5-hour window resets, a PC can believe for up to an hour that it is still full, and stay on a full account that long although another one is free.
- Files left by a rotator that was killed (temp files, a measuring directory) are removed at the next check; on the share only once they are an hour old.
- The usage figures are parsed from the text of `claude -p "/usage"`. If that text changes, checks fail with a logged error and no switching happens.

## Development

```bash
go vet ./... && go test ./...             # unit tests and the simulation, two to four minutes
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
| `main.go` | flags, logging, the loop, `-status` and `-release` |
| `rotate.go` | the fast check (capture, give back, drain) and the check (measure, rotate) |
| `switch.go` | `-list` and `-switch` |
| `creds.go` | credential and pool files, sign-ins, migration from version 1, validity, purging |
| `usage.go` | running and parsing `claude -p "/usage"` |
| `e2e/sim` | the simulated `claude` CLI and Anthropic service of the simulation tests |
| `sim*_test.go` | the simulation: harness, oracle, scenarios |
| `share.go` | merging and syncing with the network share, claims |
| `sharelock.go` | the cross-PC lock |
| `os_unix.go`, `os_windows.go` | single-instance lock, desktop notification and the list of Claude Code processes per system |
| `logfile.go` | the size-capped log file |
| `install.sh` | Linux installer |
| `install.bat`, `install.ps1` | Windows installer: the wrapper and the work |
| `install_test.ps1` | tests for `install.ps1` |
