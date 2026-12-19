package anthropic

import (
	"context"
	"time"
)

// SetNowForTest swaps the cooldown clock and returns a restore func.
func SetNowForTest(fn func() time.Time) (restore func()) {
	old := now
	now = fn
	return func() { now = old }
}

// ResetUnstampedCallSites forgets the call sites warned about so far, so a
// test can see the once-per-site warning fire.
func ResetUnstampedCallSites() {
	unstampedSites.Range(func(k, _ any) bool {
		unstampedSites.Delete(k)
		return true
	})
}

// SetSleepForTest swaps the retry loop's wait for one that records what
// it was asked to wait and returns at once. It returns the waits so far
// and a restore func.
func SetSleepForTest() (waits func() []time.Duration, restore func()) {
	var got []time.Duration
	old := sleepFn
	sleepFn = func(_ context.Context, d time.Duration) error {
		got = append(got, d)
		return nil
	}
	return func() []time.Duration { return got }, func() { sleepFn = old }
}
