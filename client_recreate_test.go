package opcua

// Tests for the interaction between the recreate path a reconnect takes
// (client_sub.go recreateSubscription, which registers the replacement and
// restores its monitored items) and the publish loop's notification path
// (client_sub.go notifySubscription). The stub client in client_sub_test.go
// answers the requests that path sends, so the tests drive the real recreate
// code without a server.

import (
	"context"
	"testing"
	"time"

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

// blockingRecreateResponder answers the DeleteSubscriptions, CreateSubscription
// and CreateMonitoredItems requests recreateSubscription sends, assigning the
// replacement subscription the revised counts a real server sends back. On the
// CreateSubscription request it closes parked and holds the answer back until
// release is closed, which parks the recreate right before recreate_create
// writes the subscription's fields and hands the test the moment that write
// happens.
func blockingRecreateResponder(newSubID uint32, parked, release chan struct{}) func(ua.Request, func(ua.Response) error) error {
	return func(req ua.Request, h func(ua.Response) error) error {
		switch req := req.(type) {
		case *ua.DeleteSubscriptionsRequest:
			return h(&ua.DeleteSubscriptionsResponse{
				ResponseHeader: &ua.ResponseHeader{},
				Results:        []ua.StatusCode{ua.StatusOK},
			})

		case *ua.CreateSubscriptionRequest:
			close(parked)
			<-release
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

// dataNotification is the NotificationMessage (OPC 10000-4 §7.25) a Publish
// response carries: one data change whose value is its own sequence number,
// the shape notifySubscription hands to the application's callback.
func dataNotification(seq uint32) *ua.NotificationMessage {
	return &ua.NotificationMessage{
		SequenceNumber: seq,
		PublishTime:    time.Now(),
		NotificationData: []*ua.ExtensionObject{
			ua.NewExtensionObject(&ua.DataChangeNotification{
				MonitoredItems: []*ua.MonitoredItemNotification{{
					ClientHandle: 1,
					Value:        &ua.DataValue{EncodingMask: ua.DataValueValue, Value: ua.MustVariant(int32(seq))},
				}},
				DiagnosticInfos: []*ua.DiagnosticInfo{},
			}),
		},
	}
}

// TestRecreateSubscriptionRacesNotifySubscription guards the subscription id
// a notification is reported with. The subscriptionId of a Publish response
// identifies the subscription the notification belongs to (OPC 10000-4
// §5.14.5 Publish), and a reconnect recreates a subscription -- replacing
// that id under subMux -- while the publish loop may be reporting a
// notification, so notifySubscription has to read it under the same lock.
// The test drives both paths against one subscription at once and fails
// under -race if the read side stops taking the lock.
//
// Run it with -race:
//
//	go test -race -run TestRecreateSubscriptionRacesNotifySubscription -count=20 -timeout 300s .
//
// A report is a "WARNING: DATA RACE" pairing the write at
// (*Subscription).recreate_create (subscription.go, on s.SubscriptionID)
// with the read at (*Client).notifySubscription (client_sub.go, on
// sub.SubscriptionID). Writes to sub.lastSeq and sub.nextSeq from the same
// recreate may be reported too (sendRepublishRequests touches them as well);
// that is the same defect, not a second one.
func TestRecreateSubscriptionRacesNotifySubscription(t *testing.T) {
	c, err := NewClient("opc.tcp://example.com:4840")
	require.NoError(t, err)

	// The responder parks the CreateSubscription answer on release, so the
	// test controls when the SubscriptionID write happens, and the reader
	// below runs across the whole window: a read that takes no lock is
	// unordered against that write, so the race detector reports the pair on
	// every run, whatever the wall-clock overlap turns out to be.
	parked := make(chan struct{})
	release := make(chan struct{})
	stub := &stubClient{send: blockingRecreateResponder(4711, parked, release)}
	sub := newTestSubscription(t, c, stub, 1)
	notifs := make(chan *PublishNotificationData, 16)
	sub.Notifs = notifs

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Goroutine A is the reconnect state machine: the restoreSubscriptions
	// step, which on this client republishes nothing (it has no session, so
	// the republish fails at once) and recreates the subscription, which is
	// the write the race is about.
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.republishOrRecreateSubscriptions(ctx, nil, []uint32{1}, nil)
	}()

	// Goroutine B is the publish loop's reader: notifySubscription, driven
	// from before the recreate parks until it has finished. Each round
	// drains the notification it produced so the channel cannot fill up
	// and block the loop.
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			select {
			case <-done:
				return
			default:
			}
			c.notifySubscription(ctx, sub, dataNotification(2))
			select {
			case <-notifs:
			default:
			}
		}
	}()

	// Park the recreate right before the SubscriptionID write, then release
	// it: the write lands while the reader is in flight.
	<-parked
	close(release)

	<-done
	<-readDone

	// The recreate succeeded: the replacement is registered under the id
	// the scripted answer assigned it.
	require.Equal(t, []uint32{4711}, c.SubscriptionIDs())
}
