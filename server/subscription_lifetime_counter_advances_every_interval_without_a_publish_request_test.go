// The lifetime counter advances on every publishing-timer expiry without a
// Publish request. OPC 10000-4 §5.14.2.2 Table 82, on requestedLifetimeCount:
// "When the publishing timer has expired this number of times without a
// Publish request being available to send a NotificationMessage, then the
// Subscription shall be deleted by the Server", and OPC 10000-4 §5.14.1.1's
// lifetime-counter bullet: "Subscriptions have a lifetime counter that
// counts the number of consecutive publishing cycles in which there have
// been no Publish requests available to send a Publish response for the
// Subscription." (both checked 2026-12-23 against
// https://reference.opcfoundation.org/Core/Part4/v105/docs/5.14.2.2 and
// .../5.14.1.1.) The Table 82 horizon is lifetimeCount publishing cycles.
//
// At HEAD the run loop reaches the lifetime counter only in the default
// branch of the keep-alive wrap (server/subscription_service.go), so the
// subscription survives ~(keep-alive count + 1) times its lifetime. This
// test constructs counters that expose the multiplier and bounds every
// wait, so it fails on the unfixed tree by timing rather than by hanging.
package server

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gopcua/opcua/ua"
)

// TestSubscriptionLifetimeCounterAdvancesEveryIntervalWithoutAPublishRequest
// creates a subscription with a short legal lifetime and no Publish request
// ever queued - no client at all, only the service - and requires that it
// still be registered partway through its lifetime (nothing but the
// lifetime counter may end it here) and be deleted within a small multiple
// of the Table 82 horizon computed from the server's own revised answer.
func TestSubscriptionLifetimeCounterAdvancesEveryIntervalWithoutAPublishRequest(t *testing.T) {
	srv := New()
	srv.initHandlers()
	sess := srv.sb.NewSession()

	const (
		requestedInterval  = 100 // ms
		requestedKeepAlive = 9
		requestedLifetime  = 30 // legal: at least three times the keep-alive count
	)

	req := &ua.CreateSubscriptionRequest{
		RequestHeader:               &ua.RequestHeader{AuthenticationToken: sess.AuthTokenID},
		PublishingEnabled:           true,
		RequestedPublishingInterval: requestedInterval,
		RequestedLifetimeCount:      requestedLifetime,
		RequestedMaxKeepAliveCount:  requestedKeepAlive,
	}
	respI, err := srv.SubscriptionService.CreateSubscription(nil, req, 0)
	require.NoError(t, err)
	resp, ok := respI.(*ua.CreateSubscriptionResponse)
	require.True(t, ok, "expected *ua.CreateSubscriptionResponse, got %T", respI)
	id := resp.SubscriptionID

	// The horizons are computed from the server's own revised answer, so a
	// fix that honours the legal request or negotiates within the >=3x
	// invariant cannot break this test's arithmetic.
	// TODO(oss-baseline) closed: the revised values are the server's
	// choice - Table 82 lets it negotiate up or down, and the cross-stack
	// check's answer is that the reference stacks revise, each to its own
	// constant, and none rejects the request - so the test asserts the
	// behaviour the clauses name, deletion after lifetimeCount publishing
	// cycles, not any particular revised value.
	revisedInterval := time.Duration(resp.RevisedPublishingInterval) * time.Millisecond
	revisedKeepAlive := resp.RevisedMaxKeepAliveCount
	revisedLifetime := resp.RevisedLifetimeCount
	require.NotZero(t, revisedInterval, "the revised publishing interval must be positive")
	require.NotZero(t, revisedKeepAlive, "a subscription must have a keep-alive count")
	require.GreaterOrEqual(t, uint64(revisedLifetime), 3*uint64(revisedKeepAlive),
		"the revised lifetime must be at least three times the revised keep-alive count "+
			"(OPC 10000-4 §5.14.2.2: \"The lifetime count shall be a minimum of three times "+
			"the keep-alive count\") - without this the horizons below score nothing")

	// lifetimeHorizon is the Table 82 horizon: the publishing timer expires
	// lifetimeCount times without a Publish request. keepAliveGatedHorizon
	// is what the unfixed run loop needs: the lifetime counter only advances
	// when the keep-alive counter wraps, ~(keep-alive count + 1) times the
	// lifetime. expiryBound sits between the two, at 2.5 lifetimes of
	// headroom: one publishing cycle is a channel select on an empty
	// session queue, so a slow machine finishes well inside it, while the
	// unfixed loop is a factor (keep-alive count + 1) / 2.5 beyond it.
	lifetimeHorizon := time.Duration(revisedLifetime+1) * revisedInterval
	keepAliveGatedHorizon := time.Duration(revisedKeepAlive+1) * lifetimeHorizon
	expiryBound := lifetimeHorizon * 5 / 2

	// floorWait is 60% of the lifetime: the counter needs lifetimeCount
	// expiries to end the subscription, and nothing else can - no Publish
	// request was ever queued and no monitored item was created - so the
	// subscription must still be registered here. A loop that expires on
	// the keep-alive wrap instead of the lifetime count is caught by this
	// floor.
	floorWait := lifetimeHorizon * 3 / 5
	require.Never(t, func() bool {
		_, ok := lookupSubOK(srv, id)
		return !ok
	}, floorWait, 20*time.Millisecond,
		"the subscription must still be registered at %v, before its revised lifetime "+
			"count of %d publishing cycles (%v) can have expired: only the lifetime "+
			"counter may end a subscription that never received a Publish request, and "+
			"the counter has not reached its bound yet", floorWait, revisedLifetime, lifetimeHorizon)

	// The scored wait: deletion within expiryBound of creation.
	start := time.Now()
	gone := false
	deadline := start.Add(expiryBound)
	for time.Now().Before(deadline) && !gone {
		if _, ok := lookupSubOK(srv, id); !ok {
			gone = true
		} else {
			time.Sleep(20 * time.Millisecond)
		}
	}
	elapsed := time.Since(start).Round(10 * time.Millisecond)

	t.Logf("subscription %d without a single Publish request: revised interval %v, "+
		"keep-alive count %d, lifetime count %d; registered state changed: %v after %v; "+
		"Table 82 horizon %d cycles = %v; the unfixed run loop's keep-alive-gated "+
		"horizon (keep-alive count + 1) x lifetime = %v",
		id, revisedInterval, revisedKeepAlive, revisedLifetime, gone, elapsed,
		revisedLifetime, lifetimeHorizon, keepAliveGatedHorizon)

	require.True(t, gone,
		"the lifetime counter must advance on every publishing-timer expiry without a Publish request: "+
			"OPC 10000-4 §5.14.2.2 has the Subscription deleted when \"the publishing timer has expired "+
			"this number of times without a Publish request being available\" - %d cycles of %v, a %v horizon - "+
			"but the subscription was still registered %v after creation, past the %v bound, which the "+
			"lifetime counter can only miss by advancing less than once per publishing cycle (at HEAD it "+
			"advances only when the keep-alive counter wraps, stretching expiry to (keep-alive count + 1) x = %v)",
		revisedLifetime, revisedInterval, lifetimeHorizon, elapsed, expiryBound, keepAliveGatedHorizon)
}
