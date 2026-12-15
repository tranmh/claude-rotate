// Command claude-rotate keeps a pool of Claude Code OAuth credentials in
// ~/.claude/.credentials.rotation.json and switches the active credential
// when it reaches a usage threshold on the 5-hour or weekly limit.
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
	"syscall"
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
	flag.Parse()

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

	// Only one rotator may run per config directory.
	if err := lockSingle(filepath.Join(*dir, lockFileName)); errors.Is(err, errAlreadyRunning) {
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
	}
	if *sharePath != "" {
		r.share = newShare(*sharePath, *shareInit, *shareTimeout)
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
	ticker := time.NewTicker(*interval)
	defer ticker.Stop()
	for {
		if err := r.cycle(ctx); err != nil && ctx.Err() == nil {
			logger.Printf("error: %v", err)
		}
		select {
		case <-ctx.Done():
			logger.Printf("stopped")
			return
		case <-ticker.C:
		}
	}
}
