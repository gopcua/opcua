//go:build conformance

// CloseSession with deleteSubscriptions=true deletes the session's
// subscriptions. OPC 10000-4 §5.7.4.2 Table 19, on the Service's
// deleteSubscriptions parameter: "If the value is TRUE, the Server deletes
// all Subscriptions associated with the Session. If the value is FALSE, the
// Server keeps the Subscriptions associated with the Session until they
// timeout based on their own lifetime." (checked 2026-12-23 against
// https://reference.opcfoundation.org/Core/Part4/v105/docs/5.7.4.2.) This
// row scores the TRUE half of that parameter; gopcua did not do this until
// the GHSA-6gv5-xchf-r6q3 fix: at HEAD the handler drops the session from
// the broker and leaves the request's deleteSubscriptions field under a
// TODO (server/session_service.go:147), so every subscription a closed
// session owned stays registered with its run loop and the dead session's
// memory. No conformance unit covers this.
//
// The close owes the session's queued requests an answer as well, and the
// row scores that too. OPC 10000-4 §5.7.4.1, item 2 of what the Server does
// when it receives a CloseSession request: "It returns negative responses
// with the StatusCode Bad_SessionClosed to all requests that are currently
// outstanding" (checked 2026-12-23 against
// https://reference.opcfoundation.org/Core/Part4/v105/docs/5.7.4.1) - with
// deleteSubscriptions=true the deletes stop the run loops that would
// otherwise answer a queued Publish, so the close itself has to. The row
// queues one Publish on the session and scores the Bad_SessionClosed it
// comes back with. No conformance unit covers that either.
//
// Neighbouring rows:
// closesession_keeps_the_subscriptions_until_their_own_lifetime_expires_test.go
// scores the FALSE half of the same Table 19 parameter - one parameter, two
// behaviours, because only the FALSE half needs the lifetime machinery.
// create_subscription_revises_the_requested_counts_test.go scores the
// revision of Table 82 that bounds what "their own lifetime" can come to
// mean, without which the FALSE half's kept subscription is the advisory's
// immortal one. publish_without_subscriptions_answers_bad_no_subscription_
// test.go is what a session without subscriptions is owed; this row is what
// a session with one is owed when it ends with the flag set.
//
// The row runs against the in-tree gopcua server brought up by the shared
// fixture in harness.go. The subscription is created through
// createSubscriptionOverTheWire, so no client publish loop ever queues a
// Publish on the session and a subscription that vanishes after the close
// can only be CloseSession's doing, not a publish-starved expiry of the
// subscription's own - the one Publish the row queues for the §5.7.4.1
// arm is sent raw from the row itself, once the registry read has
// confirmed the subscription is live, and is waited for - held queued on
// the session, read through the subscription's own record - before the
// close is sent, so the close cannot overtake it and have the Publish
// handler answer it Bad_SessionIdInvalid on a session already dropped
// from the broker; the registry is read through registeredSubscription.
// See harness.go.
//
// The row asks the fixture for one client option of its own:
// AutoReconnect(false), through startServerAndClientWithClientOptions.
// The Bad_SessionClosed answer the §5.7.4.1 arm scores is, by the
// stack's own classification (internal/servicefault.ChannelLost), an
// error that ends the channel for whoever sent the request - so the
// client's monitor goroutine (client.go, monitor) answers it by closing
// the connection and the secure channel to recreate them. The close's
// own answer is already on the wire behind the queued Publish's: the
// server's one monitor goroutine sends the drain's Bad_SessionClosed
// before it sends the CloseSessionResponse (answerOutstandingPublishes
// runs inside the CloseSession handler, server/session_service.go), and
// with auto-reconnect on - the default - the monitor's teardown races
// the dispatcher's delivery of that answer. When the teardown wins, the
// in-flight CloseSession loses its answer to the closed connection and
// the row's own close fails with EOF - a timing flake at roughly one
// run in five, reproduced on plain main without -race. With
// auto-reconnect off the monitor marks the client Disconnected and
// returns without touching the connection, so both answers - the
// Publish's Bad_SessionClosed and the close's own - arrive
// deterministically, and the scored assertions are the same either way.
//
// The row asserts the outcome and nothing about how the server reaches it:
// the subscription is registered before the close - the constructed
// stimulus, not a hoped-for one - the CloseSession answer arrives Good
// within respond, the subscription is gone from the registry within
// respond of the answer, polled rather than read once because the fix
// deletes from a goroutine of the close handler's own (matching the
// DeleteSubscriptions service handler, server/subscription_service.go),
// and the queued Publish is answered within respond with a Publish
// response whose ServiceResult is Bad_SessionClosed - the shape the
// subscription run loop answers PubReqs with - scored both by the body
// the client received and by the error the client returns for the
// request, since the uasc dispatcher turns a non-Good ServiceResult into
// the request's error while still delivering the body. The bounds let a
// slow machine finish; they are not timing
// assumptions, the delete path is a map delete and a channel close. The
// row deliberately does not count goroutines - a process-wide
// number, unstable in a suite - the run-loop half of the reclamation is
// scored by the server package's unit test
// TestCloseSessionDeleteSubscriptionsReclaimsSubscriptionsAndRunLoops; and
// it asserts no monitored items, because none were created.
//
// Reference stack read: open62541 v1.4.22's Service_CloseSession
// (src/server/ua_services_session.c) falls through to
// UA_Server_removeSession with UA_SHUTDOWNREASON_CLOSE when
// deleteSubscriptions is true, and that deletes each of the session's
// subscriptions (UA_Subscription_delete), so it passes this row's delete
// arm. Eclipse Milo, node-opcua and UA-.NETStandard were not read for it,
// and the queued-Publish arm was checked against no stack's source - its
// citation is §5.7.4.1's own text - so neither arm is claimed to fail on
// any stack: no exception.

package server

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

func TestCloseSessionWithDeleteSubscriptionsTrueDeletesTheSubscriptions(t *testing.T) {
	// AutoReconnect(false) for the reason the header comment gives: the
	// Bad_SessionClosed answer the row scores must not let the client's
	// monitor tear the connection down while the close's own answer is
	// still in flight on it.
	h, teardown, why := startServerAndClientWithClientOptions(opcua.AutoReconnect(false))
	defer teardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	ctx := context.Background()

	// The advisory's parameters: a 600 s publishing interval and the
	// largest Counter values. A subscription created with them cannot
	// expire on its own during the row, so whatever is still registered
	// after the close is there because CloseSession left it, not because
	// the subscription's lifetime ran out.
	req := &ua.CreateSubscriptionRequest{
		PublishingEnabled:           true,
		RequestedPublishingInterval: 600000,
		RequestedLifetimeCount:      0x7FFFFFFF,
		RequestedMaxKeepAliveCount:  0x7FFFFFFF,
	}
	resp, cwhy := createSubscriptionOverTheWire(ctx, h.client, req)
	if cwhy != "" {
		t.Fatalf("could not set the test up: %s", cwhy)
	}
	subID := resp.SubscriptionID

	if !registeredSubscription(h.srv, subID) {
		t.Fatalf("could not set the test up: subscription %d is not registered, "+
			"so the close the row is about to score has nothing to delete", subID)
	}

	// A Publish queued on the closing session, for the §5.7.4.1 arm: raw
	// like everything else in this row, sent from a goroutine because the
	// server answers a Publish only when data, a keep-alive or the close
	// arrives, and its request's own deadline is respond. The answer
	// travels as one pair: the response body the client's handler
	// received, and the error the client returns for it - the uasc
	// dispatcher turns a non-Good ServiceResult into the request's error
	// while still handing the body to the handler
	// (uasc/secure_channel.go), so a Bad_SessionClosed answer shows up
	// as both.
	type publishOutcome struct {
		res *ua.PublishResponse
		err error
	}
	publishAnswer := make(chan publishOutcome, 1)
	go func() {
		pctx, cancel := context.WithTimeout(context.Background(), respond)
		defer cancel()
		var res *ua.PublishResponse
		err := h.client.Send(pctx, &ua.PublishRequest{
			SubscriptionAcknowledgements: []*ua.SubscriptionAcknowledgement{},
		}, func(v ua.Response) error {
			r, ok := v.(*ua.PublishResponse)
			if !ok {
				return fmt.Errorf("expected *ua.PublishResponse, got %T", v)
			}
			res = r
			return nil
		})
		publishAnswer <- publishOutcome{res: res, err: err}
	}()

	// Wait until the server holds the request queued - read through the
	// subscription's own record - before the close is sent, so the close
	// cannot overtake the Publish and have the Publish handler answer it
	// Bad_SessionIdInvalid on a session already dropped from the broker.
	// The subscription's 600 s interval and revised counts mean it cannot
	// answer the Publish itself, or expire, while this wait runs.
	queued := false
	queuedDeadline := time.Now().Add(respond)
	for time.Now().Before(queuedDeadline) {
		if sub := storedSubscription(h.srv, subID); sub != nil && sub.Session != nil &&
			len(sub.Session.PublishRequests) > 0 {
			queued = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !queued {
		t.Fatalf("could not set the test up: the raw Publish never reached the "+
			"session's queue within %v", respond)
	}

	if cwhy = closeSessionOverTheWire(ctx, h.client, true); cwhy != "" {
		t.Fatalf("could not set the test up: %s", cwhy)
	}
	// Detach so the teardown's client.Close sends no second CloseSession.
	if _, err := h.client.DetachSession(ctx); err != nil {
		t.Fatalf("could not set the test up: detach the closed session: %v", err)
	}

	deleted := false
	deadline := time.Now().Add(respond)
	for time.Now().Before(deadline) {
		if !registeredSubscription(h.srv, subID) {
			deleted = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	switch {
	case !deleted:
		t.Errorf("CloseSession answered but subscription %d stayed in the registry: OPC "+
			"10000-4 §5.7.4.2 makes the server delete all Subscriptions associated with "+
			"the Session when deleteSubscriptions is TRUE, and a dead session's "+
			"subscription holds its run loop and its memory forever", subID)
	default:
		t.Log("CloseSession with deleteSubscriptions=true deleted the session's " +
			"subscription from the registry")
	}

	// The queued Publish must come back as the close's negative answer:
	// §5.7.4.1's item 2, Bad_SessionClosed for the requests that were
	// outstanding when the session closed - a Publish response body
	// carrying the StatusCode, which the client also returns as the
	// request's error.
	select {
	case a := <-publishAnswer:
		switch {
		case a.err != nil && !errors.Is(a.err, ua.StatusBadSessionClosed):
			t.Errorf("gopcua's own behaviour made this run unscoreable: the queued "+
				"Publish did not complete: %v", a.err)
		case a.res == nil || a.res.ResponseHeader == nil:
			t.Errorf("gopcua's own behaviour made this run unscoreable: the queued " +
				"Publish was answered with a malformed Publish response")
		case a.res.ResponseHeader.ServiceResult != ua.StatusBadSessionClosed:
			t.Errorf("the Publish queued on the closing session was answered with "+
				"%v, not Bad_SessionClosed: OPC 10000-4 §5.7.4.1 has the Server "+
				"return negative responses with the StatusCode Bad_SessionClosed to "+
				"all requests that are currently outstanding", a.res.ResponseHeader.ServiceResult)
		case !errors.Is(a.err, ua.StatusBadSessionClosed):
			t.Errorf("the Publish queued on the closing session was answered with a "+
				"Publish response carrying Bad_SessionClosed, but the client "+
				"returned %v for the request: the negative response is the "+
				"request's answer, not an event that lost it", a.err)
		default:
			t.Log("the Publish queued on the closing session was answered with " +
				"Bad_SessionClosed")
		}
	case <-time.After(respond):
		t.Errorf("the Publish queued on the closing session was never answered "+
			"within %v: OPC 10000-4 §5.7.4.1 has the Server return negative "+
			"responses with the StatusCode Bad_SessionClosed to all requests that "+
			"are currently outstanding, and with the close deleting the "+
			"subscription whose run loop would have answered it, only the close "+
			"can", respond)
	}
}
