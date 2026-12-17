package opcua

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// revisingClient answers the n-th CreateSubscription or ModifySubscription
// request (counting from 2) with subscription ID n and revises the
// subscription to revisedFor(n), so a read that mixes two responses shows up
// as values that fit no single n.
func revisingClient() *stubClient {
	var next atomic.Uint32
	next.Store(1)
	return &stubClient{send: func(req ua.Request, h func(ua.Response) error) error {
		n := next.Add(1)
		switch req.(type) {
		case *ua.CreateSubscriptionRequest:
			return h(&ua.CreateSubscriptionResponse{
				ResponseHeader: &ua.ResponseHeader{}, SubscriptionID: n,
				RevisedPublishingInterval: float64(n), RevisedLifetimeCount: 3 * n, RevisedMaxKeepAliveCount: 2 * n,
			})
		case *ua.ModifySubscriptionRequest:
			return h(&ua.ModifySubscriptionResponse{
				ResponseHeader:            &ua.ResponseHeader{},
				RevisedPublishingInterval: float64(n), RevisedLifetimeCount: 3 * n, RevisedMaxKeepAliveCount: 2 * n,
			})
		}
		return ua.StatusBadServiceUnsupported
	}}
}

// revisedFor returns the parameters revisingClient revises to in its n-th
// response.
func revisedFor(n uint32) RevisedSubscriptionParameters {
	return RevisedSubscriptionParameters{
		PublishingInterval: time.Duration(n) * time.Millisecond,
		LifetimeCount:      3 * n,
		MaxKeepAliveCount:  2 * n,
	}
}

// reviseConcurrently calls read in a loop while it recreates and modifies sub
// in turn, as automatic reconnect and a caller would, 1001 times, ending with
// a recreation. It returns how often read ran.
func reviseConcurrently(t *testing.T, sub *Subscription, read func()) uint64 {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done, started := make(chan struct{}), make(chan struct{})
	var reads atomic.Uint64
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			default:
				read()
				if reads.Add(1) == 1 {
					close(started)
				}
			}
		}
	}()
	defer func() { cancel(); <-done }()
	<-started
	for i := range 1001 {
		if i%2 == 0 {
			require.NoError(t, sub.recreate_create(ctx))
		} else {
			_, err := sub.ModifySubscription(ctx, SubscriptionParameters{})
			require.NoError(t, err)
		}
	}
	cancel()
	<-done
	return reads.Load()
}

func newRevisedSubscription(c *stubClient) *Subscription {
	return &Subscription{
		SubscriptionID: 1,
		params:         &SubscriptionParameters{Interval: DefaultSubscriptionInterval},
		items:          map[uint32]*monitoredItem{},
		c:              c,
	}
}

// TestSubscriptionPublishTimeoutDuringRecreate runs the publish loop's
// timeout calculation while the subscription is recreated and modified. Run
// it with -race: the revised values must be written and read under the
// subscription's lock.
func TestSubscriptionPublishTimeoutDuringRecreate(t *testing.T) {
	sub := newRevisedSubscription(revisingClient())
	reads := reviseConcurrently(t, sub, func() { sub.publishTimeout() })
	require.Positive(t, reads)
}

// TestSubscriptionRevisedParametersDuringRecreate reads the revised
// parameters while the subscription is recreated and modified. Each read must
// return the values of one server response, and the last read those of the
// last response.
func TestSubscriptionRevisedParametersDuringRecreate(t *testing.T) {
	sub := newRevisedSubscription(revisingClient())
	var torn atomic.Pointer[RevisedSubscriptionParameters]
	reads := reviseConcurrently(t, sub, func() {
		p := sub.RevisedParameters()
		if p != (RevisedSubscriptionParameters{}) && p != revisedFor(uint32(p.PublishingInterval/time.Millisecond)) {
			torn.CompareAndSwap(nil, &p)
		}
	})
	require.Positive(t, reads)
	require.Nil(t, torn.Load(), "a read mixed the values of two responses")
	require.Equal(t, revisedFor(1002), sub.RevisedParameters(), "after the last recreation")

	_, err := sub.ModifySubscription(context.Background(), SubscriptionParameters{})
	require.NoError(t, err)
	require.Equal(t, revisedFor(1003), sub.RevisedParameters(), "after ModifySubscription")
}

// Running tool: /Users/frank/sdk/go1.17.1/bin/go test -benchmem -run=^$ -bench ^BenchmarkUnmonitorItems$ github.com/gopcua/opcua

// goos: darwin
// goarch: arm64
// pkg: github.com/gopcua/opcua
// BenchmarkUnmonitorItems/slice-8         	51153620	        24.03 ns/op	      20 B/op	       0 allocs/op
// --- BENCH: BenchmarkUnmonitorItems/slice-8
//     subscription_test.go:29: src 1 dst 0
//     subscription_test.go:29: src 100 dst 50
//     subscription_test.go:29: src 10000 dst 5000
//     subscription_test.go:29: src 1000000 dst 500000
//     subscription_test.go:29: src 51153620 dst 25576810
// BenchmarkUnmonitorItems/slice_pre-alloc-8         	91635986	        22.77 ns/op	       8 B/op	       0 allocs/op
// --- BENCH: BenchmarkUnmonitorItems/slice_pre-alloc-8
//     subscription_test.go:51: src 1 dst 0
//     subscription_test.go:51: src 100 dst 50
//     subscription_test.go:51: src 10000 dst 5000
//     subscription_test.go:51: src 1000000 dst 500000
//     subscription_test.go:51: src 91635986 dst 45817993
// BenchmarkUnmonitorItems/map-8                     	39885550	        43.72 ns/op	       0 B/op	       0 allocs/op
// --- BENCH: BenchmarkUnmonitorItems/map-8
//     subscription_test.go:75: src 0
//     subscription_test.go:75: src 50
//     subscription_test.go:75: src 5000
//     subscription_test.go:75: src 500000
//     subscription_test.go:75: src 19942775
// PASS
// ok  	github.com/gopcua/opcua	116.192s

func TestSubscriptionIdentityDuringRecreate(t *testing.T) {
	var nextID uint32 = 1
	stub := &stubClient{send: func(req ua.Request, h func(ua.Response) error) error {
		if _, ok := req.(*ua.CreateSubscriptionRequest); !ok {
			return ua.StatusBadServiceUnsupported
		}
		nextID++
		return h(&ua.CreateSubscriptionResponse{
			ResponseHeader: &ua.ResponseHeader{}, SubscriptionID: nextID,
			RevisedPublishingInterval: float64(nextID), RevisedMaxKeepAliveCount: nextID,
		})
	}}
	sub := newSubscriptionWithItems(stub)
	ctx, cancel := context.WithCancel(context.Background())
	done, started := make(chan struct{}), make(chan struct{})
	var reads atomic.Uint64
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			default:
				sub.ID()
				sub.publishTimeout()
				if reads.Add(1) == 1 {
					close(started)
				}
			}
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	<-started
	for range 1000 {
		require.NoError(t, sub.recreate_create(ctx))
	}
	cancel()
	<-done
	require.Positive(t, reads.Load())
	require.Equal(t, uint32(1001), sub.ID())
}

// TestNotifySubscriptionKeepsPublishedIDDuringRecreate delivers a Publish
// response while a reconnect recreates the subscription: the notification
// carries the ID it was published for, not the replacement's.
func TestNotifySubscriptionKeepsPublishedIDDuringRecreate(t *testing.T) {
	var nextID atomic.Uint32
	nextID.Store(1)
	stub := &stubClient{send: func(req ua.Request, h func(ua.Response) error) error {
		if _, ok := req.(*ua.CreateSubscriptionRequest); !ok {
			return ua.StatusBadServiceUnsupported
		}
		return h(&ua.CreateSubscriptionResponse{ResponseHeader: &ua.ResponseHeader{}, SubscriptionID: nextID.Add(1)})
	}}
	sub := newSubscriptionWithItems(stub)
	notifs := make(chan *PublishNotificationData, 100)
	sub.Notifs = notifs
	ctx := context.Background()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			assert.NoError(t, sub.recreate_create(ctx))
		}
	}()
	c := &Client{}
	notif := &ua.NotificationMessage{NotificationData: []*ua.ExtensionObject{ua.NewExtensionObject(&ua.DataChangeNotification{})}}
	for range 100 {
		c.notifySubscription(ctx, sub, 1, notif)
		require.Equal(t, uint32(1), (<-notifs).SubscriptionID)
	}
	<-done
	require.Equal(t, uint32(101), sub.ID())
}

func BenchmarkUnmonitorItems(b *testing.B) {
	b.Run("slice", func(b *testing.B) {
		src := make([]*monitoredItem, b.N)
		for i := 0; i < b.N; i++ {
			src[i] = &monitoredItem{
				res: &ua.MonitoredItemCreateResult{
					MonitoredItemID: uint32(i),
				},
			}
		}

		b.ResetTimer()
		var dst []*monitoredItem
		for _, item := range src {
			if item.res.MonitoredItemID%2 == 0 {
				continue
			}
			dst = append(dst, item)
		}

		b.Log("src", len(src), "dst", len(dst)) // ensure src and dst are not GC'ed
	})

	b.Run("slice pre-alloc", func(b *testing.B) {
		src := make([]*monitoredItem, b.N)
		for i := 0; i < b.N; i++ {
			src[i] = &monitoredItem{
				res: &ua.MonitoredItemCreateResult{
					MonitoredItemID: uint32(i),
				},
			}
		}

		b.ResetTimer()
		dst := make([]*monitoredItem, 0, len(src))
		for _, item := range src {
			if item.res.MonitoredItemID%2 == 0 {
				continue
			}
			dst = append(dst, item)
		}

		b.Log("src", len(src), "dst", len(dst)) // ensure src and dst are not GC'ed
	})

	b.Run("map", func(b *testing.B) {
		idsToDelete := []uint32{}
		src := make(map[uint32]*monitoredItem, b.N)
		for i := 0; i < b.N; i++ {
			id := uint32(i)
			src[id] = &monitoredItem{
				res: &ua.MonitoredItemCreateResult{
					MonitoredItemID: id,
				},
			}

			if id%2 == 0 {
				idsToDelete = append(idsToDelete, id)
			}
		}

		b.ResetTimer()
		for _, id := range idsToDelete {
			delete(src, id)
		}

		b.Log("src", len(src)) // ensure src and dst are not GC'ed
	})
}

// monitoredItemsResponder answers a CreateMonitoredItems request with a status
// per node id, defaulting to StatusOK. Accepted items get sequential ids
// starting at 100 so a dropped item cannot be mistaken for an accepted one.
func monitoredItemsResponder(statusByNode map[string]ua.StatusCode) func(ua.Request, func(ua.Response) error) error {
	return func(req ua.Request, h func(ua.Response) error) error {
		r, ok := req.(*ua.CreateMonitoredItemsRequest)
		if !ok {
			return ua.StatusBadServiceUnsupported
		}

		res := &ua.CreateMonitoredItemsResponse{ResponseHeader: &ua.ResponseHeader{}}
		var nextID uint32 = 100
		for _, item := range r.ItemsToCreate {
			status, ok := statusByNode[item.ItemToMonitor.NodeID.String()]
			if !ok {
				status = ua.StatusOK
			}
			result := &ua.MonitoredItemCreateResult{StatusCode: status}
			if status == ua.StatusOK {
				result.MonitoredItemID = nextID
				nextID++
			}
			res.Results = append(res.Results, result)
		}
		return h(res)
	}
}

// newSubscriptionWithItems builds an unregistered subscription monitoring the
// given nodes, as it would look after a successful Monitor call.
func newSubscriptionWithItems(stub *stubClient, nodes ...*ua.NodeID) *Subscription {
	sub := &Subscription{
		SubscriptionID: 1,
		params:         &SubscriptionParameters{Interval: DefaultSubscriptionInterval},
		items:          map[uint32]*monitoredItem{},
		c:              stub,
	}
	for i, node := range nodes {
		id := uint32(i + 1)
		sub.items[id] = &monitoredItem{
			req: NewMonitoredItemCreateRequestWithDefaults(node, ua.AttributeIDValue, id),
			res: &ua.MonitoredItemCreateResult{MonitoredItemID: id},
			ts:  ua.TimestampsToReturnBoth,
		}
	}
	return sub
}

// TestMonitorMalformedResponseKeepsSubscriptionUsable validates before any item-map mutation.
func TestMonitorMalformedResponseKeepsSubscriptionUsable(t *testing.T) {
	tests := []struct {
		name string
		res  *ua.CreateMonitoredItemsResponse
	}{
		{"nil-response", nil},
		{"nil-header", &ua.CreateMonitoredItemsResponse{}},
		{"short", &ua.CreateMonitoredItemsResponse{ResponseHeader: &ua.ResponseHeader{}, Results: []*ua.MonitoredItemCreateResult{{MonitoredItemID: 100}}}},
		{"long", &ua.CreateMonitoredItemsResponse{ResponseHeader: &ua.ResponseHeader{}, Results: []*ua.MonitoredItemCreateResult{{}, {}, {}}}},
		{"nil-entry", &ua.CreateMonitoredItemsResponse{ResponseHeader: &ua.ResponseHeader{}, Results: []*ua.MonitoredItemCreateResult{{MonitoredItemID: 100}, nil}}},
		{"bad-service", &ua.CreateMonitoredItemsResponse{ResponseHeader: &ua.ResponseHeader{ServiceResult: ua.StatusBadUnexpectedError}}},
	}

	// Each malformed response must leave an existing healthy monitor untouched.
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			stub := &stubClient{send: func(_ ua.Request, h func(ua.Response) error) error { return h(tc.res) }}
			sub := newSubscriptionWithItems(stub, ua.NewNumericNodeID(1, 1))
			requests := []*ua.MonitoredItemCreateRequest{
				NewMonitoredItemCreateRequestWithDefaults(ua.NewNumericNodeID(1, 2), ua.AttributeIDValue, 2),
				NewMonitoredItemCreateRequestWithDefaults(ua.NewNumericNodeID(1, 3), ua.AttributeIDValue, 3),
			}
			res, err := sub.Monitor(ctx, ua.TimestampsToReturnBoth, requests...)
			require.Error(t, err)
			require.Nil(t, res)
			require.Len(t, sub.items, 1)
			require.Contains(t, sub.items, uint32(1))
			require.True(t, sub.itemsMu.TryLock(), "malformed results must not poison itemsMu")
			sub.itemsMu.Unlock()

			// Retry, removal and cancellation must finish even after malformed success responses.
			done := make(chan error, 1)
			go func() {
				stub.send = func(req ua.Request, h func(ua.Response) error) error {
					// Supply realistic successful service responses for the recovery sequence.
					switch req.(type) {
					case *ua.CreateMonitoredItemsRequest:
						return monitoredItemsResponder(nil)(req, h)
					case *ua.DeleteMonitoredItemsRequest:
						return h(&ua.DeleteMonitoredItemsResponse{ResponseHeader: &ua.ResponseHeader{}, Results: []ua.StatusCode{ua.StatusOK, ua.StatusOK}})
					case *ua.DeleteSubscriptionsRequest:
						return h(&ua.DeleteSubscriptionsResponse{ResponseHeader: &ua.ResponseHeader{}, Results: []ua.StatusCode{ua.StatusOK}})
					default:
						return ua.StatusBadServiceUnsupported
					}
				}
				_, err := sub.Monitor(ctx, ua.TimestampsToReturnBoth, requests...)

				// Stop at the original error rather than returning success-shaped fallback.
				if err == nil {
					_, err = sub.Unmonitor(ctx, 100, 101)
				}

				// Cancellation clears the preserved original item and server subscription.
				if err == nil {
					err = sub.Cancel(ctx)
				}
				done <- err
			}()

			// Bound the regression so a poisoned mutex reports a failure instead of hanging the suite.
			select {
			case err := <-done:
				require.NoError(t, err)
				require.Empty(t, sub.items)
			case <-ctx.Done():
				t.Fatal("Monitor/Unmonitor/Cancel did not finish after malformed response")
			}
		})
	}
}

// TestMonitorRetainsOnlySuccessfulOperations preserves per-item rejection semantics.
func TestMonitorRetainsOnlySuccessfulOperations(t *testing.T) {
	gone, alive := ua.NewStringNodeID(1, "gone"), ua.NewStringNodeID(1, "alive")
	stub := &stubClient{send: monitoredItemsResponder(map[string]ua.StatusCode{gone.String(): ua.StatusBadNodeIDUnknown})}
	sub := newSubscriptionWithItems(stub)
	res, err := sub.Monitor(context.Background(), ua.TimestampsToReturnBoth,
		NewMonitoredItemCreateRequestWithDefaults(gone, ua.AttributeIDValue, 1),
		NewMonitoredItemCreateRequestWithDefaults(alive, ua.AttributeIDValue, 2))
	require.NoError(t, err)
	require.Len(t, res.Results, 2)
	require.Equal(t, ua.StatusBadNodeIDUnknown, res.Results[0].StatusCode)
	require.Len(t, sub.items, 1)
	require.Equal(t, alive, sub.items[100].req.ItemToMonitor.NodeID)
}

// TestSubscriptionDeleteRejectsWrongResults guards the DeleteSubscriptions
// answer against a server that returns a different number of results than the
// request had subscription ids. OPC 10000-4 5.14.8.2 sizes and orders the
// results like the request's subscriptionIds, so a mismatched answer is
// malformed and has to come back as an error rather than as a panic on the
// caller's goroutine.
func TestSubscriptionDeleteRejectsWrongResults(t *testing.T) {
	newSub := func(res *ua.DeleteSubscriptionsResponse) *Subscription {
		return &Subscription{SubscriptionID: 1, c: &stubClient{send: func(req ua.Request, h func(ua.Response) error) error {
			return h(res)
		}}}
	}

	t.Run("empty", func(t *testing.T) {
		sub := newSub(&ua.DeleteSubscriptionsResponse{ResponseHeader: &ua.ResponseHeader{}})

		err := sub.delete(context.Background())

		require.Equal(t, ua.StatusBadUnknownResponse, err)
	})

	t.Run("longer than the ids", func(t *testing.T) {
		sub := newSub(&ua.DeleteSubscriptionsResponse{
			ResponseHeader: &ua.ResponseHeader{},
			Results:        []ua.StatusCode{ua.StatusOK, ua.StatusOK},
		})

		err := sub.delete(context.Background())

		require.Equal(t, ua.StatusBadUnknownResponse, err)
	})
}

// TestRecreateMonitoredItems covers #886.
//
// Part 4, 5.13.2 makes the status of a MonitoredItemCreateResult an operation
// level result for that item, so a node the server rejects must not take the
// whole subscription down with it. recreate_monitoredItems used to clear
// s.items up front and return the first bad status, which left the recreated
// subscription registered but monitoring nothing.
func TestRecreateMonitoredItems(t *testing.T) {
	gone := ua.NewStringNodeID(2, "gone")
	alive := ua.NewStringNodeID(2, "alive")

	t.Run("keeps the items the server accepted", func(t *testing.T) {
		stub := &stubClient{send: monitoredItemsResponder(map[string]ua.StatusCode{
			gone.String(): ua.StatusBadNodeIDUnknown,
		})}
		sub := newSubscriptionWithItems(stub, gone, alive)

		require.NoError(t, sub.recreate_monitoredItems(context.Background()))

		require.Len(t, sub.items, 1)
		for _, item := range sub.items {
			require.Equal(t, alive.String(), item.req.ItemToMonitor.NodeID.String())
			require.Equal(t, ua.StatusOK, item.res.StatusCode)
		}
	})

	t.Run("every item rejected", func(t *testing.T) {
		stub := &stubClient{send: monitoredItemsResponder(map[string]ua.StatusCode{
			gone.String():  ua.StatusBadNodeIDUnknown,
			alive.String(): ua.StatusBadNodeIDUnknown,
		})}
		sub := newSubscriptionWithItems(stub, gone, alive)

		// the subscription itself is still valid, so the restore succeeds
		require.NoError(t, sub.recreate_monitoredItems(context.Background()))
		require.Empty(t, sub.items)
	})

	// A failed request tells us nothing about the items, so they have to stay
	// in place for the next reconnect attempt to send.
	t.Run("request error keeps the previous items", func(t *testing.T) {
		stub := &stubClient{send: func(ua.Request, func(ua.Response) error) error {
			return ua.StatusBadServerNotConnected
		}}
		sub := newSubscriptionWithItems(stub, gone, alive)

		require.Equal(t, ua.StatusBadServerNotConnected, sub.recreate_monitoredItems(context.Background()))
		require.Len(t, sub.items, 2)
	})

	// Part 4, 5.13.2.2: the results match the size and order of itemsToCreate.
	// Indexing them against the requested items would panic otherwise.
	t.Run("result count mismatch", func(t *testing.T) {
		stub := &stubClient{send: func(req ua.Request, h func(ua.Response) error) error {
			return h(&ua.CreateMonitoredItemsResponse{
				ResponseHeader: &ua.ResponseHeader{},
				Results:        []*ua.MonitoredItemCreateResult{{MonitoredItemID: 100}},
			})
		}}
		sub := newSubscriptionWithItems(stub, gone, alive)

		require.True(t, errors.Is(sub.recreate_monitoredItems(context.Background()), ua.StatusBadUnknownResponse))
		require.Len(t, sub.items, 2)
	})
}

// fakeItemServer keeps the monitored items a server holds for one
// subscription. Its CreateMonitoredItems reply drops the last result once
// while short is set, after it created every requested item.
type fakeItemServer struct {
	mu     sync.Mutex
	nextID uint32
	live   map[uint32]bool
	short  bool
}

func (f *fakeItemServer) send(req ua.Request, h func(ua.Response) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r := req.(type) {
	case *ua.CreateMonitoredItemsRequest:
		res := &ua.CreateMonitoredItemsResponse{ResponseHeader: &ua.ResponseHeader{}}
		for range r.ItemsToCreate {
			f.nextID++
			f.live[f.nextID] = true
			res.Results = append(res.Results, &ua.MonitoredItemCreateResult{MonitoredItemID: f.nextID})
		}
		if f.short {
			f.short = false
			res.Results = res.Results[:len(res.Results)-1]
		}
		return h(res)
	case *ua.DeleteMonitoredItemsRequest:
		res := &ua.DeleteMonitoredItemsResponse{ResponseHeader: &ua.ResponseHeader{}}
		for _, id := range r.MonitoredItemIDs {
			status := ua.StatusOK
			if !f.live[id] {
				status = ua.StatusBadMonitoredItemIDInvalid
			}
			delete(f.live, id)
			res.Results = append(res.Results, status)
		}
		return h(res)
	default:
		return ua.StatusBadServiceUnsupported
	}
}

// A short CreateMonitoredItems reply fails Monitor. The items it reports as
// created are deleted on the server before Monitor returns, so the caller's
// retry does not leave them behind as duplicates, and an item the subscription
// already monitors is never part of that cleanup.
func TestMonitorShortReplyDeletesReportedItems(t *testing.T) {
	srv := &fakeItemServer{live: map[uint32]bool{1: true}, nextID: 1}
	stub := &stubClient{send: srv.send}
	sub := newSubscriptionWithItems(stub, ua.NewNumericNodeID(1, 1))
	requests := []*ua.MonitoredItemCreateRequest{
		NewMonitoredItemCreateRequestWithDefaults(ua.NewNumericNodeID(1, 2), ua.AttributeIDValue, 2),
		NewMonitoredItemCreateRequestWithDefaults(ua.NewNumericNodeID(1, 3), ua.AttributeIDValue, 3),
		NewMonitoredItemCreateRequestWithDefaults(ua.NewNumericNodeID(1, 4), ua.AttributeIDValue, 4),
	}

	srv.short = true
	_, err := sub.Monitor(context.Background(), ua.TimestampsToReturnBoth, requests...)
	require.Error(t, err)

	// Only the item the server did not report (ID 4) is left behind; the
	// subscription's own item 1 is untouched.
	require.Equal(t, map[uint32]bool{1: true, 4: true}, srv.live)

	_, err = sub.Monitor(context.Background(), ua.TimestampsToReturnBoth, requests...)
	require.NoError(t, err)
	require.Len(t, srv.live, 5, "the retry adds exactly the three requested items")
	require.Len(t, sub.items, 4)
}

// A reply that reports an ID the subscription already monitors must not get
// that item deleted by the cleanup.
func TestMonitorMalformedReplyKeepsKnownItems(t *testing.T) {
	var deleted [][]uint32
	stub := &stubClient{send: func(req ua.Request, h func(ua.Response) error) error {
		switch r := req.(type) {
		case *ua.CreateMonitoredItemsRequest:
			return h(&ua.CreateMonitoredItemsResponse{ResponseHeader: &ua.ResponseHeader{}, Results: []*ua.MonitoredItemCreateResult{{MonitoredItemID: 1}, nil}})
		case *ua.DeleteMonitoredItemsRequest:
			deleted = append(deleted, r.MonitoredItemIDs)
			return h(&ua.DeleteMonitoredItemsResponse{ResponseHeader: &ua.ResponseHeader{}, Results: make([]ua.StatusCode, len(r.MonitoredItemIDs))})
		default:
			return ua.StatusBadServiceUnsupported
		}
	}}
	sub := newSubscriptionWithItems(stub, ua.NewNumericNodeID(1, 1))
	_, err := sub.Monitor(context.Background(), ua.TimestampsToReturnBoth,
		NewMonitoredItemCreateRequestWithDefaults(ua.NewNumericNodeID(1, 2), ua.AttributeIDValue, 2),
		NewMonitoredItemCreateRequestWithDefaults(ua.NewNumericNodeID(1, 3), ua.AttributeIDValue, 3))
	require.Error(t, err)
	require.Empty(t, deleted)
	require.Contains(t, sub.items, uint32(1))
}

// shortReplyStub answers CreateMonitoredItems with one result too few (IDs
// from 100 up) and records every DeleteMonitoredItems request it gets,
// answering each item with deleteStatus.
func shortReplyStub(deleteStatus ua.StatusCode, onCreate func()) (*stubClient, *[]*ua.DeleteMonitoredItemsRequest) {
	var deletes []*ua.DeleteMonitoredItemsRequest
	stub := &stubClient{}
	stub.send = func(req ua.Request, h func(ua.Response) error) error {
		switch r := req.(type) {
		case *ua.CreateMonitoredItemsRequest:
			if onCreate != nil {
				onCreate()
			}
			res := &ua.CreateMonitoredItemsResponse{ResponseHeader: &ua.ResponseHeader{}}
			for i := range r.ItemsToCreate[1:] {
				res.Results = append(res.Results, &ua.MonitoredItemCreateResult{MonitoredItemID: uint32(100 + i)})
			}
			return h(res)
		case *ua.DeleteMonitoredItemsRequest:
			deletes = append(deletes, r)
			res := &ua.DeleteMonitoredItemsResponse{ResponseHeader: &ua.ResponseHeader{}}
			for range r.MonitoredItemIDs {
				res.Results = append(res.Results, deleteStatus)
			}
			return h(res)
		default:
			return ua.StatusBadServiceUnsupported
		}
	}
	return stub, &deletes
}

func threeItemRequests() []*ua.MonitoredItemCreateRequest {
	return []*ua.MonitoredItemCreateRequest{
		NewMonitoredItemCreateRequestWithDefaults(ua.NewNumericNodeID(1, 2), ua.AttributeIDValue, 2),
		NewMonitoredItemCreateRequestWithDefaults(ua.NewNumericNodeID(1, 3), ua.AttributeIDValue, 3),
		NewMonitoredItemCreateRequestWithDefaults(ua.NewNumericNodeID(1, 4), ua.AttributeIDValue, 4),
	}
}

func TestMonitorShortReplyCleanup(t *testing.T) {
	// A reconnect that recreated the subscription while the reply was on its
	// way removed the old items with it; the reported IDs may now name
	// restored items of the replacement, so nothing is deleted.
	t.Run("subscription recreated meanwhile", func(t *testing.T) {
		var sub *Subscription
		stub, deletes := shortReplyStub(ua.StatusOK, func() {
			sub.paramsMu.Lock()
			sub.SubscriptionID = 2
			sub.paramsMu.Unlock()
		})
		sub = newSubscriptionWithItems(stub)

		_, err := sub.Monitor(context.Background(), ua.TimestampsToReturnBoth, threeItemRequests()...)
		require.ErrorContains(t, err, "was recreated")
		require.Empty(t, *deletes)
	})

	// A server restart can give the replacement the old numeric ID: the
	// recreation generation still tells them apart.
	t.Run("subscription recreated under the same ID", func(t *testing.T) {
		var sub *Subscription
		stub, deletes := shortReplyStub(ua.StatusOK, func() {
			sub.paramsMu.Lock()
			sub.generation++
			sub.paramsMu.Unlock()
		})
		sub = newSubscriptionWithItems(stub)

		_, err := sub.Monitor(context.Background(), ua.TimestampsToReturnBoth, threeItemRequests()...)
		require.ErrorContains(t, err, "was recreated")
		require.Empty(t, *deletes)
	})

	// No recreation can start while the cleanup's delete is in flight.
	t.Run("delete holds off a recreation", func(t *testing.T) {
		var sub *Subscription
		stub, deletes := shortReplyStub(ua.StatusOK, nil)
		send := stub.send
		stub.send = func(req ua.Request, h func(ua.Response) error) error {
			if _, ok := req.(*ua.DeleteMonitoredItemsRequest); ok {
				require.False(t, sub.recreateMu.TryLock(), "a recreation could start during the delete")
			}
			return send(req, h)
		}
		sub = newSubscriptionWithItems(stub)

		_, err := sub.Monitor(context.Background(), ua.TimestampsToReturnBoth, threeItemRequests()...)
		require.Error(t, err)
		require.Len(t, *deletes, 1)
	})

	// The caller's context ending must not keep the reported items alive.
	t.Run("caller context done", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		stub, deletes := shortReplyStub(ua.StatusOK, cancel)
		sub := newSubscriptionWithItems(stub)

		_, err := sub.Monitor(ctx, ua.TimestampsToReturnBoth, threeItemRequests()...)
		require.Error(t, err)
		require.Len(t, *deletes, 1)
		require.Equal(t, []uint32{100, 101}, (*deletes)[0].MonitoredItemIDs)
		require.Equal(t, uint32(1), (*deletes)[0].SubscriptionID)
	})

	// An item the server refuses to delete is reported, not hidden.
	t.Run("server keeps an item", func(t *testing.T) {
		stub, _ := shortReplyStub(ua.StatusBadTooManyOperations, nil)
		sub := newSubscriptionWithItems(stub)

		_, err := sub.Monitor(context.Background(), ua.TimestampsToReturnBoth, threeItemRequests()...)
		require.ErrorContains(t, err, "kept monitored items [100 101]")
	})

	// An item the server no longer holds is what the delete wanted.
	t.Run("item already gone", func(t *testing.T) {
		stub, _ := shortReplyStub(ua.StatusBadMonitoredItemIDInvalid, nil)
		sub := newSubscriptionWithItems(stub)

		_, err := sub.Monitor(context.Background(), ua.TimestampsToReturnBoth, threeItemRequests()...)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "kept")
	})
}
