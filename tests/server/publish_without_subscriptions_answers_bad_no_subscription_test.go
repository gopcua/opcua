//go:build conformance

// A Publish request on a session that holds no subscription is answered
// right away with Bad_NoSubscription, not parked: the client that sent it
// gets its answer and can send another when a subscription exists.
//
// The clause: OPC 10000-4 §5.14.8.1 - when the last Subscription of a
// Session is deleted, the Publish requests still queued for it are
// de-queued and "shall be returned with Bad_NoSubscription" (checked
// 2026-11-27 against https://reference.opcfoundation.org/specs/OPC-10000-4/5.14.8.1).
// A Publish that arrives when no subscription exists is the same state
// the de-queue empties into, and a server that parks it instead has a
// client waiting for notifications nothing can produce; that reading of
// the arriving case is this row's, not the clause's words. No
// conformance unit is named; none was verified for the server side.
//
// Neighbouring rows: publish_answered_on_the_new_channel_after_reactivation_test.go
// scores the other Publish answer this area owes - the one to a client
// that re-activated its session on a new channel.
// delete_monitored_items_on_a_deleted_subscription_answers_test.go
// drives raw service calls through Client.Send the same way this row
// does, for the same reason: no client-side helper sends a Publish to a
// session with no subscription. The client-side half of this behaviour -
// a client that keeps publishing after a Bad_NoSubscription - is scored
// in tests/reconnect, data_resumes_after_late_bad_no_subscription_test.go.
//
// The row runs against the in-tree gopcua server brought up by the
// shared fixture in harness.go - its client, connected and holding an
// activated session, no subscription ever created - and speaks Publish
// as a raw service call through Client.Send. See harness.go.
//
// The row asserts the outcome: the Publish is answered within respond,
// and the answer's ServiceResult is Bad_NoSubscription. It scores
// whether an answer arrived from the response handler having run, not
// from Send's error: Send returns any ServiceResult that is not Good as
// its error (uasc/secure_channel.go:562), so the answer the row demands
// arrives as an error too. It deliberately does not score what a client
// does with the Bad_NoSubscription; that is
// ../reconnect/data_resumes_after_late_bad_no_subscription_test.go's. The
// known-bug arm keys on an absence - no
// answer within respond - because a parked request leaves nothing to
// key on; a server that answers nothing at all would land there as
// well, and the harness client's activated session is what shows the
// server was answering before. The bound is not a timing assumption: a
// Bad_NoSubscription is written by the request's own handler.
//
// Reference stack read: open62541's Service_Publish
// (src/server/ua_services_subscription.c) answers a Publish on a
// session whose subscription list is empty with
// UA_STATUSCODE_BADNOSUBSCRIPTION at once and queues nothing, so it
// passes this row. The scripted server in tests/reconnect answers the
// same way.

package server

import (
	"context"
	"testing"

	"github.com/gopcua/opcua/ua"
)

func TestPublishWithoutSubscriptionsAnswersBadNoSubscription(t *testing.T) {
	// knownBug records that gopcua does not do this yet; the text is logged
	// in place of a failure. ../README.md says when to delete it.
	const knownBug = "a Publish on a session without subscriptions is parked in the session's queue and never answered, so the client waits for a notification nothing can produce (https://github.com/gopcua/opcua/pull/934)"

	h, teardown, why := startServerAndClient()
	defer teardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	// The harness client holds an activated session and no subscription;
	// nothing else subscribes.
	pctx, pcancel := context.WithTimeout(context.Background(), respond)
	defer pcancel()
	var answered bool
	var serviceResult ua.StatusCode
	perr := h.client.Send(pctx, &ua.PublishRequest{
		SubscriptionAcknowledgements: []*ua.SubscriptionAcknowledgement{},
	}, func(v ua.Response) error {
		answered = true
		serviceResult = v.Header().ServiceResult
		return nil
	})

	switch {
	case !answered && knownBug != "":
		t.Logf("known bug: %s (the Publish was not answered within %v: %v)",
			knownBug, respond, perr)
	case answered && serviceResult == ua.StatusBadNoSubscription && knownBug != "":
		t.Errorf("this now passes (the Publish was answered right away with " +
			"Bad_NoSubscription) - delete the knownBug constant, every arm that " +
			"reads it, and anything only those arms used, in the commit that " +
			"fixed it")
	case answered && serviceResult == ua.StatusBadNoSubscription:
		t.Log("the Publish on a session without subscriptions was answered with Bad_NoSubscription")
	case answered:
		t.Errorf("the Publish on a session without subscriptions was answered with %v, "+
			"not Bad_NoSubscription", serviceResult)
	default:
		t.Errorf("a Publish on a session without subscriptions was not answered "+
			"within %v: %v", respond, perr)
	}
}
