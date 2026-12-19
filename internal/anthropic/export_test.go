package anthropic

import "time"

// SetNowForTest swaps the cooldown clock and returns a restore func.
func SetNowForTest(fn func() time.Time) (restore func()) {
	old := now
	now = fn
	return func() { now = old }
}
