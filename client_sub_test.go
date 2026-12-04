package opcua

import (
	"context"
	"expvar"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/gopcua/opcua/stats"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

// stubClient is a ClientInterface which answers the requests a subscription
// sends while it is being recreated. It lets the reconnect logic be tested
// without a server.
type stubClient struct {
	mu       sync.Mutex
	send     func(req ua.Request, h func(ua.Response) error) error
	requests []ua.Request
}

var _ ClientInterface = (*stubClient)(nil)

func (c *stubClient) Send(ctx context.Context, req ua.Request, h func(ua.Response) error) error {
	c.mu.Lock()
	c.requests = append(c.requests, req)
	c.mu.Unlock()
	return c.send(req, h)
}

func (c *stubClient) sentRequests() []ua.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]ua.Request{}, c.requests...)
}

func (c *stubClient) Browse(context.Context, *ua.BrowseRequest) (*ua.BrowseResponse, error) {
	return nil, ua.StatusBadNotImplemented
}

func (c *stubClient) BrowseNext(context.Context, *ua.BrowseNextRequest) (*ua.BrowseNextResponse, error) {
	return nil, ua.StatusBadNotImplemented
}

func (c *stubClient) Read(context.Context, *ua.ReadRequest) (*ua.ReadResponse, error) {
	return nil, ua.StatusBadNotImplemented
}

func (c *stubClient) Node(id *ua.NodeID) *Node { return NewNode(id, c) }
func (c *stubClient) NodeFromExpandedNodeID(id *ua.ExpandedNodeID) *Node {
	return NewNode(&ua.NodeID{}, c)
}
func (c *stubClient) ForgetSubscription(context.Context, uint32) {}
func (c *stubClient) RequestTimeout() time.Duration              { return time.Second }

// recreateResponder answers the DeleteSubscriptions, CreateSubscription and
// CreateMonitoredItems requests which recreateSubscription sends. newSubID is
// the subscription id the server assigns to the recreated subscription and
// itemStatus is the operation level status code returned for every monitored
// item.
func recreateResponder(newSubID uint32, itemStatus ua.StatusCode) func(ua.Request, func(ua.Response) error) error {
	return func(req ua.Request, h func(ua.Response) error) error {
		switch req := req.(type) {
		case *ua.DeleteSubscriptionsRequest:
			return h(&ua.DeleteSubscriptionsResponse{
				ResponseHeader: &ua.ResponseHeader{},
				Results:        []ua.StatusCode{ua.StatusOK},
			})

		case *ua.CreateSubscriptionRequest:
			return h(&ua.CreateSubscriptionResponse{
				ResponseHeader: &ua.ResponseHeader{},
				SubscriptionID: newSubID,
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

// rejectingRecreateResponder answers DeleteSubscriptions and then rejects
// CreateSubscription with a service level status, so the recreate fails before
// the replacement subscription exists. A monitored item the server rejects is
// not enough to fail a recreate, see recreate_monitoredItems.
func rejectingRecreateResponder(status ua.StatusCode) func(ua.Request, func(ua.Response) error) error {
	return func(req ua.Request, h func(ua.Response) error) error {
		switch req.(type) {
		case *ua.DeleteSubscriptionsRequest:
			return h(&ua.DeleteSubscriptionsResponse{
				ResponseHeader: &ua.ResponseHeader{},
				Results:        []ua.StatusCode{ua.StatusOK},
			})

		case *ua.CreateSubscriptionRequest:
			return h(&ua.CreateSubscriptionResponse{
				ResponseHeader: &ua.ResponseHeader{ServiceResult: status},
			})

		default:
			return ua.StatusBadServiceUnsupported
		}
	}
}

// newTestSubscription registers a subscription with one monitored item on c.
func newTestSubscription(t *testing.T, c *Client, stub *stubClient, id uint32) *Subscription {
	t.Helper()

	sub := &Subscription{
		SubscriptionID: id,
		params: &SubscriptionParameters{
			Interval:          DefaultSubscriptionInterval,
			LifetimeCount:     DefaultSubscriptionLifetimeCount,
			MaxKeepAliveCount: DefaultSubscriptionMaxKeepAliveCount,
		},
		items: map[uint32]*monitoredItem{
			1: {
				req: NewMonitoredItemCreateRequestWithDefaults(ua.NewNumericNodeID(0, 2258), ua.AttributeIDValue, 1),
				res: &ua.MonitoredItemCreateResult{MonitoredItemID: 1},
				ts:  ua.TimestampsToReturnBoth,
			},
		},
		c: stub,
	}

	c.subMux.Lock()
	defer c.subMux.Unlock()
	require.NoError(t, c.registerSubscription_NeedsSubMuxLock(sub))
	return sub
}

// TestRepublishOrRecreateSubscriptions covers the restoreSubscriptions step of
// the reconnect state machine.
//
// The regression it guards against is #876: when a subscription could not be
// recreated the step used to return control to the reconnect loop with the
// action cleared, which marked the client Connected while the subscription was
// gone and the publish loop was dead.
func TestRepublishOrRecreateSubscriptions(t *testing.T) {
	// republish always fails here since the test client has neither a session
	// nor a secure channel, so a subscription handed to it is recreated
	// instead. See sendRepublishRequests.
	t.Run("nothing to restore", func(t *testing.T) {
		c, err := NewClient("opc.tcp://example.com:4840")
		require.NoError(t, err)

		action, activeSubs := c.republishOrRecreateSubscriptions(context.Background(), nil, nil, nil)
		require.Equal(t, none, action)
		require.Equal(t, 0, activeSubs)
	})

	t.Run("recreate succeeds", func(t *testing.T) {
		c, err := NewClient("opc.tcp://example.com:4840")
		require.NoError(t, err)

		stub := &stubClient{send: recreateResponder(4711, ua.StatusOK)}
		newTestSubscription(t, c, stub, 1)

		action, activeSubs := c.republishOrRecreateSubscriptions(context.Background(), nil, []uint32{1}, nil)
		require.Equal(t, none, action)
		require.Equal(t, 1, activeSubs)
		require.Equal(t, []uint32{4711}, c.SubscriptionIDs())
	})

	// This is the #876 case: the subscription cannot be brought back, here
	// because the server refuses to create it. The step has to hand
	// recreateSession back to the reconnect loop instead of none, otherwise
	// the loop marks the client Connected with no live subscription and never
	// tries again.
	t.Run("recreate fails", func(t *testing.T) {
		c, err := NewClient("opc.tcp://example.com:4840")
		require.NoError(t, err)

		stub := &stubClient{send: rejectingRecreateResponder(ua.StatusBadTooManySubscriptions)}
		newTestSubscription(t, c, stub, 6647)

		action, activeSubs := c.republishOrRecreateSubscriptions(context.Background(), nil, []uint32{6647}, nil)
		require.Equal(t, recreateSession, action)
		require.Equal(t, 0, activeSubs)
	})

	// One subscription restores fine and one does not. The failure has to win,
	// otherwise the healthy subscription hides the broken one and the client
	// comes up Connected with a subscription that no longer exists.
	t.Run("one of two recreates fails", func(t *testing.T) {
		c, err := NewClient("opc.tcp://example.com:4840")
		require.NoError(t, err)

		good := &stubClient{send: recreateResponder(4711, ua.StatusOK)}
		bad := &stubClient{send: rejectingRecreateResponder(ua.StatusBadTooManySubscriptions)}
		newTestSubscription(t, c, good, 1)
		newTestSubscription(t, c, bad, 2)

		action, activeSubs := c.republishOrRecreateSubscriptions(context.Background(), nil, []uint32{1, 2}, nil)
		require.Equal(t, recreateSession, action)
		require.Equal(t, 1, activeSubs)
	})

	// A subscription which the server transferred but could not republish is
	// recreated. If that recreate fails as well the step must still ask for a
	// new session.
	t.Run("republish falls back to recreate", func(t *testing.T) {
		c, err := NewClient("opc.tcp://example.com:4840")
		require.NoError(t, err)

		stub := &stubClient{send: rejectingRecreateResponder(ua.StatusBadTooManySubscriptions)}
		newTestSubscription(t, c, stub, 3)

		action, _ := c.republishOrRecreateSubscriptions(context.Background(), []uint32{3}, nil, map[uint32][]uint32{3: {1}})
		require.Equal(t, recreateSession, action)

		// the subscription was recreated after the republish failed
		var sawCreate bool
		for _, req := range stub.sentRequests() {
			if _, ok := req.(*ua.CreateSubscriptionRequest); ok {
				sawCreate = true
			}
		}
		require.True(t, sawCreate, "subscription was not recreated after republish failed")
	})

	// The retry the failure above asks for is only useful if the subscription
	// is still there to retry. recreateSubscription used to forget it before
	// creating the replacement, so a rejected create dropped it for good and
	// the next round had nothing to transfer.
	t.Run("failed create keeps the subscription registered", func(t *testing.T) {
		c, err := NewClient("opc.tcp://example.com:4840")
		require.NoError(t, err)

		stub := &stubClient{send: rejectingRecreateResponder(ua.StatusBadTooManySubscriptions)}
		newTestSubscription(t, c, stub, 6647)

		action, _ := c.republishOrRecreateSubscriptions(context.Background(), nil, []uint32{6647}, nil)
		require.Equal(t, recreateSession, action)
		require.Equal(t, []uint32{6647}, c.SubscriptionIDs())
	})
}

// errorCount reads the current value of the named counter in the global
// stats.Error() expvar map, treating a missing counter as zero.
func errorCount(key string) int64 {
	v := stats.Error().Get(key)
	if v == nil {
		return 0
	}
	iv, ok := v.(*expvar.Int)
	if !ok {
		return 0
	}
	return iv.Value()
}

// TestMonitorSubscriptionsSurvivesPauseResumeRace guards against
// https://github.com/gopcua/opcua/issues/895: pausech/resumech used to be two
// buffered channels read by the same select in monitorSubscriptions. When a
// pause and a resume were both pending -- e.g. Subscription.Cancel() followed
// by Client.Subscribe() -- Go's select picked one at random; if the resume was
// picked first it was discarded and the loop then parked on the pause forever.
//
// The level-based publishPaused plus a best-effort wake-up removes the race.
// This test hammers pauseSubscriptions/resumeSubscriptions concurrently and
// checks that a final resume always gets the loop running again.
func TestMonitorSubscriptionsSurvivesPauseResumeRace(t *testing.T) {
	c, err := NewClient("opc.tcp://example.com:4840")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.monitorSubscriptions(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	// c has no real connection, so a running loop reacts to being resumed by
	// attempting exactly one PublishRequest, which fails immediately with
	// StatusBadServerNotConnected (see sendWithTimeout) and re-pauses on its
	// own. Counting this error proves the loop actually woke up and executed
	// the publish path, rather than remaining parked forever.
	const key = "ua.StatusBadServerNotConnected"
	baseline := errorCount(key)

	for i := 0; i < 200; i++ {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); c.pauseSubscriptions(ctx) }()
		go func() { defer wg.Done(); c.resumeSubscriptions(ctx) }()
		wg.Wait()

		// Whatever order the two racing calls above landed in, make the
		// desired end state explicit and unambiguous: the loop must run.
		c.resumeSubscriptions(ctx)

		require.Eventually(t, func() bool {
			return errorCount(key) > baseline
		}, time.Second, time.Millisecond, "iteration %d: publish loop appears stuck after a pause/resume race", i)
		baseline = errorCount(key)
	}
}

// TestPauseAfterPublishErrorDoesNotOverrideResume checks that the self-pause
// after a failed publish does not undo a resume that landed while the publish
// was in flight. It calls pauseAfterPublishError directly with the counter
// value the loop reads before publishing, so the order is fixed.
func TestPauseAfterPublishErrorDoesNotOverrideResume(t *testing.T) {
	newPausedClient := func(t *testing.T) *Client {
		c, err := NewClient("opc.tcp://example.com:4840")
		require.NoError(t, err)
		require.True(t, c.publishPaused.Load())
		return c
	}

	t.Run("resume in the window keeps the loop running", func(t *testing.T) {
		c := newPausedClient(t)
		ctx := context.Background()

		// The loop reads the counter and publishes; a resume lands before
		// the publish fails.
		resumeGen := c.publishResumeGen.Load()
		c.resumeSubscriptions(ctx)
		c.pauseAfterPublishError(resumeGen)

		// The resume came last, so the loop keeps running.
		require.False(t, c.publishPaused.Load(),
			"self-pause overwrote a resume that landed in the window")
	})

	t.Run("resume then pause in the window keeps the loop paused", func(t *testing.T) {
		c := newPausedClient(t)
		ctx := context.Background()

		resumeGen := c.publishResumeGen.Load()
		c.resumeSubscriptions(ctx)
		c.pauseSubscriptions(ctx)
		c.pauseAfterPublishError(resumeGen)

		// The pause came last, so the loop stays paused.
		require.True(t, c.publishPaused.Load(),
			"self-pause overwrote a pause that landed in the window")
	})

	t.Run("nothing in the window parks the loop", func(t *testing.T) {
		c := newPausedClient(t)
		ctx := context.Background()

		// NewClient returns a paused client. Without this resume the
		// subtest would pass even if pauseAfterPublishError did nothing.
		c.resumeSubscriptions(ctx)
		require.False(t, c.publishPaused.Load())

		resumeGen := c.publishResumeGen.Load()
		c.pauseAfterPublishError(resumeGen)

		require.True(t, c.publishPaused.Load(),
			"self-pause must park the loop when no resume raced it")
	})
}

// TestMonitorSubscriptionsSnapshotsStateBeforePublish checks that the loop
// reads the resume counter before the publish, not after. Read after, the
// counter already includes a resume made while the publish was in flight, so
// the loop parks over that resume. The test replaces publishFunc with a
// publish it holds open until a resume has landed, then fails.
func TestMonitorSubscriptionsSnapshotsStateBeforePublish(t *testing.T) {
	c, err := NewClient("opc.tcp://example.com:4840")
	require.NoError(t, err)

	started := make(chan struct{}, 2)
	proceed := make(chan struct{})
	c.publishFunc = func(ctx context.Context) error {
		started <- struct{}{}
		select {
		case <-proceed:
		case <-ctx.Done():
			return ctx.Err()
		}
		return io.EOF
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.monitorSubscriptions(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	// Let the loop enter the first publish.
	c.resumeSubscriptions(ctx)
	<-started

	// A resume lands while that publish is in flight, then the publish fails.
	c.resumeSubscriptions(ctx)
	proceed <- struct{}{}

	// The loop must publish again instead of staying paused. It then
	// blocks inside that publish, so the check of publishPaused below
	// cannot race it.
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("publish loop parked after a resume landed during a failed publish")
	}
	require.False(t, c.publishPaused.Load(),
		"self-pause overwrote a resume that landed during the publish")
}

// TestPublishRetriesServiceFault checks that a Publish the server answers
// with a ServiceFault that leaves the channel and the session usable does not
// park the publish loop. uasc hands such a fault only to the request, not to
// the reconnect monitor, so nothing would resume a parked loop: the client
// would stay Connected while its subscriptions go silent. A channel-level
// fault still pauses the loop, since the reconnect resumes it.
func TestPublishRetriesServiceFault(t *testing.T) {
	c, err := NewClient("opc.tcp://example.com:4840")
	require.NoError(t, err)
	c.publishFaultBackoffMin = time.Millisecond
	c.publishFaultBackoffMax = 4 * time.Millisecond
	drainWake(c)

	var fault error = ua.StatusBadResourceUnavailable
	c.sendPublishFunc = func(ctx context.Context) (*ua.PublishResponse, error) {
		return nil, fault
	}

	ctx := context.Background()
	for _, want := range []time.Duration{time.Millisecond, 2 * time.Millisecond, 4 * time.Millisecond, 4 * time.Millisecond} {
		require.NoError(t, c.publish(ctx), "a service fault must not pause the loop")
		require.Equal(t, want, c.publishFaultBackoff, "the backoff doubles up to its cap")
	}

	fault = ua.StatusBadSessionIDInvalid
	require.ErrorIs(t, c.publish(ctx), ua.StatusBadSessionIDInvalid, "a lost session still pauses the loop")

	fault = ua.StatusBadSecureChannelIDInvalid
	require.ErrorIs(t, c.publish(ctx), ua.StatusBadSecureChannelIDInvalid, "a lost channel still pauses the loop")

	c.sendPublishFunc = func(ctx context.Context) (*ua.PublishResponse, error) {
		return &ua.PublishResponse{ResponseHeader: &ua.ResponseHeader{}}, nil
	}
	require.NoError(t, c.publish(ctx))
	require.Zero(t, c.publishFaultBackoff, "a good Publish resets the backoff")
}

// A reconnect resumes the publish loop through wake; a Publish waiting out a
// fault backoff must not hold the restored session's notifications back.
func TestPublishFaultBackoffEndsOnWake(t *testing.T) {
	c, err := NewClient("opc.tcp://example.com:4840")
	require.NoError(t, err)
	c.publishFaultBackoffMin = time.Hour
	c.publishFaultBackoffMax = time.Hour
	drainWake(c)
	c.sendPublishFunc = func(ctx context.Context) (*ua.PublishResponse, error) {
		return nil, ua.StatusBadResourceUnavailable
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.publish(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	c.resumeSubscriptions(context.Background())

	select {
	case err := <-done:
		done <- err
		require.NoError(t, err)
		require.Zero(t, c.publishFaultBackoff, "a wake starts the backoff over")
	case <-time.After(5 * time.Second):
		t.Fatal("publish kept waiting out its backoff after a wake")
	}
}

// drainWake drops the wake-up NewClient leaves queued, which the publish loop
// would consume on its first pass.
func drainWake(c *Client) {
	select {
	case <-c.wakech:
	default:
	}
}
