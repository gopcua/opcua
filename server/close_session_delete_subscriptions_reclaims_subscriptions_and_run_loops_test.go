// The leak of GHSA-6gv5-xchf-r6q3, bounded: CloseSession with
// deleteSubscriptions=true must return the session's subscriptions, their
// run loops and their heap to the level before the session existed. OPC
// 10000-4 §5.7.4.2 Table 19: "If the value is TRUE, the Server deletes all
// Subscriptions associated with the Session." (checked 2026-12-23 against
// https://reference.opcfoundation.org/Core/Part4/v105/docs/5.7.4.2.)
//
// At HEAD the flag is ignored (server/session_service.go:147 carries the
// TODO), and the advisory verification measured what one cycle then leaves
// behind: exactly one goroutine and roughly 8.6 KB of heap per leaked cycle,
// with the subscription still registered and holding its closed session's
// object. This test runs a control leg first - the explicit
// DeleteSubscriptions that CloseSession should reuse, which reclaims
// everything today - so that the scored leg cannot pass for a reason that
// has nothing to do with the flag.
//
// The fix deletes one subscription per goroutine of its own, matching the
// DeleteSubscriptions handler, so reclamation is not observed at the
// close's return: both legs wait for the counters to return to the
// baseline inside a bound (reclaimBound below) before they assert, and a
// leg that runs out of bound fails with the numbers it measured.
package server

import (
	"context"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

// leakSnapshot is one reading of what a subscription that outlives its
// session holds: its run-loop goroutine (process-wide), its entry in the
// subscription registry, and the heap behind both.
type leakSnapshot struct {
	goroutines int
	subs       int
	heapAlloc  uint64
}

func leakSnapshotNow(t *testing.T, srv *Server) leakSnapshot {
	t.Helper()
	runtime.GC()
	// let goroutines that already returned be reaped
	time.Sleep(20 * time.Millisecond)
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return leakSnapshot{
		goroutines: runtime.NumGoroutine(),
		heapAlloc:  m.HeapAlloc,
		subs:       srv.SubscriptionService.subscriptionCount(),
	}
}

// settleLeak waits until two readings 100 ms apart agree, so goroutines on
// their way out (the cycles' client connection handlers) do not distort the
// count, bounded by timeout: it returns the last reading whether or not the
// counts settled, and the caller's assertion decides what that means.
func settleLeak(t *testing.T, srv *Server, timeout time.Duration) leakSnapshot {
	t.Helper()
	deadline := time.Now().Add(timeout)
	s := leakSnapshotNow(t, srv)
	for time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		s2 := leakSnapshotNow(t, srv)
		if s2.goroutines == s.goroutines && s2.subs == s.subs {
			return s2
		}
		s = s2
	}
	return s
}

// reclaimBound bounds how long a leg waits for the close's asynchronous
// deletes to land before what is left is called a leak; reclaimPoll is how
// often the wait reads the counters.
const (
	reclaimBound = 10 * time.Second
	reclaimPoll  = 100 * time.Millisecond
)

// waitReclaimed polls until the server holds baseline's subscriptions and
// baseline's goroutines again - the two deltas a leg's deletes owe - and
// returns the last reading, how long it polled, and whether the counts
// reached the baseline inside reclaimBound. The deletes both legs rely on
// run one goroutine per subscription (the DeleteSubscriptions handler's
// pattern), so they land some time after the close returns; without this
// wait a reading taken at the close's return would score a delete still in
// flight as a leak. The caller asserts, so a poll that ran out fails with
// the numbers it measured.
func waitReclaimed(t *testing.T, srv *Server, baseline leakSnapshot) (leakSnapshot, time.Duration, bool) {
	t.Helper()
	start := time.Now()
	s := leakSnapshotNow(t, srv)
	for s.subs != baseline.subs || s.goroutines != baseline.goroutines {
		if time.Since(start) >= reclaimBound {
			return s, time.Since(start), false
		}
		time.Sleep(reclaimPoll)
		s = leakSnapshotNow(t, srv)
	}
	return s, time.Since(start), true
}

// subscriptionCount returns how many subscriptions the server holds, under
// the service's lock, since the delete path removes entries from a
// goroutine of its own.
func (s *SubscriptionService) subscriptionCount() int {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	return len(s.Subs)
}

// closeCycleLeak connects a fresh client, creates one subscription with
// params, and ends the session. When explicitDelete is true the cycle
// deletes the subscription through the DeleteSubscriptions service first,
// requiring Good - the counterfactual for honouring the flag, and today's
// working delete path. The session is always closed with a raw
// CloseSessionRequest carrying delSubs - the library's own Close always
// sends deleteSubscriptions=true (opcua/client.go, closeSession), and this
// test is about what the server does with the flag - then the client
// detaches, so Close sends no second CloseSession, and disconnects. It
// returns the subscription's id.
func closeCycleLeak(t *testing.T, endpoint string, params *opcua.SubscriptionParameters, explicitDelete bool, delSubs bool) uint32 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	c, err := opcua.NewClient(endpoint,
		opcua.SecurityMode(ua.MessageSecurityModeNone),
		opcua.AutoReconnect(false),
	)
	require.NoError(t, err)
	require.NoError(t, c.Connect(ctx))
	defer c.Close(ctx)

	sub, err := c.Subscribe(ctx, params, make(chan *opcua.PublishNotificationData, 100))
	require.NoError(t, err)
	require.NotZero(t, sub.SubscriptionID)

	if explicitDelete {
		var res *ua.DeleteSubscriptionsResponse
		err = c.Send(ctx, &ua.DeleteSubscriptionsRequest{SubscriptionIDs: []uint32{sub.SubscriptionID}}, func(v ua.Response) error {
			r, ok := v.(*ua.DeleteSubscriptionsResponse)
			if !ok {
				return fmt.Errorf("expected *ua.DeleteSubscriptionsResponse, got %T", v)
			}
			res = r
			return nil
		})
		require.NoError(t, err)
		require.Len(t, res.Results, 1)
		require.Equal(t, ua.StatusOK, res.Results[0], "the server must accept an explicit delete of an own subscription")
	}

	err = c.Send(ctx, &ua.CloseSessionRequest{DeleteSubscriptions: delSubs}, func(v ua.Response) error {
		if _, ok := v.(*ua.CloseSessionResponse); !ok {
			return fmt.Errorf("expected *ua.CloseSessionResponse, got %T", v)
		}
		return nil
	})
	require.NoError(t, err, "raw CloseSession(deleteSubscriptions=%v)", delSubs)

	// Detach so the deferred Close does not send a second CloseSession.
	_, err = c.DetachSession(ctx)
	require.NoError(t, err)

	return sub.SubscriptionID
}

// TestCloseSessionDeleteSubscriptionsReclaimsSubscriptionsAndRunLoops runs
// cycles of create-subscribe-close against a real server and requires that
// the subscriptions and their goroutines return to the baseline. The
// control leg - explicit delete before the close - must return to the
// baseline at HEAD too: it is the delete path the fix reuses, measured. The
// scored leg closes with deleteSubscriptions=true and must return to the
// baseline as well; at HEAD it never does, which is the advisory's leak.
func TestCloseSessionDeleteSubscriptionsReclaimsSubscriptionsAndRunLoops(t *testing.T) {
	srv, endpoint, _ := startTestServer(t)

	const (
		controlCycles = 15
		leakCycles    = 25
		settleBound   = 5 * time.Second
	)
	// The advisory's parameters: a 600 s publishing interval and the
	// largest Counter values, so a subscription that survives its session's
	// close cannot expire on its own during the test - whatever is left
	// after the cycles was left by CloseSession, and the leak cannot be
	// mistaken for slowness.
	params := &opcua.SubscriptionParameters{
		Interval:          600 * time.Second,
		LifetimeCount:     0x7FFFFFFF,
		MaxKeepAliveCount: 0x7FFFFFFF,
	}

	baseline := settleLeak(t, srv, settleBound)
	t.Logf("baseline: %d goroutines, %d subscriptions, %d heap bytes",
		baseline.goroutines, baseline.subs, baseline.heapAlloc)

	// Control: the explicit delete CloseSession should behave like.
	for i := 0; i < controlCycles; i++ {
		closeCycleLeak(t, endpoint, params, true, false)
	}
	afterControl, controlWait, controlOK := waitReclaimed(t, srv, baseline)
	t.Logf("after %d explicit-delete cycles: goroutines %d -> %d, subscriptions %d -> %d, "+
		"heap %d -> %d bytes; back at the baseline within %v",
		controlCycles, baseline.goroutines, afterControl.goroutines,
		baseline.subs, afterControl.subs, baseline.heapAlloc, afterControl.heapAlloc,
		controlWait.Round(time.Millisecond))
	require.True(t, controlOK,
		"an explicitly deleted subscription must be reclaimed with its run loop within %v of its cycle "+
			"- this is the delete path CloseSession is supposed to reuse - but after %v the server "+
			"still held %d subscriptions against a baseline of %d and %d goroutines against %d",
		reclaimBound, controlWait.Round(time.Millisecond),
		afterControl.subs, baseline.subs, afterControl.goroutines, baseline.goroutines)

	// Scored leg: the close is the only delete.
	ids := make([]uint32, 0, leakCycles)
	for i := 0; i < leakCycles; i++ {
		ids = append(ids, closeCycleLeak(t, endpoint, params, false, true))
	}
	afterLeak, leakWait, leakOK := waitReclaimed(t, srv, baseline)

	heapDelta := int64(afterLeak.heapAlloc) - int64(afterControl.heapAlloc)
	t.Logf("after %d close-only cycles: goroutines %d -> %d (delta %d, want 0), "+
		"subscriptions %d -> %d (delta %d, want 0), heap %d -> %d bytes (delta %d, "+
		"%d bytes/cycle; the advisory verification measured ~8.6 KB per leaked cycle); "+
		"reclaimed within %v of the last close",
		leakCycles, afterControl.goroutines, afterLeak.goroutines,
		afterLeak.goroutines-afterControl.goroutines,
		afterControl.subs, afterLeak.subs, afterLeak.subs-afterControl.subs,
		afterControl.heapAlloc, afterLeak.heapAlloc, heapDelta, heapDelta/leakCycles,
		leakWait.Round(time.Millisecond))

	require.True(t, leakOK,
		"every subscription whose session was closed with deleteSubscriptions=true must be reclaimed "+
			"with its run loop: OPC 10000-4 §5.7.4.2 makes the server delete all Subscriptions "+
			"associated with the Session when the flag is TRUE, but after waiting %v (bound %v) the "+
			"server still held %d subscriptions against a baseline of %d and %d goroutines against %d, "+
			"so the %d cycles leaked their subscriptions or their run loops",
		leakWait.Round(time.Millisecond), reclaimBound,
		afterLeak.subs, baseline.subs, afterLeak.goroutines, baseline.goroutines, leakCycles)

	// The heap is narrated, not asserted: HeapAlloc need not fall back to
	// the exact baseline between GCs, while the registry and the goroutine
	// count are exact and are the leak's mechanism.
}
