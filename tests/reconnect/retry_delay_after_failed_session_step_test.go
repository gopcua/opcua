//go:build conformance

// After the secure channel opens and a later step of reconnecting fails, a
// client configured with ReconnectInterval(d) must still leave at least d
// before its next connection attempt. This is gopcua's own contract, the
// one retry_delay_after_failed_open_test.go checks for a failed
// OpenSecureChannel. OPC 10000-4 §6.7 only says "If the OpenSecureChannel
// fails, the Client should delay the retry for a configurable time", so no
// clause covers a step after it; issue #982 is this row.
//
// The neighbour is retry_delay_after_failed_open_test.go. There every
// attempt fails at OpenSecureChannel, inside the Dial loop that already
// waits. Here OpenSecureChannel and ActivateSession succeed and the Read
// that UpdateNamespaces sends is refused, so each attempt fails after the
// Dial loop, on the path issue #982 reports.
//
// It runs against the default scripted server with RefuseReadAfterDrop: the
// server grants every connection and activation after the drop and answers
// every Read with Bad_ServerHalted. The client's attempts are read from the
// timestamps of the connections the server accepted. See harness.go.
//
// It asserts the smallest gap between attempts at two intervals, and that
// the shorter run stays under the longer interval. It does not assert how
// the CreateSession and ActivateSession failure paths behave: driving them
// would mean the server refusing an activation, which setupFailed treats as
// a run that cannot be scored.
//
// No other stack was read for this row.
//
// gopcua passes it since this row's change: until it, a failure after the
// secure channel opened went straight back to a new connection, and this
// row measured thousands of attempts in its window on main.

package reconnect

import (
	"testing"
	"time"
)

func TestRetryDelayAfterFailedSessionStep(t *testing.T) {
	var gaps []time.Duration
	for _, interval := range []time.Duration{shortInterval, longInterval} {
		run := runScenario(runOptions{
			ReconnectInterval:   interval,
			RefuseReadAfterDrop: true,
			Settle:              settleRetries,
		})
		if why := setupFailed(run); why != "" {
			t.Fatalf("could not set the test up: %s", why)
		}

		smallest, attempts := smallestGap(run)
		if attempts < minRetryAttempts {
			t.Errorf("the client was configured to retry every %s and made %d connection attempt(s) "+
				"in the %s after the drop, where %d are expected: it is not honouring the setting",
				interval, attempts, settleRetries, minRetryAttempts)
			return
		}
		if smallest < interval {
			t.Errorf("the client retried %s after the previous attempt, sooner than its configured "+
				"interval of %s (%d attempts after the drop)", smallest, interval, attempts)
		}
		gaps = append(gaps, smallest)
	}
	atShort, atLong := gaps[0], gaps[1]

	if atShort >= longInterval {
		t.Errorf("configured with %s the client still left at least %s between attempts, "+
			"as it did when configured with %s: it ignores the setting", shortInterval, atShort, longInterval)
	}
	t.Logf("smallest gap between attempts: %s at an interval of %s, %s at %s",
		atShort, shortInterval, atLong, longInterval)
}
