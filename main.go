// Command claude-rotate keeps a pool of Claude Code sign-ins in
// ~/.claude/.credentials.rotation.v2.json and switches the active one when
// it reaches a usage threshold on the 5-hour or weekly limit. With a network
// share, several PCs use one pool, and each sign-in is held by one PC at a
// time.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

var errAlreadyRunning = errors.New("another instance is already running")

func defaultDir() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".claude"
	}
	return filepath.Join(home, ".claude")
}

func main() {
	interval := flag.Duration("interval", 5*time.Minute, "time between checks")
	threshold := flag.Int("threshold", 90, "usage percentage that triggers rotation")
	once := flag.Bool("once", false, "run one cycle and exit")
	dryRun := flag.Bool("dry-run", false, "log what would happen; do not change the credential or pool files")
	dir := flag.String("claude-dir", defaultDir(), "Claude config directory")
	sharePath := flag.String("share", os.Getenv("CLAUDE_ROTATE_SHARE"), "optional network share: a pool file, or a directory holding "+poolFileName+", synced with the local pool (default $CLAUDE_ROTATE_SHARE)")
	purgeAfter := flag.Duration("purge-invalid-after", 60*24*time.Hour, "delete credentials that have been invalid for longer than this, locally and on the share (0 = never)")
	idleEvery := flag.Duration("idle-interval", time.Hour, "measure an account that is not active here when its usage figure is older than this (0 = never)")
	shareInit := flag.Bool("share-init", false, "create the pool file on the share if it does not exist")
	shareTimeout := flag.Duration("share-timeout", 15*time.Second, "give up on a share operation after this long")
	parkAfter := flag.Duration("park-after", defaultParkAfter, "give the sign-in back when no Claude process has run for this long (0 = never)")
	status := flag.Bool("status", false, "print every sign-in with its account, the PC that holds it, its state and usage, and exit")
	release := flag.String("release", "", "remove the claims that match a PC name, a sign-in id or the start of an account label, from any PC, and exit")
	list := flag.Bool("list", false, "print the accounts with the numbers -switch takes, say which are available, and exit")
	switchTo := flag.String("switch", "", "make an account the active one on this PC and exit: its number in -list, or part of its e-mail address, organization name or id")
	flag.Parse()
	switching := false
	flag.Visit(func(f *flag.Flag) { switching = switching || f.Name == "switch" })
	if switching && flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "claude-rotate: unexpected %q; put a name of several words in quotes and other options before -switch\n", flag.Args())
		os.Exit(2)
	}

	if *threshold < 1 || *threshold > 100 {
		fmt.Fprintln(os.Stderr, "claude-rotate: -threshold must be between 1 and 100")
		os.Exit(2)
	}
	if *interval <= 0 {
		fmt.Fprintln(os.Stderr, "claude-rotate: -interval must be positive")
		os.Exit(2)
	}

	// Claude Code creates the directory on its first start; on a machine
	// where it has never run, the rotator may be first.
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "claude-rotate:", err)
		os.Exit(1)
	}

	var request *switchRequest
	if *status || *list || switching || *release != "" {
		r := &rotator{dir: *dir, now: time.Now, logf: func(string, ...any) {}}
		if *sharePath != "" {
			r.share = newShare(*sharePath, false, *shareTimeout)
			r.share.track(*dir)
		}
		var err error
		switch {
		case *status:
			err = printStatus(os.Stdout, r)
		case *list:
			err = runList(os.Stdout, r)
		case switching:
			request, err = prepareSwitch(os.Stdout, r, *switchTo, *dryRun)
		default:
			err = runRelease(os.Stdout, r, *release)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "claude-rotate:", err)
			os.Exit(1)
		}
		if request == nil {
			return
		}
	}

	// Only one rotator may run per config directory.
	if err := lockSingle(filepath.Join(*dir, lockFileName)); errors.Is(err, errAlreadyRunning) && request != nil {
		// The running rotator owns the files: it does the switch.
		if err = writeSwitch(*dir, request); err == nil {
			err = finishSwitch(os.Stdout, *dir, request)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "claude-rotate:", err)
			os.Exit(1)
		}
		return
	} else if errors.Is(err, errAlreadyRunning) {
		fmt.Fprintln(os.Stderr, "claude-rotate: another instance is already running for", *dir)
		os.Exit(1)
	} else if err != nil {
		fmt.Fprintln(os.Stderr, "claude-rotate:", err)
		os.Exit(1)
	}

	var out io.Writer = os.Stderr
	logFile, err := openTrimLog(filepath.Join(*dir, logFileName), logMaxBytes, logKeepBytes)
	if err != nil {
		fmt.Fprintln(os.Stderr, "claude-rotate: no log file:", err)
	} else {
		defer logFile.Close()
		out = io.MultiWriter(os.Stderr, logFile)
	}
	logger := log.New(out, "claude-rotate: ", log.LstdFlags)

	// Point the CLI at the same directory when it is not the one it would use anyway.
	cliDir := ""
	if *dir != defaultDir() {
		cliDir = *dir
	}

	r := &rotator{
		dir:       *dir,
		threshold: *threshold,
		dryRun:    *dryRun,
		measure:   cliMeasure(realCLI, cliDir),
		now:       time.Now,
		logf:      logger.Printf,

		idleMeasure: cliMeasureIdle(realCLI, *dir),
		idleEvery:   *idleEvery,

		purgeAfter: *purgeAfter,
		procs:      claudeProcesses,
		parkAfter:  *parkAfter,
	}
	if *parkAfter == 0 {
		r.parkAfter = -1 // never
	}
	if *sharePath != "" {
		r.share = newShare(*sharePath, *shareInit, *shareTimeout)
		r.share.track(*dir)
	}
	r.warn = func(msg string) {
		logger.Printf("WARNING: %s", msg)
		if *dryRun {
			return
		}
		if err := notify("Claude credential rotation", msg); err != nil {
			logger.Printf("no desktop notification sent: %v", err)
		}
	}

	if request != nil {
		// No rotator runs, so this process does the switch, in one fast check.
		if *sharePath == "" && sharedBefore(*dir) {
			err = errors.New("this PC shares its pool, and claude-rotate is not running: start it, or name the share with -share")
		} else if err = writeSwitch(*dir, request); err == nil {
			if err = r.watch(); err == nil {
				err = finishSwitch(os.Stdout, *dir, request)
			}
			os.Remove(filepath.Join(*dir, switchFileName))
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "claude-rotate:", err)
			os.Exit(1)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *once {
		if err := r.cycle(ctx); err != nil {
			logger.Printf("error: %v", err)
			os.Exit(1)
		}
		return
	}

	logger.Printf("started: checking every %s, threshold %d%%, directory %s", *interval, *threshold, *dir)
	// The fast check runs every two seconds between the checks. Both run
	// in this one goroutine, so they never overlap.
	ticker := time.NewTicker(*interval)
	defer ticker.Stop()
	fast := time.NewTicker(watchEvery)
	defer fast.Stop()
	lastErr := ""
	for check := true; ; {
		var err error
		if check {
			err = r.cycle(ctx)
		} else {
			err = r.watch()
		}
		// The fast check repeats an error every two seconds; log it once.
		if msg := fmt.Sprint(err); err != nil && ctx.Err() == nil && (check || msg != lastErr) {
			logger.Printf("error: %v", err)
		}
		if !check || err != nil {
			lastErr = fmt.Sprint(err)
		}
		select {
		case <-ctx.Done():
			logger.Printf("stopped")
			return
		case <-ticker.C:
			check = true
		case <-fast.C:
			check = false
		}
	}
}

// watchEvery is how often the fast check runs.
const watchEvery = 2 * time.Second

// printStatus prints every sign-in of the pool, merged with the share when
// one is configured: its id, account, the PC that holds it, the state of
// the claim and the account's last-known usage. It writes nothing.
func printStatus(w io.Writer, r *rotator) error {
	p, err := viewPool(w, r)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SIGN-IN\tACCOUNT\tHELD BY\tSTATE\tUSAGE")
	now := time.Now()
	for _, e := range p.Credentials {
		holder, state := "-", "free"
		if e.Claim != nil {
			holder, state = e.Claim.Name, e.Claim.State+" since "+e.Claim.Since.Local().Format("01-02 15:04")
		}
		if e.Invalid {
			state = "invalid: " + e.InvalidReason
			if e.Claim != nil {
				state = e.Claim.State + ", " + state
			}
		}
		usage := "not measured yet"
		if u := p.accountUsage(e.key()); u != nil {
			usage = fmt.Sprintf("5h %d%% week %d%% (%s)", u.SessionPct, u.WeekPct, ago(now.Sub(u.MeasuredAt)))
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", short(e.ID), e.label(), holder, state, usage)
	}
	return tw.Flush()
}

// runRelease removes the claims that match target and says what it did.
func runRelease(w io.Writer, r *rotator, target string) error {
	released, err := releaseMatching(r, target)
	if err != nil {
		return err
	}
	var pcs []string
	for _, e := range released {
		fmt.Fprintf(w, "released %s, held by %s (%s)\n", e.signIn(), e.Claim.Name, e.Claim.State)
		pcs = append(pcs, e.Claim.Name)
	}
	fmt.Fprintf(w, "Claude Code must not be running on %s: an open session there still holds the sign-in and would end it for the next PC. That PC empties its credential file as soon as its claude-rotate sees the release.\n", strings.Join(pcs, ", "))
	return nil
}

// runList prints the accounts and how to switch to one.
func runList(w io.Writer, r *rotator) error {
	if err := r.ensureIdentity(); err != nil {
		return err
	}
	p, err := viewPool(w, r)
	if err != nil {
		return err
	}
	return printAccounts(w, r, p)
}

// prepareSwitch turns what the user typed after -switch into a request. If
// no account fits it, or the account is not available, it lists the
// accounts. The request is nil when there is nothing to do.
func prepareSwitch(w io.Writer, r *rotator, target string, dryRun bool) (*switchRequest, error) {
	if err := r.ensureIdentity(); err != nil {
		return nil, err
	}
	p, err := viewPool(w, r)
	if err != nil {
		return nil, err
	}
	k, err := findAccount(p, target)
	if err == nil {
		if e, state := p.pick(k, r.pcID, r.now()); e == nil {
			err = fmt.Errorf("account %s is %s", p.label(k), state)
		}
	}
	if err != nil {
		printAccounts(w, r, p)
		return nil, err
	}
	if dryRun {
		fmt.Fprintf(w, "dry run: would switch to account %s\n", p.label(k))
		return nil, nil
	}
	return &switchRequest{ID: newID(), Account: k.Account, Org: k.Org, At: r.now().UTC()}, nil
}

// finishSwitch waits for the answer to request q and prints it.
func finishSwitch(w io.Writer, dir string, q *switchRequest) error {
	msg, err := awaitSwitch(w, dir, q.ID, switchWait)
	if err == nil {
		fmt.Fprintln(w, msg)
	}
	return err
}
