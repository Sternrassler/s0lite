package testutil

import (
	"testing"
	"time"
)

// WaitFor pollt cond in kurzen Intervallen bis timeout und bricht den Test mit desc ab,
// falls die Bedingung nicht rechtzeitig erfüllt wird.
func WaitFor(tb testing.TB, timeout time.Duration, desc string, cond func() bool) {
	tb.Helper()
	if cond() {
		return
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		if cond() {
			return
		}
	}
	if cond() {
		return
	}
	tb.Fatalf("Timeout (%s) beim Warten auf %s", timeout, desc)
}
