//go:build conformance

// CloseSession with deleteSubscriptions=false keeps the session's
// subscriptions, and they expire per their own lifetime. OPC 10000-4
// §5.7.4.2 Table 19: "If the value is FALSE, the Server keeps the
// Subscriptions associated with the Session until they timeout based on
// their own lifetime." (checked 2026-12-23 against
// https://reference.opcfoundation.org/Core/Part4/v105/docs/5.7.4.2.) What
// "their own lifetime" is, the Subscription model fixes: OPC 10000-4
// §5.14.2.2 Table 82, on requestedLifetimeCount: "When the publishing
// timer has expired this number of times without a Publish request being
// available to send a NotificationMessage, then the Subscription shall be
// deleted by the Server", and OPC 10000-4 §5.14.1.1's lifetime-counter
// bullet: "Subscriptions have a lifetime counter that counts the number of
// consecutive publishing cycles in which there have been no Publish
// requests available to send a Publish response for the Subscription."
// (checked 2026-12-23 against the same site.) The row holds the server to
// that timing: a kept subscription must be gone within a small multiple of
// its revised lifetime's publishing cycles, not merely eventually. With
// the library's own default parameters (opcua.DefaultSubscriptionInterval
// 100 ms, DefaultSubscriptionMaxKeepAliveCount 3000,
// DefaultSubscriptionLifetimeCount 10000) the unfixed run loop stretches a
// closed session's subscription to (3000+1)x(10000+1)x100 ms, about 34.7
// days - the advisory verification's measured finding - which is why the
// row requests small counters: to bring the defect inside a row's bound.
// gopcua did not do this until the
// GHSA-6gv5-xchf-r6q3 fix: at HEAD the run loop advances the lifetime
// counter only when the keep-alive counter wraps
// (server/subscription_service.go, the default branch of the keep-alive
// wrap), stretching every expiry by ~(keep-alive count + 1). No conformance unit covers this.
//
// Neighbouring rows:
// closesession_with_delete_subscriptions_true_deletes_the_subscriptions_
// test.go scores the TRUE half of the same Table 19 parameter;
// create_subscription_revises_the_requested_counts_test.go scores the
// Table 82 revision that bounds the counters this row's horizon is computed
// from. The server package's unit test
// TestSubscriptionLifetimeCounterAdvancesEveryIntervalWithoutAPublishRequest
// scores the same counter mechanism against the service directly, without
// the wire; this row scores it through a real close.
//
// The row runs against the in-tree gopcua server brought up by the shared
// fixture in harness.go. The subscription is created through
// createSubscriptionOverTheWire, so no Publish request is ever queued on
// the session: from creation the lifetime counter counts with nothing to
// reset it, per §5.14.1.1. The close goes through closeSessionOverTheWire
// with the flag false, and the registry is read through
// registeredSubscription. See harness.go.
//
// The row asserts two outcomes: the subscription is still registered when
// the CloseSession answer arrives - the FALSE half's keeping, which a
// server that deleted on any close fails - and it is gone within
// ownLifetimeBound of the answer. TODO(oss-baseline) closed: the bound is
// computed from the server's own revised counters in the
// CreateSubscription answer - (revised lifetime count + 1) publishing
// intervals, trebled - so the fix's choice of revised values cannot break
// the row; the row asserts the clause's timing, not any particular
// constant, and the cross-stack check's answer is that every reference
// stack revises and none rejects the request for its counts (the
// citations are in
// create_subscription_revises_the_requested_counts_test.go). The trebled
// bound lets a slow machine finish - one publishing cycle is a channel
// select on an empty session queue - while it still sits far below the
// unfixed run loop's (keep-alive count + 1)-stretched horizon. The row
// deliberately does not assert the StatusChangeNotification with
// Bad_Timeout that §5.14.1.1 asks a server to issue when the lifetime
// expires: the session is closed, no client is left to carry it to, and
// whether a live session's expired subscription gets one is a different
// behaviour; it does not score the keep-alive cadence either, which
// nothing here observes.
//
// Reference stack read: open62541 v1.4.22 keeps a closed session's
// subscriptions when deleteSubscriptions is false - Service_CloseSession
// detaches each one (src/server/ua_services_session.c) - and its publish
// callback advances the lifetime counter on every publishing cycle that
// finds no Publish response available and deletes the subscription once the
// counter passes lifeTimeCount (UA_Subscription_publish,
// src/server/ua_subscription.c), so it passes this row. Eclipse Milo,
// node-opcua and UA-.NETStandard were not read. No stack here fails it: no
// exception.

package server

import (
	"context"
	"testing"
	"time"

	"github.com/gopcua/opcua/ua"
)

func TestCloseSessionKeepsTheSubscriptionsUntilTheirOwnLifetimeExpires(t *testing.T) {
	h, teardown, why := startServerAndClient()
	defer teardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	ctx := context.Background()

	// Small counters, chosen so the two mechanisms separate inside a row:
	// a keep-alive count of 9 and a lifetime count of 20 at 100 ms make the
	// Table 82 horizon 21 publishing cycles (2.1 s) and the unfixed run
	// loop's gated horizon 10x that (21 s). The lifetime count of 20 is
	// below three times the keep-alive count of 9, so a fix that revises per
	// Table 82 raises the lifetime or lowers the keep-alive; the bound below
	// is computed from the revised answer either way.
	req := &ua.CreateSubscriptionRequest{
		PublishingEnabled:           true,
		RequestedPublishingInterval: 100,
		RequestedLifetimeCount:      20,
		RequestedMaxKeepAliveCount:  9,
	}
	resp, cwhy := createSubscriptionOverTheWire(ctx, h.client, req)
	if cwhy != "" {
		t.Fatalf("could not set the test up: %s", cwhy)
	}
	subID := resp.SubscriptionID

	if !registeredSubscription(h.srv, subID) {
		t.Fatalf("could not set the test up: subscription %d is not registered, "+
			"so the close the row is about to score has nothing to keep", subID)
	}

	// The Table 82 horizon from the server's own revised answer: the
	// publishing timer has to expire revisedLifetimeCount times without a
	// Publish request. TODO(oss-baseline) closed: computed from the
	// answer, not from the request, so the fix's revision cannot break
	// the row.
	revisedInterval := time.Duration(resp.RevisedPublishingInterval) * time.Millisecond
	lifetimeHorizon := time.Duration(resp.RevisedLifetimeCount+1) * revisedInterval
	keepAliveGatedHorizon := time.Duration(resp.RevisedMaxKeepAliveCount+1) * lifetimeHorizon
	// ownLifetimeBound trebles the horizon: headroom for a slow machine,
	// far below the gated horizon while the bug stands.
	ownLifetimeBound := 3 * lifetimeHorizon

	if cwhy = closeSessionOverTheWire(ctx, h.client, false); cwhy != "" {
		t.Fatalf("could not set the test up: %s", cwhy)
	}
	// Detach so the teardown's client.Close sends no second CloseSession.
	if _, err := h.client.DetachSession(ctx); err != nil {
		t.Fatalf("could not set the test up: detach the closed session: %v", err)
	}

	// The FALSE half's keeping, read as the answer arrives: a server that
	// deleted on any close is gone before any timing can be measured.
	kept := registeredSubscription(h.srv, subID)

	// The kept subscription must expire per its own lifetime. The wait is
	// bounded by ownLifetimeBound, computed above from the revised answer.
	closedAt := time.Now()
	expired := false
	deadline := closedAt.Add(ownLifetimeBound)
	for time.Now().Before(deadline) {
		if !registeredSubscription(h.srv, subID) {
			expired = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	t.Logf("subscription %d: revised interval %v, keep-alive count %d, lifetime count "+
		"%d; kept past the close: %v; expired within %v: %v (elapsed %v); Table 82 "+
		"horizon %v, keep-alive-gated horizon %v",
		subID, revisedInterval, resp.RevisedMaxKeepAliveCount, resp.RevisedLifetimeCount,
		kept, ownLifetimeBound, expired, time.Since(closedAt).Round(10*time.Millisecond),
		lifetimeHorizon, keepAliveGatedHorizon)

	switch {
	case !kept:
		t.Errorf("CloseSession was sent deleteSubscriptions=false and subscription %d "+
			"was gone from the registry as the answer arrived: OPC 10000-4 §5.7.4.2 "+
			"has the server keep the Subscriptions associated with the Session until "+
			"they timeout based on their own lifetime, and this server deleted them "+
			"on any close", subID)
	case kept && !expired:
		t.Errorf("subscription %d was kept past the close but was still registered %v "+
			"after it: OPC 10000-4 §5.14.2.2 has the server delete the Subscription "+
			"when the publishing timer has expired the revised lifetime count of %d "+
			"times without a Publish request, a %v horizon, and the lifetime counter "+
			"can only have missed it by advancing on something other than every "+
			"publishing-timer expiry", subID, ownLifetimeBound,
			resp.RevisedLifetimeCount, lifetimeHorizon)
	default:
		t.Log("CloseSession kept the subscription and it expired within its own lifetime")
	}
}
