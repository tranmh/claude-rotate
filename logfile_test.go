package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTrimLogDropsOldestLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), logFileName)
	l, err := openTrimLog(path, 1000, 400)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	const lines = 500
	for i := 0; i < lines; i++ {
		if _, err := fmt.Fprintf(l, "line %04d of the log\n", i); err != nil {
			t.Fatal(err)
		}
		if info, _ := os.Stat(path); info.Size() > 1000 {
			t.Fatalf("after line %d the file has %d bytes, limit 1000", i, info.Size())
		}
	}
	data, _ := os.ReadFile(path)
	got := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	// Only whole lines, in order, ending with the newest one.
	for i, line := range got {
		want := fmt.Sprintf("line %04d of the log", lines-len(got)+i)
		if line != want {
			t.Fatalf("line %d = %q, want %q", i, line, want)
		}
	}
	if len(got) < 400/21-1 {
		t.Fatalf("only %d lines kept", len(got))
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 600", info.Mode().Perm())
	}
}

func TestTrimLogTrimsAnOversizedFileOnOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), logFileName)
	old := bytes.Repeat([]byte("old line\n"), 1000) // 9000 bytes
	if err := os.WriteFile(path, old, 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := openTrimLog(path, 1000, 400)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(l, "new line")
	l.Close()
	data, _ := os.ReadFile(path)
	if len(data) > 1000 || !bytes.HasPrefix(data, []byte("old line\n")) || !bytes.HasSuffix(data, []byte("old line\nnew line\n")) {
		t.Fatalf("got %d bytes: %.40q ... %.40q", len(data), data, data[max(0, len(data)-40):])
	}
}

func TestTrimLogLeavesSmallFileAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), logFileName)
	os.WriteFile(path, []byte("kept\n"), 0o600)
	l, err := openTrimLog(path, 1000, 400)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(l, "added")
	l.Close()
	if data, _ := os.ReadFile(path); string(data) != "kept\nadded\n" {
		t.Fatalf("got %q", data)
	}
}

// A single line longer than keep must not wedge the log.
func TestTrimLogSurvivesOneHugeLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), logFileName)
	l, err := openTrimLog(path, 1000, 400)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	fmt.Fprintln(l, strings.Repeat("x", 3000))
	fmt.Fprintln(l, "after")
	data, _ := os.ReadFile(path)
	if len(data) > 1000 || !bytes.HasSuffix(data, []byte("after\n")) {
		t.Fatalf("got %d bytes ending %.20q", len(data), data[max(0, len(data)-20):])
	}
}
