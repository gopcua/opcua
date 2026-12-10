//go:build conformance

// A client that loses its transport and re-activates its session on a new
// secure channel keeps receiving its subscription's Publish responses:
// the subscription belongs to the session, and the session survived the
// transport loss, so the response to a Publish request that arrived on
// the new channel is owed on that channel - not on the dead one the
// subscription was created on - and the subscription must not be
// deleted for a send error on a channel nobody reads any more.
//
// The clauses: OPC 10000-4 §6.7 - the client re-establishes the
// connection by creating a new SecureChannel and activating the Session
// with ActivateSession, and "The ActivateSession assigns the new
// SecureChannel to the existing Session" (checked 2026-11-27 against
// https://reference.opcfoundation.org/specs/OPC-10000-4/6.7), which makes
// the session, not the channel, what the subscription hangs from; OPC
// 10000-4 §5.14.5.1 - "Since Publish requests are not directed to a
// specific Subscription, they may be used by any Subscription" (same
// date, .../5.14.5.1), so the request that arrived on the new channel is
// the one the surviving subscription answers; and OPC 10000-4 §5.14.1.2's
// state table - a subscription with nothing to report owes a queued
// Publish no answer until its keep-alive counter expires (transitions
// 13/15/16), so the row writes the tag after the re-activation to queue
// the notification that makes the answer owed at the next publishing
// interval. A subscription that dies because a response could not be
// sent deletes data the lifetime counter alone is given to expire. No
// conformance unit is named; the client-side half of this behaviour is
// scored in tests/reconnect, whose rows name the units they hold.
//
// Neighbouring rows: client_keeps_working_across_token_renewals_test.go
// scores the pair's survival of a secure-channel change the server
// initiates - a renewal on the same channel - where this row scores the
// pair's survival of the channel itself being replaced, which no other
// row reaches: the reconnect rows score the client against a scripted
// server, and the server rows here never replace the client's channel.
// publish_without_subscriptions_answers_bad_no_subscription_test.go
// scores the other Publish answer this area owes.
//
// The row runs against the in-tree gopcua server brought up by the
// shared fixture in harness.go; the subscription is the harness
// client's own (subscribeTo), the channel loss is the row's - the
// harness client is closed holding its session detached, exactly what a
// reconnecting client does - and the re-activation and the scored
// Publish are a second client's. See harness.go.
//
// The row asserts the outcome: a Publish sent on the new channel is
// answered on it within respond, the answer names the surviving
// subscription, and its ServiceResult is Good. Whether an answer arrived
// is read from the response handler having run, not from Send's error,
// which also carries any ServiceResult that is not Good. It does not ask
// which channel the server held a reference to, only where the answer
// lands. The stimulus is a value written to the tag after the
// re-activation, not subscribeTo's initial notification: that one was
// consumed on the old channel before the loss, and without a queued
// notification the subscription sits in the keep-alive state, where the
// state table owes a queued Publish no answer until the keep-alive
// counter expires - the client's default MaxKeepAliveCount is 3000
// (subscription.go:21), about 300 s at the harness's 100 ms interval,
// sixty times respond - so before the write the row could not tell a
// server that routes the answer rightly from one that merely owed no
// answer yet, and its known-bug arm fired on an absence no server owed.
// The write queues a data-change notification, which the same table
// answers at the subscription's next publishing interval, so the answer
// is owed well within respond and the arm keys on the routing, not on a
// timer. The write goes through the namespace (SetValue), the fixture's
// own path, not through either client, so it cannot lean on the channel
// the row is about to score. A small MaxKeepAliveCount on the row's
// subscription would owe an answer on the keep-alive timer as well, but
// it would score the server's keep-alive arithmetic rather than the
// notification this clause is about, and the subscription is
// subscribeTo's, whose parameters every row that calls it shares; the
// write leaves both alone. Whether the notification carries fresh or
// queued data is not this row's to score.
// The known-bug arm keys on an absence - no answer within respond -
// because an answer sent to a dead socket leaves nothing on the new
// channel to key on; the re-activation succeeding on the new channel is
// what shows the server was answering it.
//
// Reference stack read: open62541 sends each Publish response on
// sub->session->channel (src/server/ua_subscription.c), its
// ActivateSession re-attaches the session to the channel the request
// came in on (src/server/ua_services_session.c, "Session attached to new
// channel"), and a subscription whose session has no channel re-queues
// the request and marks itself late rather than being deleted. It
// passes this row. The client behaviour the row leans on - re-activating
// the session on a new channel - is the gopcua client's own
// restoreSession path (client.go).

package server

import (
	"context"
	"testing"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

func TestPublishAnsweredOnTheNewChannelAfterReactivation(t *testing.T) {
	// knownBug records that gopcua does not do this yet; the text is logged
	// in place of a failure. ../README.md says when to delete it.
	const knownBug = "the server sends every Publish response on the secure channel the subscription was created on and deletes the subscription when that send fails, so a client that re-activated its session on a new channel gets no answer and loses the subscription (https://github.com/gopcua/opcua/pull/934)"

	h, teardown, why := startServerAndClient()
	defer teardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	// The subscription's own teardown is not called: its Cancel would go
	// through the harness client, which the row closes below.
	_, why = h.subscribeTo(tag)
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	ctx := context.Background()

	// The subscription id the answers must name. It is read before the
	// channel loss, so a server that deletes the subscription and hands a
	// new id out cannot pass by renumbering.
	subID := h.sub.SubscriptionID

	// The channel loss, with the session kept: the harness client is
	// closed detached, the way a reconnecting client's old channel ends.
	sess, err := h.client.DetachSession(ctx)
	if err != nil {
		t.Errorf("gopcua's own behaviour made this run unscoreable: detach session: %v", err)
		return
	}
	if sess == nil {
		t.Fatalf("could not set the test up: the harness client held no session to re-activate")
	}
	if err := h.client.Close(ctx); err != nil {
		t.Errorf("gopcua's own behaviour made this run unscoreable: close the old channel: %v", err)
		return
	}

	// The new client: a new secure channel, the same session re-activated
	// on it, the shape OPC 10000-4 §6.7.2 names.
	c2, err := opcua.NewClient(h.endpoint, opcua.SecurityMode(ua.MessageSecurityModeNone))
	if err != nil {
		t.Fatalf("could not set the test up: new client: %v", err)
	}
	if err := c2.Dial(ctx); err != nil {
		t.Errorf("gopcua's own behaviour made this run unscoreable: dial the new channel: %v", err)
		return
	}
	defer func() { _ = c2.Close(ctx) }()
	if err := c2.ActivateSession(ctx, sess); err != nil {
		t.Errorf("gopcua's own behaviour made this run unscoreable: re-activate the session on the new channel: %v", err)
		return
	}

	// The stimulus, before the scored Publish: Send returns only once the
	// Publish is answered or respond has passed, so a write after it would
	// come too late to owe that Publish anything. The write hands the
	// subscription the notification that owes the next Publish an answer.
	// It goes through the namespace, the fixture's own path, not through
	// either client, so it cannot lean on the channel the row is about to
	// score. Without it the subscription sits in the keep-alive state and
	// owes a Publish no answer until the keep-alive counter expires - the
	// client's default MaxKeepAliveCount is 3000, about 300 s at this
	// interval, sixty times respond (OPC 10000-4 §5.14.1.2, state table,
	// transitions 13/15/16) - and the row would be waiting on a timer no
	// server owes it within the bound.
	h.ns.SetValue(tag, int32(1))

	// The scored Publish: sent on the new channel, answered on it.
	pctx, pcancel := context.WithTimeout(ctx, respond)
	defer pcancel()
	var answered bool
	var subIDAnswered uint32
	var serviceResult ua.StatusCode
	perr := c2.Send(pctx, &ua.PublishRequest{
		SubscriptionAcknowledgements: []*ua.SubscriptionAcknowledgement{},
	}, func(v ua.Response) error {
		answered = true
		serviceResult = v.Header().ServiceResult
		if r, ok := v.(*ua.PublishResponse); ok {
			subIDAnswered = r.SubscriptionID
		}
		return nil
	})

	right := answered && serviceResult == ua.StatusOK && subIDAnswered == subID

	switch {
	case !answered && knownBug != "":
		t.Logf("known bug: %s (the write after the re-activation queued the "+
			"notification that owed the queued Publish an answer, and none "+
			"arrived on the new channel within %v: %v)",
			knownBug, respond, perr)
	case right && knownBug != "":
		t.Errorf("this now passes (the Publish sent on the new channel was answered " +
			"on it, naming the surviving subscription) - delete the knownBug " +
			"constant, every arm that reads it, and anything only those arms " +
			"used, in the commit that fixed it")
	case right:
		t.Logf("the Publish sent on the new channel was answered on it, naming subscription %d", subID)
	case answered:
		t.Errorf("the Publish sent on the new channel was answered wrongly: "+
			"subscription %d, not %d; service result %v", subIDAnswered, subID, serviceResult)
	default:
		t.Errorf("a client that re-activated its session on a new secure channel "+
			"got no answer to its Publish within %v: %v", respond, perr)
	}
}
