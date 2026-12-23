# End-to-end test strategy

The end-to-end tests run a whole installation on one machine: several PCs, each with its own Claude config directory, one shared folder, and many licenses. The rotator code is the real one. The `claude` CLI and Anthropic's service are simulated. Time is simulated too, so no test waits: a simulated month takes a few seconds.

```bash
go test -run TestSim .            # every scenario and the matrix, two to four minutes
go test -run TestSim -short .     # shorter random runs
go test -race -short -timeout 25m -run TestSim .   # with the race detector; much slower
SIM_SEED=7 go test -run TestSimMatrix .   # other random runs
SIM_KNOWN=1 go test -run TestSim .        # also fail on the known limits
SIM_KEEP=1 go test -run 'TestSimMatrix$/pcs=2/licenses=2$' .   # keep the files and logs of a failed run
```

## What is real and what is simulated

| Part | In the tests |
|---|---|
| Rotation, capture, pool, claims, share sync, share lock, idle check, invalid marking, naming, the fast check | the production code, one `rotator` per PC |
| Config directories, credential files, pool files, the share folder | real files, in memory-backed `/dev/shm` when it exists |
| `claude -p "/usage"` | `sim.CLIUsage`, plugged in through the `cli` type in `usage.go` |
| Anthropic: accounts, sign-ins, token renewal, usage, limits | `sim.Server` |
| Open Claude Code sessions | `sim.Window`, one per open session, with the sign-in it holds in memory |
| The list of Claude Code processes | one made-up process id per open window, handed to the rotator through its `procs` field |
| Time | one virtual clock per installation; a check every 5 simulated minutes, the fast check once a simulated minute and right after every user action |
| `main.go`: flags, the tickers, the log file, desktop notifications, `-status` and `-release` output | not covered, except `-release` from another PC in one scenario |
| The process scan of `os_unix.go` and `os_windows.go` | not covered |

The simulation is in `e2e/sim`. The tests are in the main package (`simworld_test.go`, `simoracle_test.go`, `simscenarios_test.go`), because they drive the rotator directly.

### The simulated CLI

`sim/cli.go` copies what Claude Code 2.1.347 was seen to do on 2026-12-15:

- An expired access token is renewed and the new credential is written to `.credentials.json`.
- `.claude.json` remembers who is logged in (`oauthAccount`). It is not corrected when the credential file changes, and it is rebuilt from the credential when missing.
- `/usage` answers from a snapshot (`cachedUsageUtilization`) for one minute if the snapshot is tagged with the account in `oauthAccount`.
- When the usage endpoint answers 429, `/usage` prints its first line without figures, and does not ask again for an hour.
- Without a usable sign-in, `/usage` prints a cost summary and exits with status 0.
- An open session (`sim.Window`) reads the credential file when it is first used and then keeps the sign-in in memory. When its access token has expired it renews it with the refresh token it holds, and writes the result to the credential file only if the file still holds the same account. `/login` and `/logout` typed into it change what it holds.

### The simulated service

`sim/server.go` uses the values of the real service: access tokens live 8 hours, a sign-in 30 days, the windows are 5 hours and 7 days and start with the first use. Work on an account at 100% is refused.

Two settings are assumptions. With `StrictRefresh`, renewing a sign-in makes the refresh token that was used worthless. With `ReuseEndsSignIn`, using such a spent refresh token again ends the whole sign-in, as OAuth's refresh token reuse detection does; the service counts these in `World.ReuseEnds`. Both are the worst case for a tool that keeps copies of a credential, and both are the default. The second one is what was observed on 2026-12-15, when two PCs used one sign-in. Whether the real service always behaves this way is not known.

## The oracle

A scenario does not check log lines. It checks what the PCs believe against what the service knows.

At every simulated minute, and at every moment a measuring directory exists:

- Each sign-in is on at most one PC: in its credential file, in a measuring directory or in the memory of an open session. The credential file of a PC that is switched off does not count, because its rotator checks it before Claude Code can start; the sessions of a PC that sleeps do.
- No sign-in was ended because a spent refresh token was used again, except by the test of a retired sign-in that no open session holds.

At every moment the scenario checks (`checkNow`), in addition:

- Every usage figure in every pool and on the share is one that account really had when it was measured. This is the check that finds figures recorded for the wrong account.
- No token appears in a log.
- Every pool file and the share file parse.

After the installation was left alone for 2.5 hours (`settle`):

- Every running PC and the share hold the same copy of every sign-in, the same verdict, the same claim and the same names.
- No usable sign-in is marked invalid, and no dead one is trusted. Exceptions: a sign-in retired after a drain and not tested yet (see the known limits in the main README), and the copy of a draining sign-in, which the open session may have renewed without saving.
- No sign-in is still claimed for a measurement.
- An account whose last `/login` is still good has a working copy somewhere: in a pool, a credential file or an open session. A retired sign-in is the exception above.
- A running PC with something in its credential file holds that sign-in on the share; one with an empty file holds no active sign-in; one without Claude Code open holds nothing; one with Claude Code open has a sign-in if a free one exists.
- No PC sits on a full account while a free sign-in of an account below the threshold exists.
- No temp file, measuring directory or share lock is left behind.

During `settle` the users stay and use Claude Code a little every 30 minutes, so that it renews its sign-ins; a sign-in whose access token has expired is not measured while Claude Code runs.

## Scenarios

| # | Test | Use case |
|---|---|---|
| 1 | `SteadyStateDoesNotSwitch` | Everybody below the threshold for two days |
| 2 | `SwitchRecordsTheNewAccountsOwnFigures` | A switch; then every account full |
| 3 | `AllAccountsFullWarns` | Least-used account, warning at most hourly |
| 4 | `ShutdownAndReturn` | A PC is off for a night; nobody takes or measures its sign-in; it goes on with it when it returns |
| 5 | `LogoutThenLogin` | `/logout` ends a sign-in; a new `/login` gives the account a valid sign-in everywhere |
| 6 | `NewPCLogsInFromShare` | All sign-ins made on one PC; the others take free ones from the pool |
| 7 | `ShareOutage` | The share is away for 12 hours: everybody keeps working, nobody takes or rotates; rotation once it is back |
| 8 | `RateLimitedForHours` | The usage service answers 429 to everyone |
| 9 | `RateLimitByLoad` | 429 after 8 reads in 10 minutes, five PCs on one account |
| 10 | `ManyPCsOneAccount` | Four PCs, one sign-in, for three days: it moves between the PCs as users close and open Claude Code |
| 11 | `OneAccountTwoOrganizations` | One account id, two sets of limits |
| 12 | `LeftoversOfACrash` | Stale share lock, measuring directory, temp files |
| 13 | `WindowResetMakesAccountUsableAgain` | The 5-hour window ends |
| 14 | `WeeklyLimit` | The weekly limit, and its reset after 7 days |
| 15 | `SignInExpiryAndPurge` | Sign-ins run out after 30 days; deletion after 60 |
| 16 | `BusyUsersAreNotBlocked` | Users who work all day are not stopped while an account is free |
| 17 | `Matrix` | Random run, 3 simulated days, PCs 1, 2, 3, 5, 7, 10 × licenses 1, 2, 3, 5, 7, 10, 15, 20 |
| 18 | `MatrixConcurrent` | The same for 1 day with all PCs checking at the same moment in parallel |

In the random runs users work in Claude Code and restart it when it stops them, close and open it, PCs are switched off and on, sign-ins are ended and made again, extra sign-ins are added by `/login`, accounts fill up, the share disappears and the usage service answers 429. Every fourth license is the previous account in another organization. A sequential run is repeatable from its seed.

The scenarios for one PC per sign-in (`TestSimExclusive...`):

| # | Test | Use case |
|---|---|---|
| 1 | `OneSignInTwoPCs` | The failure of 2026-12-15: two PCs, one sign-in, Claude Code open on both, one renews. Only one PC may hold it; the other is told to `/login` once more |
| 2 | `ThirdPCWaits` | Three PCs, two sign-ins: the third is told what to do and gets a sign-in when another PC has closed Claude Code for 10 minutes |
| 3 | `SecondSignInOfAnAccount` | Three PCs, two accounts, three sign-ins: all three work at once |
| 4 | `RotationTargetHeld` | The only account below the threshold is held by another PC: stay and warn |
| 5 | `IdleClaudeKeepsItsSignIn` | Claude Code open but idle keeps its sign-in for days |
| 6 | `CloseReleaseRestart` | Closed Claude Code gives its sign-in back after 10 minutes; started again it gets the message, then another sign-in |
| 7 | `SwitchDrains` | A switch with a session open: the old sign-in drains until the session has ended |
| 8 | `SilentPC` | A PC asleep with Claude Code open, or switched off: nobody takes its sign-in; `-release` from another PC frees it; the PC empties its file when it returns |
| 9 | `ShareOutage` (above) | The share away: holders keep working, nobody takes or rotates |
| 10 | `RaceForLastSignIn` | Two PCs start Claude Code at the same moment for the last free sign-in: exactly one gets it |
| 11 | `RenewalThenQuickLogin` | Claude Code renews a sign-in, and a `/login` as another account follows seconds later: nothing is lost |
| 12 | `MigrationFromVersion1` | Two PCs upgrade from version 1 an hour apart, both with the same sign-in in their credential file |
| 13 | `RetiredSignInIsTested` | A session outlives the access token of a drained sign-in: the test afterwards frees the sign-in, or finds it dead and it is deleted a day after |

## Races

- **Between PCs, on the share.** `MatrixConcurrent` starts the checks of all PCs in the same simulated minute in parallel goroutines, together with what the users do in that minute. The share lock, the merge and the atomic writes run for real.
- **Inside one rotator.** `go test -race` covers the goroutines of the share timeout.
- **Between the rotator and Claude Code on one PC.** The users' work, `/login` and `/logout` touch the credential file while a check runs.
- **Two PCs taking the last free sign-in.** `RaceForLastSignIn` runs the fast checks of two PCs in parallel; a unit test repeats it 20 times.

The sequential matrix is repeatable to the last detail. The concurrent one is not: the scheduler decides the interleaving.

## Not covered

- A `kill -9` in the middle of a check. Its leftovers are simulated (scenario 12), the kill itself is not.
- Clocks that disagree between PCs.
- `main.go`, the installers, Windows-specific code, the real process list.
- Several sessions on one PC that hold the same sign-in. A simulated session keeps its own copy and does not see renewals by another session, which the real Claude Code may do through the credential file. The simulated users therefore keep one session per PC.
- Whether Claude Code picks up a sign-in that appears in the credential file after it started. The simulated users restart it when it says it is not logged in.
- The text of the real `/usage` output changing. The simulation prints what was captured from 2.1.347.

## Known limits the tests document

- **`BusyUsersAreNotBlocked` at 15 minutes** (fails only with `SIM_KNOWN=1`). An idle account is measured once an hour. After its window resets, a PC can believe for up to an hour that it is still full. The test allows 70 minutes; with `SIM_KNOWN=1` it allows 15.
