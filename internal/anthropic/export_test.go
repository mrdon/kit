package anthropic

import "time"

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
