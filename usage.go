package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	ansiRe    = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)
	sessionRe = regexp.MustCompile(`^Current session:\s*(\d+)% used`)
	weekRe    = regexp.MustCompile(`^Current week \([^)]*\):\s*(\d+)% used`)
	resetsRe  = regexp.MustCompile(`resets (.+)$`)
)

// signedInLine is part of the first line `/usage` prints for a signed-in
// subscription account, with or without figures after it.
const signedInLine = "currently using your subscription"

// parseUsage extracts the 5-hour and weekly percentages from the output of
// `claude -p "/usage"`. The weekly figure is the highest of the weekly lines.
// MeasuredAt is left for the caller to fill in.
func parseUsage(out string) (Usage, error) {
	var u Usage
	haveSession, haveWeek := false, false
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(ansiRe.ReplaceAllString(line, ""))
		resets := ""
		if m := resetsRe.FindStringSubmatch(line); m != nil {
			resets = m[1]
		}
		if m := sessionRe.FindStringSubmatch(line); m != nil {
			u.SessionPct, _ = strconv.Atoi(m[1])
			u.SessionResets = resets
			haveSession = true
		} else if m := weekRe.FindStringSubmatch(line); m != nil {
			pct, _ := strconv.Atoi(m[1])
			if !haveWeek || pct > u.WeekPct {
				u.WeekPct = pct
				u.WeekResets = resets
			}
			haveWeek = true
		}
	}
	switch {
	case !haveSession && !haveWeek && strings.Contains(out, signedInLine):
		// The CLI is signed in but could not load the figures, typically
		// because the usage endpoint answered 429 (too many requests).
		return u, fmt.Errorf("%w: /usage printed no figures, the usage data could not be loaded", errTransient)
	case !haveSession && !haveWeek:
		return u, errors.New("no 'Current session' or 'Current week' line in /usage output")
	case !haveSession:
		return u, errors.New("no 'Current session' line in /usage output")
	case !haveWeek:
		return u, errors.New("no 'Current week' line in /usage output")
	}
	return u, nil
}

// errTransient marks a measurement that failed for a reason that says nothing
// about the credential (timeout, shutdown, CLI could not be started).
var errTransient = errors.New("transient failure")

// measureFunc returns the usage of whichever credential is active right now.
type measureFunc func(ctx context.Context) (Usage, error)

// cliMeasure measures usage by running `claude -p "/usage"`. configDir is
// passed to the CLI as CLAUDE_CONFIG_DIR when it is not empty.
func cliMeasure(configDir string) measureFunc {
	return func(ctx context.Context) (Usage, error) {
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "claude", "-p", "/usage")
		cmd.Dir = os.TempDir()
		hideWindow(cmd)
		if configDir != "" {
			cmd.Env = append(os.Environ(), "CLAUDE_CONFIG_DIR="+configDir)
		}
		out, err := cmd.Output()
		if err != nil {
			var exit *exec.ExitError
			if ctx.Err() != nil || !errors.As(err, &exit) {
				return Usage{}, fmt.Errorf("claude -p /usage: %w: %w", errTransient, err)
			}
			return Usage{}, fmt.Errorf("claude -p /usage: %w: %s", err, snippet(exit.Stderr))
		}
		u, err := parseUsage(string(out))
		if err != nil {
			return u, fmt.Errorf("%w; output began: %s", err, snippet(out))
		}
		u.MeasuredAt = time.Now().UTC()
		return u, nil
	}
}

// snippet returns the start of CLI output on one line, for error messages.
func snippet(b []byte) string {
	s := strings.Join(strings.Fields(ansiRe.ReplaceAllString(string(b), "")), " ")
	if len(s) > 160 {
		s = s[:160] + "..."
	}
	return strconv.Quote(s)
}
