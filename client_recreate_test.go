package opcua

import (
	"context"
	"testing"

	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uasc"
	"github.com/stretchr/testify/require"
)

// recreateResponderWithCounts answers the DeleteSubscriptions, CreateSubscription
// and CreateMonitoredItems requests recreateSubscription sends, assigning the
// replacement subscription the given revised counts a real server sends back.
// newSubID is the subscription id the server assigns to the recreated
// subscription and itemStatus is the operation level status code returned for
// every monitored item.
func recreateResponderWithCounts(newSubID uint32, revisedPublishingInterval float64, revisedLifetimeCount, revisedMaxKeepAliveCount uint32, itemStatus ua.StatusCode) func(ua.Request, func(ua.Response) error) error {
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
				RevisedPublishingInterval: revisedPublishingInterval,
				RevisedLifetimeCount:      revisedLifetimeCount,
				RevisedMaxKeepAliveCount:  revisedMaxKeepAliveCount,
			})

		case *ua.CreateMonitoredItemsRequest:
			res := &ua.CreateMonitoredItemsResponse{ResponseHeader: &ua.ResponseHeader{}}
			for i := range req.ItemsToCreate {
				res.Results = append(res.Results, &ua.MonitoredItemCreateResult{
					StatusCode:      itemStatus,
					MonitoredItemID: uint32(i + 1),
				})
			}
			return h(res)

		default:
			return ua.StatusBadServiceUnsupported
		}
	}
}

// TestRecreatePublishTimeout is the regression test for a defect: after a
// reconnect recreated a subscription, the client's publish timeout was
// stuck at uasc.MaxTimeout instead of the subscription's own keep-alive
// interval. recreateSubscription forgets the old subscription, registers
// the replacement and restores its monitored items;
// forgetSubscription_NeedsSubMuxLock recomputes the timeout at the moment
// c.subs is empty -- the only subscription was just deleted -- so the
// ceiling is what it computes, and registerSubscription_NeedsSubMuxLock
// used to recompute nothing, unlike Subscribe, which runs
// updatePublishTimeout_NeedsSubMuxLock after the map write. Every Publish
// the client then sent waited out the ceiling, ~1193 hours, instead of
// timing out when the subscription went quiet.
//
// The first two assertions pin the registration itself:
// newTestSubscription registers through the same
// registerSubscription_NeedsSubMuxLock the recreate uses, so on code where
// it does not recompute, the timeout is the ceiling already here. The last
// assertion pins the recreate: the timeout must still be the subscription's
// own afterwards. The responder answers the requests the recreate path
// sends, so the test drives the real recreate code without a server.
//
// OPC 10000-4 §5.14.1.1 has the client send Publish requests to keep
// notifications flowing, §5.14.2 has CreateSubscription give a subscription
// its revised keep-alive counts, and §5.14.5 has the server answer a
// Publish with a keep-alive message when no notification is due within
// that interval; a Publish that cannot time out before then has no bound
// the specification gives it, so the timeout the client uses must track
// the smallest interval its subscriptions actually have.
func TestRecreatePublishTimeout(t *testing.T) {
	c, err := NewClient("opc.tcp://example.com:4840")
	require.NoError(t, err)

	stub := &stubClient{send: recreateResponderWithCounts(4711, 200, 1000, 10, ua.StatusOK)}
	sub := newTestSubscription(t, c, stub, 1)

	require.Equal(t, sub.publishTimeout(), c.publishTimeout())
	require.NotEqual(t, uasc.MaxTimeout, c.publishTimeout())

	// The restoreSubscriptions step of the reconnect state machine. The test
	// hands the subscription straight to the recreate list; a real reconnect
	// reaches that list only after the subscription's republish has failed,
	// which on this unconnected client happens at once (see
	// sendRepublishRequests). The recreate forgets and re-registers the
	// subscription exactly the way a reconnect does. The test does not route
	// the subscription through the republish list instead:
	// republishOrRecreateSubscriptions counts a failed republish as active
	// and counts the subscription again once it is recreated, so that route
	// would report 2 active and fail the assertion below.
	action, active := c.republishOrRecreateSubscriptions(context.Background(), nil, []uint32{1}, nil)
	require.Equal(t, none, action)
	require.Equal(t, 1, active)
	require.Equal(t, []uint32{4711}, c.SubscriptionIDs())

	require.Equal(t, sub.publishTimeout(), c.publishTimeout(),
		"the recreate left the publish timeout at %s instead of the subscription's own %s",
		c.publishTimeout(), sub.publishTimeout())
}
