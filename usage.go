package main

import (
	"context"
	"encoding/json"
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
	case !haveSession && !haveWeek && strings.TrimSpace(out) != "":
		// Without a usable sign-in the CLI prints something else, such as
		// the cost summary it shows to accounts without a subscription.
		return u, fmt.Errorf("%w: no 'Current session' or 'Current week' line in /usage output", errSignedOut)
	case !haveSession && !haveWeek:
		return u, errors.New("no 'Current session' or 'Current week' line in /usage output")
	case !haveSession:
		return u, errors.New("no 'Current session' line in /usage output")
	case !haveWeek:
		return u, errors.New("no 'Current week' line in /usage output")
	}
	return u, nil
}

// parseResets turns the end of a window as `/usage` prints it, such as
// "Dec 23, 4:50pm (Europe/Berlin)", into a time. The text has no year; it
// is the one that puts the end after measuredAt.
func parseResets(s string, measuredAt time.Time) (time.Time, bool) {
	text, zone, ok := strings.Cut(strings.TrimSuffix(s, ")"), " (")
	if !ok {
		return time.Time{}, false
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return time.Time{}, false
	}
	year := measuredAt.In(loc).Year()
	for _, layout := range []string{"2006 Jan 2, 3:04pm", "2006 Jan 2, 3pm"} {
		for _, y := range []int{year, year + 1} {
			t, err := time.ParseInLocation(layout, fmt.Sprintf("%d %s", y, text), loc)
			// An hour of slack: the figure can be a little older than
			// the moment it was recorded.
			if err == nil && t.After(measuredAt.Add(-time.Hour)) {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

// windowEnd describes the end of a usage window in this PC's time zone, or
// as the CLI printed it when that cannot be read. "-" means that the CLI
// named no end: no window is running.
func windowEnd(resets string, measuredAt, now time.Time) string {
	if resets == "" {
		return "-"
	}
	t, ok := parseResets(resets, measuredAt)
	if !ok {
		return resets
	}
	s := t.Local().Format("Mon Jan 2 15:04")
	if !t.After(now) {
		s += " (over)" // the figure is from before the end
	}
	return s
}

// errSignedOut marks a measurement in which the CLI ran but did not act as a
// signed-in subscription account: it could not use the credential. Seen with
// Claude Code 2.1.347 when the server refuses to renew the sign-in.
var errSignedOut = errors.New("the CLI is not signed in with this credential")

// errTransient marks a measurement that failed for a reason that says nothing
// about the credential (timeout, shutdown, CLI could not be started).
var errTransient = errors.New("transient failure")

// measureFunc returns the usage of whichever credential is active right now.
type measureFunc func(ctx context.Context) (Usage, error)

// cli is how the usage of a config directory is read: by running the real
// `claude`, or in tests by a simulation of it.
type cli struct {
	// run returns what `claude -p "/usage"` prints for configDir, which is
	// the CLI's default directory when empty.
	run func(ctx context.Context, configDir string) ([]byte, error)
	now func() time.Time
}

// realCLI runs the `claude` command found on PATH.
var realCLI = cli{run: execUsage, now: time.Now}

// execUsage runs `claude -p "/usage"`. configDir is passed to the CLI as
// CLAUDE_CONFIG_DIR when it is not empty.
func execUsage(ctx context.Context, configDir string) ([]byte, error) {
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
			return nil, fmt.Errorf("claude -p /usage: %w: %w", errTransient, err)
		}
		return nil, fmt.Errorf("claude -p /usage: %w: %s", err, snippet(exit.Stderr))
	}
	return out, nil
}

// usage reads and parses the usage of configDir.
func (c cli) usage(ctx context.Context, configDir string) (Usage, error) {
	out, err := c.run(ctx, configDir)
	if err != nil {
		return Usage{}, err
	}
	u, err := parseUsage(string(out))
	if err != nil {
		return u, fmt.Errorf("%w; output began: %s", err, snippet(out))
	}
	u.MeasuredAt = c.now().UTC()
	return u, nil
}

// cliMeasure measures the active credential of configDir, or of the CLI's
// default directory when configDir is empty.
func cliMeasure(c cli, configDir string) measureFunc {
	return func(ctx context.Context) (Usage, error) { return c.usage(ctx, configDir) }
}

// idleMeasureFunc returns the usage of a credential that is not the active
// one, and the credential as the CLI left it: the CLI renews an expired
// access token, and the renewed copy must replace the old one. after is nil
// when it could not be read; it can be set even when the measurement failed.
type idleMeasureFunc func(ctx context.Context, raw json.RawMessage) (u Usage, after json.RawMessage, err error)

// idleDirPattern names the throwaway config directories of cliMeasureIdle.
const idleDirPattern = ".rotation-measure-*"

// cliMeasureIdle measures a credential without making it the active one: the
// CLI runs against a throwaway config directory, created inside dir, that
// holds nothing but a copy of the credential.
func cliMeasureIdle(c cli, dir string) idleMeasureFunc {
	return func(ctx context.Context, raw json.RawMessage) (Usage, json.RawMessage, error) {
		tmp, err := os.MkdirTemp(dir, idleDirPattern) // mode 700
		if err != nil {
			return Usage{}, nil, fmt.Errorf("%w: %w", errTransient, err)
		}
		defer os.RemoveAll(tmp)
		if err := writeActive(tmp, raw); err != nil {
			return Usage{}, nil, fmt.Errorf("%w: %w", errTransient, err)
		}
		u, err := c.usage(ctx, tmp)
		after, _, rerr := readActive(tmp)
		if rerr != nil {
			after = nil
		}
		return u, after, err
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
