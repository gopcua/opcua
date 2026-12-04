//go:build conformance

// A client that cancels a subscription whose monitored items have not yet
// delivered all their initial notifications must not stop the server
// answering the next CreateSubscription, on any connection. The cancel
// ends the subscription's own reader; the notifications still queued for
// it then have nowhere to go, and what the row scores is that the server
// treats them as that one subscription's loss: the same client's next
// CreateSubscription is answered and the server still answers a client
// that never held the cancelled subscription.
//
// The clauses: OPC 10000-4 §5.14.8 - DeleteSubscriptions deletes the
// subscriptions the request names and answers the client that asked;
// and OPC 10000-4 §5.14.2.2 - CreateSubscription returns the
// subscriptionId and "The actual publishing interval that the Server
// will use" (checked 2026-11-27 against
// https://reference.opcfoundation.org/specs/OPC-10000-4/5.14.2.2).
// Neither permits a server that has finished one client's delete to stop
// serving every other client, which is what the row scores; that
// reading is the row's, not the clauses' words. No conformance unit is
// named; a Part 7 server subscription unit was not verified.
//
// Neighbouring rows: delete_monitored_items_on_a_deleted_subscription_answers_test.go
// drives a deletion the server has already finished and scores its
// answers; this row drives a delete that completes while the
// initial notifications of 150 monitored items are still queued - the
// cancel is Subscription.Cancel, a DeleteSubscriptions call - and scores what the server does to everyone else while
// it digests it. hello_answered_after_a_client_resets_before_its_hello_test.go
// and hello_answered_while_another_client_stays_silent_test.go score the
// same answering obligation at the transport; a server can fail both for
// the same visible reason and the rows are kept apart because the
// mechanisms are different.
//
// The row runs against the in-tree gopcua server brought up by the
// shared fixture in harness.go. The scored CreateSubscription is the
// harness client's own; the GetEndpoints goes through
// getEndpointsAnswered, which connects a fresh client.
// The stimulus is the harness client's own Subscribe, 150 monitored
// items on the harness's one tag, and a Cancel that lands while the
// items' initial notifications are still queued - each item's creation
// queues its initial notification in the server's own background
// (server/monitored_item_service.go: go s.ChangeNotification(nodeid)).
// See harness.go.
//
// The row asserts the outcome: the next CreateSubscription is answered
// within respond and a fresh client's GetEndpoints within respond. A
// wall clock scores a wedge - a wedged accept of the scored request
// cannot be observed in-process except by outliving the bound - and the
// bound is not a timing assumption: a CreateSubscription the server is
// not wedging is a map insert and a round trip. The wedge this row
// catches is slow to tear down, so the failure line is the row's verdict
// and the cleanup lag after it is not a second failure; measured on the
// tree without the fix, srv.Close waits on the very locks the wedge
// holds. The row deliberately does not ask for the notifications to be
// delivered - the cancelled subscription's notifications are the
// stimulus, not the outcome, and whether the server drops or keeps them
// is a different behaviour from the one that stops it answering.
//
// The known-bug arm keys on an absence - no answer within respond -
// because a wedge leaves nothing to key on; the Subscribe and Monitor
// the row's setup completes on the same server are what show it was
// answering before the cancel.
//
// Reference stack read: open62541 runs every service under one
// serviceMutex and deletes a subscription and its monitored items
// synchronously inside DeleteSubscriptions (UA_Subscription_delete,
// src/server/ua_subscription.c), so nothing of a deleted subscription is
// left queued to block the next CreateSubscription; it passes this row.

package server

import (
	"context"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

func TestCreateSubscriptionAnswersAfterCancelWithQueuedNotifications(t *testing.T) {
	// knownBug records that gopcua does not do this yet; the text is logged
	// in place of a failure. ../README.md says when to delete it.
	const knownBug = "a cancelled subscription's queued notifications block the monitored item service lock, the delete holds the subscription service lock waiting for it, and the next CreateSubscription wedges the server's single message loop, so no client is answered any more (https://github.com/gopcua/opcua/pull/929)"

	h, teardown, why := startServerAndClient()
	defer teardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	ctx := context.Background()

	// The stimulus: a subscription with 150 monitored items on the one
	// tag, cancelled while the items' initial notifications are still
	// queued. Each item's creation starts a ChangeNotification that sends
	// one notification per item on the tag, up to 150 x 150 in all, into a
	// channel that holds 100; measured on main, the cancel lands while
	// those sends are pending in every run.
	sub, err := h.client.Subscribe(ctx, &opcua.SubscriptionParameters{
		Interval: 100 * time.Millisecond,
	}, make(chan *opcua.PublishNotificationData, 1000))
	if err != nil {
		t.Fatalf("could not set the test up: subscribe: %v", err)
	}

	node := ua.NewStringNodeID(h.ns.ID(), tag)
	items := make([]*ua.MonitoredItemCreateRequest, 150)
	for i := range items {
		items[i] = opcua.NewMonitoredItemCreateRequestWithDefaults(
			node, ua.AttributeIDValue, uint32(i+1))
	}
	res, err := sub.Monitor(ctx, ua.TimestampsToReturnBoth, items...)
	if err != nil {
		t.Fatalf("could not set the test up: monitor: %v", err)
	}
	for i, r := range res.Results {
		if r.StatusCode != ua.StatusOK {
			t.Fatalf("could not set the test up: item %d was refused: %v", i, r.StatusCode)
		}
	}

	if err := sub.Cancel(ctx); err != nil {
		t.Errorf("gopcua's own behaviour made this run unscoreable: cancel: %v", err)
		return
	}

	// The scored outcomes. The next CreateSubscription must be answered
	// - on the wire, the same client a conforming server owes a
	// subscription id - and a client that never held the cancelled
	// subscription must still be answered at all.
	sctx, scancel := context.WithTimeout(ctx, respond)
	defer scancel()
	_, subErr := h.client.Subscribe(sctx, &opcua.SubscriptionParameters{
		Interval: time.Second,
	}, make(chan *opcua.PublishNotificationData, 1))

	answered := getEndpointsAnswered(h.endpoint, respond)

	switch {
	case (subErr != nil || !answered) && knownBug != "":
		t.Logf("known bug: %s (CreateSubscription: %v; GetEndpoints answered: %v)",
			knownBug, subErr, answered)
	case subErr == nil && answered && knownBug != "":
		t.Errorf("this now passes (the next CreateSubscription was answered and the " +
			"server kept answering a client that never held the cancelled " +
			"subscription) - delete the knownBug constant, every arm that reads it, " +
			"and anything only those arms used, in the commit that fixed it")
	case subErr == nil && answered:
		t.Log("the next CreateSubscription was answered and the server kept answering")
	default:
		t.Errorf("cancelling a subscription whose notifications were still queued stopped "+
			"the server answering (CreateSubscription: %v; GetEndpoints answered: %v)",
			subErr, answered)
	}
}
