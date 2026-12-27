package filelock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Another run holds the lock throughout. Times are the fake clock's.
func TestTake_Held(t *testing.T) {
	tests := []struct {
		name string
		wait time.Duration
		// interrupt ends the context this long into the wait; below 0, never.
		interrupt time.Duration
		want      error
		message   string
		takes     time.Duration
	}{
		{"without waiting", 0, -1, ErrLocked, "is held", 0},
		{"past the wait", 30 * time.Second, -1, ErrLocked, "still held after 30s", 30 * time.Second},
		{"interrupted", 2 * time.Minute, 5 * time.Second, context.Canceled, "interrupted waiting for", 5*time.Second + interruptedWait},
		{"interrupted before it waits", 2 * time.Minute, 0, context.Canceled, "interrupted waiting for", interruptedWait},
		{"interrupted near the end of the wait", 10 * time.Second, 10*time.Second - time.Millisecond, ErrLocked, "still held after 10s", 10 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.yaml.lock")
			synctest.Test(t, func(t *testing.T) {
				release, err := Take(t.Context(), path, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tt.interrupt == 0 {
					cancel()
				}
				if tt.interrupt > 0 {
					time.AfterFunc(tt.interrupt, cancel)
				}
				start := time.Now()
				_, err = Take(ctx, path, tt.wait)
				took := time.Since(start)
				if !errors.Is(err, tt.want) || !strings.Contains(err.Error(), tt.message) || !strings.Contains(err.Error(), path) {
					t.Errorf("Take = %v, want %v saying %q and naming %s", err, tt.want, tt.message, path)
				}
				if tt.want != ErrLocked && errors.Is(err, ErrLocked) {
					t.Errorf("Take = %v, which tells the caller to try again", err)
				}
				if took != tt.takes {
					t.Errorf("Take gave up after %s, want %s", took, tt.takes)
				}
			})
		})
	}
}

// An interrupted command still records what it did: it gets a lock that is
// free, or that another run releases soon after.
func TestTake_Interrupted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.yaml.lock")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		for _, wait := range []time.Duration{0, time.Minute} {
			release, err := Take(ctx, path, wait)
			if err != nil {
				t.Fatalf("Take of a free lock, waiting %s = %v", wait, err)
			}
			if wait == 0 {
				release()
				continue
			}
			time.AfterFunc(interruptedWait/2, release)
		}
		release, err := Take(ctx, path, time.Minute)
		if err != nil {
			t.Fatalf("Take of a lock released meanwhile = %v", err)
		}
		release()
	})
}

func TestTake_MakesTheDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache", "locks")
	release, err := Take(t.Context(), filepath.Join(dir, "a.lock"), 0)
	if err != nil {
		t.Fatal(err)
	}
	release()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Errorf("the lock directory's mode is %v, want 0700", info.Mode().Perm())
	}
}
