package opcua

// A regression test for a defect measured on main 2b3714c and re-measured
// on main 55151a8, on the path a reconnect takes when it recreates a
// subscription: client_sub.go recreateSubscription, which forgets the old
// subscription, registers the replacement and restores its monitored items.
// The stub client in client_sub_test.go answers the requests that path
// sends, so the test drives the real recreate code without a server.

import (
	"context"
	"testing"

	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uasc"
	"github.com/stretchr/testify/require"
)

// recreateResponderWithCounts answers the DeleteSubscriptions, CreateSubscription and
// CreateMonitoredItems requests recreateSubscription sends, assigning the
// replacement subscription the revised counts a real server sends back. It
// is recreateResponder in client_sub_test.go with those counts.
func recreateResponderWithCounts(newSubID uint32) func(ua.Request, func(ua.Response) error) error {
	return func(req ua.Request, h func(ua.Response) error) error {
		switch req := req.(type) {
		case *ua.DeleteSubscriptionsRequest:
			return h(&ua.DeleteSubscriptionsResponse{
				ResponseHeader: &ua.ResponseHeader{},
				Results:        []ua.StatusCode{ua.StatusOK},
			})

		case *ua.CreateSubscriptionRequest:
			return h(&ua.CreateSubscriptionResponse{
				ResponseHeader:            &ua.ResponseHeader{},
				SubscriptionID:            newSubID,
				RevisedPublishingInterval: 200, // ms
				RevisedLifetimeCount:      1000,
				RevisedMaxKeepAliveCount:  10,
			})

		case *ua.CreateMonitoredItemsRequest:
			res := &ua.CreateMonitoredItemsResponse{ResponseHeader: &ua.ResponseHeader{}}
			for i := range req.ItemsToCreate {
				res.Results = append(res.Results, &ua.MonitoredItemCreateResult{
					StatusCode:      ua.StatusOK,
					MonitoredItemID: uint32(i + 1),
				})
			}
			return h(res)

		default:
			return ua.StatusBadServiceUnsupported
		}
	}
}

// TestRecreatePublishTimeout shows the defect measured on main 2b3714c:
// after a reconnect recreates a subscription, the client's publish timeout
// is stuck at uasc.MaxTimeout instead of the subscription's own keep-alive
// interval. recreateSubscription forgets the old subscription and registers
// the replacement (client_sub.go); forgetSubscription recomputes the timeout
// at the moment c.subs is empty -- the only subscription was just deleted
// -- so the ceiling is what it computes, and registerSubscription recomputes
// nothing, unlike Subscribe. Every Publish the client then sends waits out
// the ceiling, ~1193 hours, instead of timing out when the subscription
// went quiet.
//
// OPC 10000-4 §5.14.1.1 has the client send Publish requests to keep
// notifications flowing, and §5.14.5 gives a subscription a keep-alive
// interval its server may publish nothing within; a Publish that cannot
// time out before then has no bound the specification gives it, so the
// timeout the client uses must track the smallest interval its
// subscriptions actually have.
func TestRecreatePublishTimeout(t *testing.T) {
	c, err := NewClient("opc.tcp://example.com:4840")
	require.NoError(t, err)

	stub := &stubClient{send: recreateResponderWithCounts(4711)}
	sub := newTestSubscription(t, c, stub, 1)

	// Subscribe recomputes the timeout when it registers a subscription
	// (client_sub.go: updatePublishTimeout_NeedsSubMuxLock after the map
	// write); newTestSubscription registers directly, so do the same update
	// here. Before the recreate the timeout is the subscription's own and
	// not the ceiling, which is what makes the recreate's effect on it a
	// defect and not a never-set value.
	c.subMux.Lock()
	c.updatePublishTimeout_NeedsSubMuxLock()
	c.subMux.Unlock()
	require.Equal(t, sub.publishTimeout(), c.publishTimeout())
	require.NotEqual(t, uasc.MaxTimeout, c.publishTimeout())

	// The restoreSubscriptions step of the reconnect state machine: the
	// republish fails at once on this client (no session), so the
	// subscription is recreated, which forgets and re-registers it exactly
	// the way a reconnect does.
	action, active := c.republishOrRecreateSubscriptions(context.Background(), nil, []uint32{1}, nil)
	require.Equal(t, none, action)
	require.Equal(t, 1, active)
	require.Equal(t, []uint32{4711}, c.SubscriptionIDs())

	require.Equal(t, sub.publishTimeout(), c.publishTimeout(),
		"the recreate left the publish timeout at %s instead of the subscription's own %s",
		c.publishTimeout(), sub.publishTimeout())
}
