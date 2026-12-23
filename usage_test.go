package main

import (
	"errors"
	"testing"
	"time"
)

// Output of `claude -p "/usage"` captured from Claude Code 2.1.346.
const sampleUsage = `You are currently using your subscription to power your Claude Code usage

Current session: 2% used · 30m of 5h · resets Dec 14, 11:20am (Europe/Berlin)
Current week (all models): 13% used · day 2 of 7 · resets Dec 19, 10pm (Europe/Berlin)
Current week (Fable): 14% used · resets Dec 19, 10pm (Europe/Berlin)

What's contributing to your usage?
Approximate · sessions on this machine only · shares overlap

Last 24h · 1363 requests · 3 sessions
  83%  Check which model "general-purpose" subagents use
`

func TestParseUsage(t *testing.T) {
	u, err := parseUsage(sampleUsage)
	if err != nil {
		t.Fatal(err)
	}
	if u.SessionPct != 2 || u.WeekPct != 14 {
		t.Fatalf("got session %d, week %d; want 2, 14", u.SessionPct, u.WeekPct)
	}
	if u.SessionResets != "Dec 14, 11:20am (Europe/Berlin)" || u.WeekResets != "Dec 19, 10pm (Europe/Berlin)" {
		t.Fatalf("resets = %q / %q", u.SessionResets, u.WeekResets)
	}
}

func TestParseUsageColoursAndCRLF(t *testing.T) {
	u, err := parseUsage("\x1b[1mCurrent session: 100% used\x1b[0m\r\n  Current week (all models): 7% used\r\n")
	if err != nil {
		t.Fatal(err)
	}
	if u.SessionPct != 100 || u.WeekPct != 7 {
		t.Fatalf("got %d / %d", u.SessionPct, u.WeekPct)
	}
}

func TestParseUsageRejectsIncompleteOutput(t *testing.T) {
	for _, out := range []string{
		"",
		"Not logged in",
		"Current session: 2% used",
		"Current week (all models): 13% used",
		"  83%  Check which model",
	} {
		if _, err := parseUsage(out); err == nil {
			t.Errorf("parseUsage(%q): want error", out)
		}
	}
}

func TestScore(t *testing.T) {
	if score(nil, t0) != 0 {
		t.Fatal("never measured should score 0")
	}
	u := &Usage{SessionPct: 95, WeekPct: 40, MeasuredAt: t0}
	if got := score(u, t0.Add(time.Hour)); got != 95 {
		t.Fatalf("fresh = %d", got)
	}
	if got := score(u, t0.Add(6*time.Hour)); got != 40 {
		t.Fatalf("after 5h window = %d", got)
	}
	if got := score(u, t0.Add(8*24*time.Hour)); got != 0 {
		t.Fatalf("after week window = %d", got)
	}
}

// Output of `claude -p "/usage"` when the usage endpoint answers 429,
// captured from Claude Code 2.1.347: the first line and nothing else.
func TestParseUsageWithoutFiguresIsTransient(t *testing.T) {
	_, err := parseUsage("You are currently using your subscription to power your Claude Code usage\n")
	if !errors.Is(err, errTransient) {
		t.Fatalf("err = %v, want a transient failure", err)
	}
	if _, err := parseUsage("Not logged in"); err == nil || errors.Is(err, errTransient) {
		t.Fatalf("err = %v, want a failure that is not transient", err)
	}
}

// Output of `claude -p "/usage"` when the server refused to renew the
// sign-in, captured from Claude Code 2.1.347.
func TestParseUsageSignedOut(t *testing.T) {
	_, err := parseUsage("Estimated cost:        $0.0000\nTotal duration (API):  0s\nUsage:                 0 input, 0 output, 0 cache read, 0 cache write\n")
	if !errors.Is(err, errSignedOut) || errors.Is(err, errTransient) {
		t.Fatalf("err = %v, want signed out and not transient", err)
	}
	if _, err := parseUsage(""); err == nil || errors.Is(err, errSignedOut) {
		t.Fatalf("empty output: err = %v, want an error that is not a verdict", err)
	}
}

func TestWindowEnd(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip(err)
	}
	at := time.Date(2026, 12, 23, 13, 0, 0, 0, berlin)
	local := func(y int, m time.Month, d, h, min int) string {
		return time.Date(y, m, d, h, min, 0, 0, berlin).Local().Format("Mon Jan 2 15:04")
	}
	for _, c := range []struct {
		resets string
		now    time.Time
		want   string
	}{
		{"Dec 23, 4:50pm (Europe/Berlin)", at, local(2026, 12, 23, 16, 50)},
		{"Dec 27, 4am (Europe/Berlin)", at, local(2026, 12, 27, 4, 0)},
		{"Jan 2, 4am (Europe/Berlin)", at, local(2027, 1, 2, 4, 0)}, // next year
		{"Dec 23, 4:50pm (Europe/Berlin)", at.Add(5 * time.Hour), local(2026, 12, 23, 16, 50) + " (over)"},
		{"", at, "-"},
		{"in a while", at, "in a while"},
	} {
		if got := windowEnd(c.resets, at, c.now); got != c.want {
			t.Errorf("%q: got %q, want %q", c.resets, got, c.want)
		}
	}
}
