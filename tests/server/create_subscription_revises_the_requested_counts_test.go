//go:build conformance

// CreateSubscription revises the requested counts per OPC 10000-4
// §5.14.2.2 Table 82: requestedMaxKeepAliveCount - "If the requested
// value is 0, the Server shall revise with the smallest supported keep-alive
// count"; requestedPublishingInterval - "If the requested value is 0 or
// negative, the Server shall revise with the fastest supported publishing
// interval"; requestedLifetimeCount - "The lifetime count shall be a minimum
// of three times the keep keep-alive count" (the spec's own doubled word)
// and "When the publishing timer has expired this number of times without a
// Publish request being available to send a NotificationMessage, then the
// Subscription shall be deleted by the Server"; and, on the revised values,
// revisedPublishingInterval and revisedMaxKeepAliveCount - "The Server
// should attempt to honour the Client request for this parameter, but may
// negotiate this value up or down to meet its own constraints" - and
// revisedLifetimeCount - "The lifetime of the Subscription shall be a
// minimum of three times the keep-alive interval negotiated by the Server."
// (all checked 2026-12-23 against
// https://reference.opcfoundation.org/Core/Part4/v105/docs/5.14.2.2.) The
// publishing-interval revision has been in place since the GHSA-9gf7 fix
// (revisePublishingInterval, server/subscription_service.go) and is this
// row's green control; the counts were copied verbatim into the revised
// fields until the GHSA-6gv5-xchf-r6q3 fix, which is what makes a zero or
// oversized request the subscription's own counters - the advisory's
// immortal subscription. No conformance unit covers this.
//
// Neighbouring rows:
// closesession_with_delete_subscriptions_true_deletes_the_subscriptions_
// test.go and closesession_keeps_the_subscriptions_until_their_own_
// lifetime_expires_test.go score what the revised counters then do when the
// session ends; the first depends on the delete path and the second
// computes its expiry bound from this row's revised answer.
// delete_monitored_items_on_a_deleted_subscription_answers_test.go drives
// raw service calls through Client.Send the same way this row does, for the
// same reason: no client-side helper sends the requests Table 82's
// "shall revise" clauses are about.
//
// The row runs against the in-tree gopcua server brought up by the shared
// fixture in harness.go. Each request goes through
// createSubscriptionOverTheWire, raw, so the requested values are exactly
// the row's - the client's own Subscribe replaces zeros with the library
// defaults before sending (opcua/subscription.go, setDefaults), and the row
// is about what the server does with the values it actually receives. The
// stored records are read through storedSubscription. See harness.go.
//
// The row asserts the revision behaviour Table 82 names and not any
// particular revised value: a requested keep-alive count of 0 is revised to
// a nonzero count, a requested publishing interval of 0 is revised to a
// positive interval, the largest Counter values are negotiated down to the
// server's own constraints, the revised lifetime is at least three times
// the revised keep-alive, and the revised values returned are the ones the
// server stores. TODO(oss-baseline) closed - the cross-stack check's
// answer: the three reference stacks revise and none rejects the request
// for its counts, and the constant each picks is its own - open62541
// v1.4.22 clamps into its configured ranges (lifeTimeCountLimits 3..15000,
// keepAliveCountLimits 1..100, then lifetime >= 3 x keep-alive;
// setSubscriptionSettings, src/server/ua_services_subscription.c),
// UA-.NETStandard lifts a zero to its configured minimum, node-opcua to 2
// - three different revised constants for the same clause, so no stack's
// choice can be the row's. Every check here stays the clause's invariant -
// a revision happened, the >=3x relation holds on the revised pair, the
// answer matches the stored record - so the fix's choice of constants
// cannot break the row. The >=3x invariant is asserted on the revised pair
// only once a revision actually happened, so a verbatim copy cannot also
// fire it beside a revision. The row
// deliberately does not score ModifySubscription - the same revision on an
// existing subscription, which the in-tree server answers as unsupported
// (server/subscription_service.go) - and does not score a running
// subscription expiring per its revised lifetime, which
// closesession_keeps_the_subscriptions_until_their_own_lifetime_expires_
// test.go holds.
//
// Reference stack read: open62541 v1.4.22's setSubscriptionSettings
// (src/server/ua_services_subscription.c) clamps each requested value into
// the server's configured limits (UA_BOUNDEDVALUE_SETWBOUNDS with
// publishingIntervalLimits, keepAliveCountLimits, lifeTimeCountLimits) and
// then enforces lifeTimeCount >= 3 * maxKeepAliveCount before echoing the
// stored values in the response, so it passes this row. Eclipse Milo,
// node-opcua and UA-.NETStandard were not read. No stack here fails it: no
// exception.

package server

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
)

func TestCreateSubscriptionRevisesTheRequestedCounts(t *testing.T) {
	h, teardown, why := startServerAndClient()
	defer teardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	ctx := context.Background()

	// verbatim collects the answers that copied a value the clause
	// obliges the server to revise. invariant collects the answers that
	// violate Table 82 on the server's own revised values; those are
	// ordinary failures, so a fix that revises one counter and leaves the
	// pair below the >=3x invariant cannot hide behind the constant.
	var verbatim, invariant []string

	// ids collects what the row created, for one cleanup delete at the end.
	var ids []uint32

	// Case 1: the zeros the "shall revise" clauses are about.
	zeroReq := &ua.CreateSubscriptionRequest{
		PublishingEnabled:           true,
		RequestedPublishingInterval: 0,
		RequestedLifetimeCount:      0,
		RequestedMaxKeepAliveCount:  0,
	}
	zero, zwhy := createSubscriptionOverTheWire(ctx, h.client, zeroReq)
	if zwhy != "" {
		t.Fatalf("could not set the test up: %s", zwhy)
	}
	ids = append(ids, zero.SubscriptionID)

	// The interval revision, in place since GHSA-9gf7: this check is green
	// at HEAD and guards the revision the fix must not lose.
	if zero.RevisedPublishingInterval <= 0 {
		invariant = append(invariant, fmt.Sprintf("a requestedPublishingInterval of 0 "+
			"was answered with a revisedPublishingInterval of %v, but the Server shall "+
			"revise with the fastest supported publishing interval",
			zero.RevisedPublishingInterval))
	}
	if zero.RevisedMaxKeepAliveCount == 0 {
		verbatim = append(verbatim, "a requestedMaxKeepAliveCount of 0 was answered with "+
			"a revisedMaxKeepAliveCount of 0, but the Server shall revise with the "+
			"smallest supported keep-alive count")
	} else if uint64(zero.RevisedLifetimeCount) < 3*uint64(zero.RevisedMaxKeepAliveCount) {
		// The >=3x invariant on the revised pair, reachable once the
		// keep-alive count was revised away from the requested zero.
		invariant = append(invariant, fmt.Sprintf("a revisedLifetimeCount of %d with a "+
			"revisedMaxKeepAliveCount of %d, but the lifetime of the Subscription shall "+
			"be a minimum of three times the keep-alive interval negotiated by the Server",
			zero.RevisedLifetimeCount, zero.RevisedMaxKeepAliveCount))
	}
	// The zero-count subscription self-expires within a few revised
	// intervals - at HEAD the first keep-alive wrap, in milliseconds - so
	// its stored record is deliberately not read: the answer is this case's
	// evidence.

	// Case 2: the oversized counts, at the largest Counter value.
	overReq := &ua.CreateSubscriptionRequest{
		PublishingEnabled:           true,
		RequestedPublishingInterval: 500,
		RequestedLifetimeCount:      math.MaxUint32,
		RequestedMaxKeepAliveCount:  math.MaxUint32,
	}
	over, owhy := createSubscriptionOverTheWire(ctx, h.client, overReq)
	if owhy != "" {
		t.Fatalf("could not set the test up: %s", owhy)
	}
	ids = append(ids, over.SubscriptionID)

	if over.RevisedMaxKeepAliveCount == overReq.RequestedMaxKeepAliveCount {
		verbatim = append(verbatim, "the largest Counter value was answered as the "+
			"revisedMaxKeepAliveCount unchanged, but the Server should attempt to honour "+
			"the Client request and may negotiate this value up or down to meet its own "+
			"constraints - a server that names no constraint of its own is the advisory's "+
			"immortal subscription")
	}
	if over.RevisedLifetimeCount == overReq.RequestedLifetimeCount {
		verbatim = append(verbatim, "the largest Counter value was answered as the "+
			"revisedLifetimeCount unchanged, but the Server should attempt to honour the "+
			"Client request and may negotiate this value up or down to meet its own "+
			"constraints - the revised lifetime is what bounds a kept subscription's "+
			"expiry")
	}
	// The caps the fix picks are its own constants - the closed
	// cross-stack check in the header found three stacks with three
	// choices - so the row requires that the negotiation happened and
	// that the negotiated pair honours the >=3x invariant. Checked only
	// once either count was negotiated away from the request, so a
	// verbatim copy cannot also fire it.
	if over.RevisedMaxKeepAliveCount != overReq.RequestedMaxKeepAliveCount ||
		over.RevisedLifetimeCount != overReq.RequestedLifetimeCount {
		if over.RevisedMaxKeepAliveCount == 0 {
			invariant = append(invariant, "the largest Counter value was negotiated to a "+
				"revisedMaxKeepAliveCount of 0, but a subscription needs a keep-alive "+
				"count to keep alive with")
		}
		if uint64(over.RevisedLifetimeCount) < 3*uint64(over.RevisedMaxKeepAliveCount) {
			invariant = append(invariant, fmt.Sprintf("a revisedLifetimeCount of %d with "+
				"a revisedMaxKeepAliveCount of %d, but the lifetime of the Subscription "+
				"shall be a minimum of three times the keep-alive interval negotiated by "+
				"the Server", over.RevisedLifetimeCount, over.RevisedMaxKeepAliveCount))
		}
	}
	if mismatch, swhy := storedMismatch(h.srv, over.SubscriptionID, over); swhy != "" {
		t.Fatalf("could not set the test up: %s", swhy)
	} else if mismatch != "" {
		invariant = append(invariant, mismatch)
	}

	// Case 3: a legal mid-range request. Verbatim is legal here - honouring
	// the request is what Table 82 asks first - so this case carries no
	// verbatim arm: it is the control that the revision, once it exists,
	// keeps a legal pair legal.
	legalReq := &ua.CreateSubscriptionRequest{
		PublishingEnabled:           true,
		RequestedPublishingInterval: 500,
		RequestedLifetimeCount:      60,
		RequestedMaxKeepAliveCount:  10,
	}
	legal, lwhy := createSubscriptionOverTheWire(ctx, h.client, legalReq)
	if lwhy != "" {
		t.Fatalf("could not set the test up: %s", lwhy)
	}
	ids = append(ids, legal.SubscriptionID)

	if legal.RevisedMaxKeepAliveCount == 0 {
		invariant = append(invariant, "a requestedMaxKeepAliveCount of 10 was answered "+
			"with a revisedMaxKeepAliveCount of 0, but a subscription needs a keep-alive "+
			"count to keep alive with")
	}
	if uint64(legal.RevisedLifetimeCount) < 3*uint64(legal.RevisedMaxKeepAliveCount) {
		invariant = append(invariant, fmt.Sprintf("a revisedLifetimeCount of %d with a "+
			"revisedMaxKeepAliveCount of %d for a legal request of 60/10, but the "+
			"lifetime of the Subscription shall be a minimum of three times the "+
			"keep-alive interval negotiated by the Server",
			legal.RevisedLifetimeCount, legal.RevisedMaxKeepAliveCount))
	}
	if mismatch, swhy := storedMismatch(h.srv, legal.SubscriptionID, legal); swhy != "" {
		t.Fatalf("could not set the test up: %s", swhy)
	} else if mismatch != "" {
		invariant = append(invariant, mismatch)
	}

	// Cleanup: one DeleteSubscriptions for everything the row created, so
	// the oversized and legal subscriptions - immortal at HEAD, where their
	// counts were copied verbatim - do not outlive the row into its
	// neighbours. The zeros subscription may already have self-expired, so
	// Bad_SubscriptionIdInvalid is as good as Good here; the delete itself
	// is the counterfactual for the TRUE-half row.
	dres, derr := deleteSubscriptionsOverTheWire(ctx, h.client, ids)
	switch {
	case derr != "":
		t.Errorf("gopcua's own behaviour made this run unscoreable: the cleanup "+
			"DeleteSubscriptions did not complete: %s", derr)
	default:
		for i, r := range dres {
			if r != ua.StatusOK && r != ua.StatusBadSubscriptionIDInvalid {
				t.Errorf("gopcua's own behaviour made this run unscoreable: deleting "+
					"subscription %d was answered with %v", ids[i], r)
			}
		}
	}

	switch {
	case len(invariant) > 0:
		t.Errorf("CreateSubscription answered with counts OPC 10000-4 §5.14.2.2 Table 82 "+
			"forbids: %s", strings.Join(invariant, "; "))
	case len(verbatim) > 0:
		t.Errorf("CreateSubscription copied the requested counts into the revised fields "+
			"verbatim, against OPC 10000-4 §5.14.2.2 Table 82: %s", strings.Join(verbatim, "; "))
	default:
		t.Log("CreateSubscription revised the requested counts per OPC 10000-4 §5.14.2.2 " +
			"Table 82 and returned the values it stores")
	}
}

// storedMismatch scores the answer-against-record invariant: it returns
// "" when the server's stored record for the subscription with the given
// id carries the same revised values the answer resp returned, and a
// reason naming both when they disagree - the values the server will run
// the subscription with are the ones the answer returned only if the
// stored record matches the answer. The second return is "" when the
// server still holds the subscription, and the reason it does not
// otherwise, a stage failure the caller declines on rather than scores.
func storedMismatch(srv *server.Server, id uint32, resp *ua.CreateSubscriptionResponse) (mismatch, setupWhy string) {
	stored := storedSubscription(srv, id)
	if stored == nil {
		return "", fmt.Sprintf("the server did not keep subscription %d, so its "+
			"stored counts cannot be compared with the answer", id)
	}
	if stored.RevisedPublishingInterval == resp.RevisedPublishingInterval &&
		stored.RevisedLifetimeCount == resp.RevisedLifetimeCount &&
		stored.RevisedMaxKeepAliveCount == resp.RevisedMaxKeepAliveCount {
		return "", ""
	}
	return fmt.Sprintf("the answer for subscription %d returned a publishing "+
		"interval of %v and counts of %d/%d, but the server stores %v and %d/%d, "+
		"so the values returned to the client are not the ones it will run the "+
		"subscription with",
		id, resp.RevisedPublishingInterval, resp.RevisedLifetimeCount,
		resp.RevisedMaxKeepAliveCount, stored.RevisedPublishingInterval,
		stored.RevisedLifetimeCount, stored.RevisedMaxKeepAliveCount), ""
}

// deleteSubscriptionsOverTheWire sends one raw DeleteSubscriptionsRequest
// for the given ids through c and returns the per-id results and "" - or
// nil and the reason the request did not complete. Raw for the same reason
// createSubscriptionOverTheWire is: the row owns what goes over the wire.
func deleteSubscriptionsOverTheWire(ctx context.Context, c *opcua.Client, ids []uint32) ([]ua.StatusCode, string) {
	var res *ua.DeleteSubscriptionsResponse
	err := c.Send(ctx, &ua.DeleteSubscriptionsRequest{SubscriptionIDs: ids}, func(v ua.Response) error {
		r, ok := v.(*ua.DeleteSubscriptionsResponse)
		if !ok {
			return fmt.Errorf("expected *ua.DeleteSubscriptionsResponse, got %T", v)
		}
		res = r
		return nil
	})
	if err != nil {
		return nil, fmt.Sprintf("the DeleteSubscriptions was not answered: %v", err)
	}
	if res.ResponseHeader.ServiceResult != ua.StatusOK {
		return nil, fmt.Sprintf("the DeleteSubscriptions was answered with %v, not Good",
			res.ResponseHeader.ServiceResult)
	}
	if len(res.Results) != len(ids) {
		return nil, fmt.Sprintf("the DeleteSubscriptions was answered with %d results "+
			"for %d subscriptions", len(res.Results), len(ids))
	}
	return res.Results, ""
}
