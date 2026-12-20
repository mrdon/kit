package anthropic

import (
	"context"
	"sync"
	"time"
)

// The test clock: what now() returns is the base clock a test installed
// (or the real one) plus everything the fake sleep has "slept". A retry
// loop that waits out a cooldown only works if waiting moves the clock
// the cooldown reads, as real sleeping does.
var testClock = struct {
	mu    sync.Mutex
	base  func() time.Time
	slept time.Duration
}{base: time.Now}

func installTestClock() {
	now = func() time.Time {
		testClock.mu.Lock()
		defer testClock.mu.Unlock()
		return testClock.base().Add(testClock.slept)
	}
}

// SetNowForTest swaps the cooldown clock and returns a restore func. Time
// the fake sleep (SetSleepForTest) has slept is added on top of fn.
func SetNowForTest(fn func() time.Time) (restore func()) {
	testClock.mu.Lock()
	old := testClock.base
	testClock.base = fn
	testClock.mu.Unlock()
	installTestClock()
	return func() {
		testClock.mu.Lock()
		testClock.base = old
		testClock.mu.Unlock()
	}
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
// it was asked to wait, moves the package clock forward by that much, and
// returns at once. It returns the waits so far and a restore func.
func SetSleepForTest() (waits func() []time.Duration, restore func()) {
	var (
		mu  sync.Mutex
		got []time.Duration
	)
	old := sleepFn
	installTestClock()
	sleepFn = func(_ context.Context, d time.Duration) error {
		mu.Lock()
		got = append(got, d)
		mu.Unlock()
		testClock.mu.Lock()
		testClock.slept += d
		testClock.mu.Unlock()
		return nil
	}
	return func() []time.Duration {
			mu.Lock()
			defer mu.Unlock()
			return append([]time.Duration(nil), got...)
		}, func() {
			sleepFn = old
			testClock.mu.Lock()
			testClock.slept = 0
			testClock.mu.Unlock()
		}
}
