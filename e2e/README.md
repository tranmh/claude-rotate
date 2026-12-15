# End-to-end test strategy

The end-to-end tests run a whole installation on one machine: several PCs, each with its own Claude config directory, one shared folder, and many licenses. The rotator code is the real one. The `claude` CLI and Anthropic's service are simulated. Time is simulated too, so no test waits: a simulated month takes a few seconds.

```bash
go test -run TestSim .            # every scenario and the matrix, about three minutes
go test -run TestSim -short .     # shorter random runs
go test -race -short -timeout 25m -run TestSim .   # with the race detector; much slower
SIM_SEED=7 go test -run TestSimMatrix .   # other random runs
SIM_KNOWN=1 go test -run TestSim .        # also fail on the known limits
SIM_KEEP=1 go test -run 'TestSimMatrix$/pcs=2/licenses=2$' .   # keep the files and logs of a failed run
```

## What is real and what is simulated

| Part | In the tests |
|---|---|
| Rotation, capture, pool, share sync, share lock, idle check, invalid marking, naming | the production code, one `rotator` per PC |
| Config directories, credential files, pool files, the share folder | real files, in memory-backed `/dev/shm` when it exists |
| `claude -p "/usage"` | `sim.CLIUsage`, plugged in through the `cli` type in `usage.go` |
| Anthropic: accounts, sign-ins, token renewal, usage, limits | `sim.Server` |
| Time | one virtual clock per installation; a check every 5 simulated minutes |
| `main.go`: flags, the ticker, the log file, desktop notifications | not covered |

The simulation is in `e2e/sim`. The tests are in the main package (`simworld_test.go`, `simoracle_test.go`, `simscenarios_test.go`), because they drive the rotator directly.

### The simulated CLI

`sim/cli.go` copies what Claude Code 2.1.347 was seen to do on 2026-12-15:

- An expired access token is renewed and the new credential is written to `.credentials.json`.
- `.claude.json` remembers who is logged in (`oauthAccount`). It is not corrected when the credential file changes, and it is rebuilt from the credential when missing.
- `/usage` answers from a snapshot (`cachedUsageUtilization`) for one minute if the snapshot is tagged with the account in `oauthAccount`.
- When the usage endpoint answers 429, `/usage` prints its first line without figures, and does not ask again for an hour.
- Without a usable sign-in, `/usage` prints a cost summary and exits with status 0.

### The simulated service

`sim/server.go` uses the values of the real service: access tokens live 8 hours, a sign-in 30 days, the windows are 5 hours and 7 days and start with the first use. Work on an account at 100% is refused.

One setting is an assumption: `StrictRefresh`. With it, renewing a sign-in makes the refresh token that was used worthless. That is the worst case for a tool that keeps copies of a credential on several PCs, and it is the default. Whether the real service behaves this way is not known. A finding that depends on it is marked as such below.

## The oracle

A scenario does not check log lines. It checks what the PCs believe against what the service knows.

At every moment (`checkNow`):

- Every usage figure in every pool and on the share is one that account really had when it was measured. This is the check that finds figures recorded for the wrong account.
- No token appears in a log.
- Every pool file and the share file parse.

After the installation was left alone for 2.5 hours (`settle`):

- Every running PC and the share hold the same copy of every credential, the same verdict and the same names.
- No usable account is marked invalid, and no dead credential is trusted.
- An account whose last `/login` is still good has a working copy somewhere.
- Every running PC is logged in with a working credential if the pool has one.
- No PC sits on a full account while a free one exists.
- No temp file, measuring directory or share lock is left behind.

## Scenarios

| # | Test | Use case |
|---|---|---|
| 1 | `SteadyStateDoesNotSwitch` | Everybody below the threshold for two days |
| 2 | `SwitchRecordsTheNewAccountsOwnFigures` | A switch; then every account full |
| 3 | `AllAccountsFullWarns` | Least-used account, warning at most hourly |
| 4 | `ShutdownAndReturn` | A PC is off for a night and comes back |
| 5 | `LogoutThenLogin` | `/logout` ends a sign-in; `/login` revives it everywhere |
| 6 | `NewPCLogsInFromShare` | More PCs than licenses, PCs without a login |
| 7 | `ShareOutage` | The share is away for 12 hours |
| 8 | `RateLimitedForHours` | The usage service answers 429 to everyone |
| 9 | `RateLimitByLoad` | 429 after 8 reads in 10 minutes, five PCs on one account |
| 10 | `ManyPCsOneAccount` | Four PCs share one account for three days |
| 11 | `OneAccountTwoOrganizations` | One account id, two sets of limits |
| 12 | `LeftoversOfACrash` | Stale share lock, measuring directory, temp files |
| 13 | `WindowResetMakesAccountUsableAgain` | The 5-hour window ends |
| 14 | `WeeklyLimit` | The weekly limit, and its reset after 7 days |
| 15 | `SignInExpiryAndPurge` | Sign-ins run out after 30 days; deletion after 60 |
| 16 | `BusyUsersAreNotBlocked` | Users who work all day are not stopped while an account is free |
| 17 | `Matrix` | Random run, 3 simulated days, PCs 1, 2, 3, 5, 7, 10 × licenses 1, 2, 3, 5, 7, 10, 15, 20 |
| 18 | `MatrixConcurrent` | The same for 1 day with all PCs checking at the same moment in parallel |

In the random runs users work, PCs are switched off and on, sign-ins are ended and made again, accounts fill up, the share disappears and the usage service answers 429. Every fourth license is the previous account in another organization. A run is repeatable from its seed.

## Races

- **Between PCs, on the share.** `MatrixConcurrent` starts the checks of all PCs in the same simulated minute in parallel goroutines, together with what the users do in that minute. The share lock, the merge and the atomic writes run for real.
- **Inside one rotator.** `go test -race` covers the goroutines of the share timeout.
- **Between the rotator and Claude Code on one PC.** The users' work, `/login` and `/logout` touch the credential file while a check runs.

The sequential matrix is repeatable to the last detail. The concurrent one is not: the scheduler decides the interleaving.

## Not covered

- A `kill -9` in the middle of a check. Its leftovers are simulated (scenario 12), the kill itself is not.
- Clocks that disagree between PCs.
- `main.go`, the installers, Windows-specific code.
- The text of the real `/usage` output changing. The simulation prints what was captured from 2.1.347.

## Known limits the tests document

These are skipped unless `SIM_KNOWN=1` is set.

- **`KnownLimitRenewalLostByQuickLogin`.** Claude Code renews a sign-in and writes it to the credential file; the rotator copies it into the pool at its next check. A `/login` as another account within those five minutes replaces the file first. With `StrictRefresh` the copy in the pool is then dead and the account needs a new `/login`.
- **`BusyUsersAreNotBlocked` at 15 minutes.** An idle account is measured once an hour. After its window resets, a PC can believe for up to an hour that it is still full. The test allows 70 minutes; with `SIM_KNOWN=1` it allows 15.
