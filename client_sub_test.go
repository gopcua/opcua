package opcua

import (
	"context"
	"expvar"
	"io"
	"log"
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
	// Like uasc, a request whose context is done is not sent.
	if err := ctx.Err(); err != nil {
		return err
	}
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
// CreateMonitoredItems requests which recreateSubscription sends, leaving the
// subscription's revised counts at the zero values. newSubID is the
// subscription id the server assigns to the recreated subscription and
// itemStatus is the operation level status code returned for every monitored
// item.
func recreateResponder(newSubID uint32, itemStatus ua.StatusCode) func(ua.Request, func(ua.Response) error) error {
	return recreateResponderWithCounts(newSubID, 0, 0, 0, itemStatus)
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

// TestSubscriptionMonitorRejectsShortResults guards CreateMonitoredItems
// against a server that returns fewer results than the request had items.
// OPC 10000-4 5.13.2.2 sizes and orders the results like the request's
// itemsToCreate, so a shorter answer is malformed and has to come back as an
// error rather than as a panic on the caller's goroutine.
func TestSubscriptionMonitorRejectsShortResults(t *testing.T) {
	items := []*ua.MonitoredItemCreateRequest{
		NewMonitoredItemCreateRequestWithDefaults(ua.NewNumericNodeID(0, 2258), ua.AttributeIDValue, 1),
		NewMonitoredItemCreateRequestWithDefaults(ua.NewNumericNodeID(0, 2259), ua.AttributeIDValue, 2),
	}

	emptyResults := func(req ua.Request, h func(ua.Response) error) error {
		return h(&ua.CreateMonitoredItemsResponse{
			ResponseHeader: &ua.ResponseHeader{},
		})
	}
	shortResults := func(req ua.Request, h func(ua.Response) error) error {
		if del, ok := req.(*ua.DeleteMonitoredItemsRequest); ok {
			return h(&ua.DeleteMonitoredItemsResponse{
				ResponseHeader: &ua.ResponseHeader{},
				Results:        make([]ua.StatusCode, len(del.MonitoredItemIDs)),
			})
		}
		return h(&ua.CreateMonitoredItemsResponse{
			ResponseHeader: &ua.ResponseHeader{},
			Results: []*ua.MonitoredItemCreateResult{{
				StatusCode:      ua.StatusOK,
				MonitoredItemID: 1,
			}},
		})
	}

	t.Run("empty", func(t *testing.T) {
		sub := &Subscription{SubscriptionID: 1, c: &stubClient{send: emptyResults}, items: map[uint32]*monitoredItem{}}
		_, err := sub.Monitor(context.Background(), ua.TimestampsToReturnBoth, items...)
		require.Equal(t, ua.StatusBadUnknownResponse, err)
	})

	t.Run("shorter than the items", func(t *testing.T) {
		sub := &Subscription{SubscriptionID: 1, c: &stubClient{send: shortResults}, items: map[uint32]*monitoredItem{}}
		_, err := sub.Monitor(context.Background(), ua.TimestampsToReturnBoth, items...)
		require.ErrorIs(t, err, ua.StatusBadUnknownResponse)
	})
}

// TestSubscriptionModifyMonitoredItemsRejectsWrongResults guards
// ModifyMonitoredItems against a server that returns a different number of
// results than the request had items. OPC 10000-4 5.13.4.2 sizes and orders
// the results like the request's itemsToModify, so a mismatched answer is
// malformed and has to come back as an error rather than as a panic on the
// caller's goroutine.
func TestSubscriptionModifyMonitoredItemsRejectsWrongResults(t *testing.T) {
	item := &ua.MonitoredItemModifyRequest{
		MonitoredItemID: 1,
		RequestedParameters: &ua.MonitoringParameters{
			ClientHandle: 1,
		},
	}
	newSub := func(send func(ua.Request, func(ua.Response) error) error) *Subscription {
		return &Subscription{
			SubscriptionID: 1,
			c:              &stubClient{send: send},
			items: map[uint32]*monitoredItem{
				1: {
					req: NewMonitoredItemCreateRequestWithDefaults(ua.NewNumericNodeID(0, 2258), ua.AttributeIDValue, 1),
					res: &ua.MonitoredItemCreateResult{MonitoredItemID: 1},
					ts:  ua.TimestampsToReturnBoth,
				},
			},
		}
	}

	t.Run("empty", func(t *testing.T) {
		sub := newSub(func(req ua.Request, h func(ua.Response) error) error {
			return h(&ua.ModifyMonitoredItemsResponse{
				ResponseHeader: &ua.ResponseHeader{},
			})
		})
		_, err := sub.ModifyMonitoredItems(context.Background(), ua.TimestampsToReturnBoth, item)
		require.Equal(t, ua.StatusBadUnknownResponse, err)
	})

	t.Run("longer than the items", func(t *testing.T) {
		sub := newSub(func(req ua.Request, h func(ua.Response) error) error {
			return h(&ua.ModifyMonitoredItemsResponse{
				ResponseHeader: &ua.ResponseHeader{},
				Results: []*ua.MonitoredItemModifyResult{
					{StatusCode: ua.StatusOK},
					{StatusCode: ua.StatusOK},
				},
			})
		})
		_, err := sub.ModifyMonitoredItems(context.Background(), ua.TimestampsToReturnBoth, item)
		require.Equal(t, ua.StatusBadUnknownResponse, err)
	})
}

// TestSplitTransferredSubscriptions checks the reconnect state machine's
// transfer handling against answers that carry the wrong number of results.
// OPC 10000-4 5.14.3.2 sizes and orders TransferSubscriptions' results like
// the request's subscriptionIds, so a mismatched answer is malformed: every
// subscription goes back to recreate rather than being indexed by a result
// position.
func TestSplitTransferredSubscriptions(t *testing.T) {
	// the reconnect state machine logs with the client's "client: monitor: "
	// logger; the tests only need any logger to hand to it.
	dlog := log.New(io.Discard, "", 0)

	granted := func(n int) []*ua.TransferResult {
		results := make([]*ua.TransferResult, n)
		for i := range results {
			results[i] = &ua.TransferResult{
				StatusCode:               ua.StatusOK,
				AvailableSequenceNumbers: []uint32{uint32(i + 1)},
			}
		}
		return results
	}

	t.Run("granted", func(t *testing.T) {
		transferred, recreate, seqs := splitTransferredSubscriptions(dlog, []uint32{42, 43}, granted(2))
		require.Equal(t, []uint32{42, 43}, transferred)
		require.Empty(t, recreate)
		require.Equal(t, map[uint32][]uint32{42: {1}, 43: {2}}, seqs)
	})

	t.Run("invalid id", func(t *testing.T) {
		transferred, recreate, seqs := splitTransferredSubscriptions(dlog, []uint32{42}, []*ua.TransferResult{
			{StatusCode: ua.StatusBadSubscriptionIDInvalid},
		})
		require.Empty(t, transferred)
		require.Equal(t, []uint32{42}, recreate)
		require.Empty(t, seqs)
	})

	t.Run("empty", func(t *testing.T) {
		transferred, recreate, seqs := splitTransferredSubscriptions(dlog, []uint32{42}, nil)
		require.Empty(t, transferred)
		require.Equal(t, []uint32{42}, recreate)
		require.Empty(t, seqs)
	})

	t.Run("longer than the ids", func(t *testing.T) {
		transferred, recreate, seqs := splitTransferredSubscriptions(dlog, []uint32{42}, granted(3))
		require.Empty(t, transferred)
		require.Equal(t, []uint32{42}, recreate)
		require.Empty(t, seqs)
	})
}

// TestSeqAlreadyDelivered checks the sequence number comparison behind the
// duplicate suppression in handleNotification_NeedsSubMuxLock. A notification
// at or behind the highest number the client has delivered is a repeat, and
// the numbers wrap from 2^32-1 back to 1 (Part 4, 5.14.1.1), so a comparison on
// the plain integers would call the first notification after the wrap a
// repeat and drop it.
func TestSeqAlreadyDelivered(t *testing.T) {
	tests := []struct {
		name    string
		lastSeq uint32
		seq     uint32
		want    bool
	}{
		{"nothing delivered yet", 0, 1, false},
		{"next number", 5, 6, false},
		{"repeat of the last number", 5, 5, true},
		{"repeat of an older number", 5, 3, true},
		{"gap ahead", 5, 9, false},
		{"first number after the wrap", 0xffffffff, 1, false},
		{"number after the wrap, several ahead", 0xffffffff, 4, false},
		{"repeat of the last number at the wrap", 0xffffffff, 0xffffffff, true},
		{"repeat of an older number at the wrap", 0xfffffffe, 0xfffffffc, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, seqAlreadyDelivered(tt.lastSeq, tt.seq))
		})
	}
}

// TestAdvanceSeqNeverMovesBackwards checks the watermark rule the republish
// walk applies to the number a Republish returned: a Publish still in
// flight when the publish loop paused may have delivered a number past the
// ones the walk fills in behind it, so the walk must not move the watermark
// back to a republished number below it -- a later re-send of the higher
// number would then pass the already-delivered check and be delivered
// twice.
func TestAdvanceSeqNeverMovesBackwards(t *testing.T) {
	tests := []struct {
		name        string
		lastSeq     uint32
		republished uint32
		wantLastSeq uint32
		wantNextSeq uint32
	}{
		{"republished number below the watermark", 7004, 7003, 7004, 7005},
		{"republished number far below the watermark", 7004, 7002, 7004, 7005},
		{"republished number equal to the watermark", 7004, 7004, 7004, 7005},
		{"republished number ahead moves the watermark", 7003, 7004, 7004, 7005},
		{"nothing delivered yet", 0, 1, 1, 2},
		{"republished number below the watermark at the wrap", 2, 0xffffffff, 2, 3},
		{"republished number ahead across the wrap", 0xfffffffe, 3, 3, 4},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sub := &Subscription{lastSeq: tt.lastSeq, nextSeq: tt.lastSeq + 1}
			sub.advanceSeq_NeedsSubMuxLock(tt.republished)
			require.Equal(t, tt.wantLastSeq, sub.lastSeq)
			require.Equal(t, tt.wantNextSeq, sub.nextSeq)
		})
	}
}

// republishResponder answers the Republish requests sendRepublishRequests
// sends with the given notifications, in order, and then reports that the
// retransmission queue holds nothing more. onAnswer, when set, runs before
// the first answer, the moment a Republish is on the wire. The responder
// replaces the client's republishFunc, the secure-channel exchange the walk
// runs, so a test drives the real walk without a server.
func republishResponder(t *testing.T, onAnswer func(), notifs ...*ua.NotificationMessage) func(context.Context, *ua.RepublishRequest) (*ua.RepublishResponse, error) {
	return func(_ context.Context, req *ua.RepublishRequest) (*ua.RepublishResponse, error) {
		if len(notifs) == 0 {
			return nil, ua.StatusBadMessageNotAvailable
		}
		require.Equal(t, notifs[0].SequenceNumber, req.RetransmitSequenceNumber,
			"Republish was answered with a number other than the one it asked for")
		if onAnswer != nil {
			onAnswer()
			onAnswer = nil
		}
		res := &ua.RepublishResponse{
			ResponseHeader:      &ua.ResponseHeader{},
			NotificationMessage: notifs[0],
		}
		notifs = notifs[1:]
		return res, nil
	}
}

// TestRepublishSkipsAlreadyDeliveredNotification guards the republish walk
// against the duplicate delivery this PR fixed on the publish path (see
// handleNotification_NeedsSubMuxLock): a Publish still in flight when the
// publish loop paused may deliver a number the walk restores behind it, so
// the Republish that returns it must not deliver it a second time. A number
// the client has not delivered yet must still be delivered.
func TestRepublishSkipsAlreadyDeliveredNotification(t *testing.T) {
	t.Run("republished number already delivered", func(t *testing.T) {
		c, err := NewClient("opc.tcp://example.com:4840")
		require.NoError(t, err)

		stub := &stubClient{send: recreateResponder(4711, ua.StatusOK)}
		sub := newTestSubscription(t, c, stub, 1)
		notifs := make(chan *PublishNotificationData, 16)
		sub.Notifs = notifs

		// The walk picks up behind the number last delivered, 41.
		c.subMux.Lock()
		sub.lastSeq, sub.nextSeq = 41, 42
		c.subMux.Unlock()

		// While the Republish for 42 is on the wire, the Publish that was
		// still in flight when the publish loop paused lands and delivers
		// 42 -- and with it everything behind it, per Part 4, 5.14.1.1.
		inFlightPublishLands := func() {
			c.subMux.Lock()
			defer c.subMux.Unlock()
			sub.lastSeq, sub.nextSeq = 42, 43
		}

		c.republishFunc = republishResponder(t, inFlightPublishLands, dataNotification(42))
		require.NoError(t, c.sendRepublishRequests(context.Background(), sub, []uint32{42}))

		select {
		case <-notifs:
			t.Fatal("the republished notification was delivered a second time")
		default:
		}

		// The walk did not move the watermark back to the number it skipped.
		c.subMux.RLock()
		defer c.subMux.RUnlock()
		require.Equal(t, uint32(42), sub.lastSeq)
		require.Equal(t, uint32(43), sub.nextSeq)
	})

	t.Run("republished number not delivered yet", func(t *testing.T) {
		c, err := NewClient("opc.tcp://example.com:4840")
		require.NoError(t, err)

		stub := &stubClient{send: recreateResponder(4711, ua.StatusOK)}
		sub := newTestSubscription(t, c, stub, 1)
		notifs := make(chan *PublishNotificationData, 16)
		sub.Notifs = notifs

		c.subMux.Lock()
		sub.lastSeq, sub.nextSeq = 40, 41
		c.subMux.Unlock()

		c.republishFunc = republishResponder(t, nil, dataNotification(41))
		require.NoError(t, c.sendRepublishRequests(context.Background(), sub, []uint32{41}))

		select {
		case <-notifs:
		default:
			t.Fatal("republished notification 41 was not delivered")
		}

		c.subMux.RLock()
		defer c.subMux.RUnlock()
		require.Equal(t, uint32(41), sub.lastSeq)
		require.Equal(t, uint32(42), sub.nextSeq)
	})
}
