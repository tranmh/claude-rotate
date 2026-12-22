//go:build !windows

package main

import (
	"errors"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// The lock must outlive garbage collection: a lock file nobody refers to is
// closed by its finalizer, which gives the lock up.
func TestLockSingleSurvivesGarbageCollection(t *testing.T) {
	path := filepath.Join(t.TempDir(), lockFileName)
	if err := lockSingle(path); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		runtime.GC()
		time.Sleep(10 * time.Millisecond) // finalizers run in their own goroutine
	}
	if err := lockSingle(path); !errors.Is(err, errAlreadyRunning) {
		t.Fatalf("a second rotator got the lock: %v", err)
	}
}
