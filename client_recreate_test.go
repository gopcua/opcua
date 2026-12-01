package opcua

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

// recreateResponderWithDelay is recreateResponderWithCounts with a delay on
// the CreateSubscription answer, which holds open the window in which
// recreate_create writes the subscription's fields.
func recreateResponderWithDelay(newSubID uint32, delay time.Duration) func(ua.Request, func(ua.Response) error) error {
	respond := recreateResponderWithCounts(newSubID, 200, 1000, 10, ua.StatusOK)
	return func(req ua.Request, h func(ua.Response) error) error {
		if _, ok := req.(*ua.CreateSubscriptionRequest); ok {
			time.Sleep(delay)
		}
		return respond(req, h)
	}
}

// dataNotification is the NotificationMessage a Publish response carries:
// one data change whose value is its own sequence number, the shape
// notifySubscription hands to the application's callback.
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

// TestRecreateSubscriptionRacesNotifySubscription guards the defect
// measured once under -race on main 2b3714c: recreate_create wrote
// Subscription.SubscriptionID (subscription.go) while notifySubscription
// (client_sub.go) read it without holding subMux, so the two goroutines
// the reconnect produces -- the reconnect state machine that runs
// recreateSubscription, and the publish loop that runs notifySubscription
// once it has handled a Publish response -- reached the same field with
// nothing to order them. Both sides take subMux now; a change that drops
// it from the reader side again is what this test is here to catch.
//
// Run it with -race:
//
//	go test -race -run TestRecreateSubscriptionRacesNotifySubscription -count=3 -timeout 300s .
//
// What to look for: a "WARNING: DATA RACE" whose write is
// (*Subscription).recreate_create at subscription.go, on
// s.SubscriptionID, and whose previous read is (*Client).notifySubscription
// at client_sub.go, on sub.SubscriptionID. Writes to sub.lastSeq and
// sub.nextSeq from the same recreate may be reported too
// (sendRepublishRequests touches them as well); that is the same defect,
// not a second one.
//
// On today's main the plain scripted reconnect no longer reaches this pair:
// the publish loop is parked by the level-based pause of pull request #947
// (commit 79fa869, closing issue #895's lost pause) before the reconnect
// state machine starts, and #957 kept a resume during a failed publish from
// un-parking it, so no publish response is handled while
// recreateSubscription runs. The pair itself is unchanged on 55151a8, and
// it stays reachable through the public API: Subscribe calls
// resumeSubscriptions unconditionally, so an application that subscribes
// while a reconnect is mid-restore un-parks the publish loop beside the
// recreate.
//
// Without -race this test passes: a data race has no observable of its own
// here, which is why the race detector is the instrument. The assertions
// only check that the scenario ran, so a silent breakage of the recreate is
// still noticed.
func TestRecreateSubscriptionRacesNotifySubscription(t *testing.T) {
	c, err := NewClient("opc.tcp://example.com:4840")
	require.NoError(t, err)

	// The CreateSubscription answer is held open briefly so the write to
	// SubscriptionID lands inside a window the reader below is driven
	// through. The race is reported whatever the wall-clock overlap turns
	// out to be: the read and the write share no lock, so they are
	// unordered in the happens-before sense whenever both goroutines reach
	// them.
	stub := &stubClient{send: recreateResponderWithDelay(4711, 50*time.Millisecond)}
	sub := newTestSubscription(t, c, stub, 1)
	sub.Notifs = make(chan *PublishNotificationData, 4096)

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
	// until the recreate has finished. The channel is drained by the buffer
	// alone -- the loop is bounded by the recreate's own completion -- so
	// nothing here can block or run unbounded.
	deadline := time.After(10 * time.Second)
	for {
		c.notifySubscription(ctx, sub, dataNotification(2))
		select {
		case <-done:
			// The recreate succeeded: the replacement is registered under
			// the id the scripted answer assigned it.
			require.Equal(t, []uint32{4711}, c.SubscriptionIDs())
			return
		case <-time.After(500 * time.Microsecond):
		case <-deadline:
			t.Fatal("the recreate never finished, so the reader was driven against nothing")
		}
	}
}
