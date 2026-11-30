//go:build conformance

// Client.Close does not return while the reconnect monitor is still
// running, so no state callback reaches the application after Close has
// returned. No clause of OPC 10000-4 names this: Part 4 governs what goes
// over the wire (CloseSession, CloseSecureChannel) and is silent about when
// a client library's own Close call may return, so this is an observed
// defect with no clause behind it. It sits in this package because the
// loop that outlives Close is the reconnect monitor the other rows score,
// and gopcua's own documentation of Close is the contract it holds the
// library to. The application-visible outcome is the one asserted: on main Close cancels
// the monitor and returns at once, so a monitor caught in the middle of a
// step goes on running after Close has returned, and a StateChangedFunc or
// a state on the state channel can arrive after the application has
// released everything it kept around the client.
//
// The neighbouring rows all score the monitor while it runs; this one
// scores when it may stop. No other row drives Close.
//
// The row runs against the default scripted server, under a run shape of
// its own rather than runScenario's, because that one owns the drop and
// closes the client itself: this row connects, subscribes and monitors
// exactly as runScenario does - the held Publish the drop needs is why the
// subscription is there at all - then holds the monitor inside the
// application's own StateChangedFunc on Disconnected, the state the
// monitor publishes first on a dropped transport, and commands Close
// while it is held. See harness.go.
//
// The row asserts two outcomes and nothing about how the client achieves
// them: Close does not return while the monitor is provably still inside
// the application's callback, and no state callback arrives after Close
// has returned. It does not read goroutine stacks - the mechanism (a
// WaitGroup, a context, a channel handoff) is the library's to choose -
// and it does not score the publish loop separately: the callback is the
// application's evidence, and a monitor that has ended cannot be
// mid-callback. The hold is inside the callback rather than a sleep, so
// the condition is constructed, not hoped for: the monitor cannot leave
// the callback until the row releases it, and Close's return before that
// release is the defect, on a schedule no loaded machine changes.
//
// The reference stack, as read and not run: open62541 at
// 59f556e9920d76e8ecc6567b890003b54561d447 passes both outcomes.
// src/client/ua_client.c notifyClientState asserts the client mutex is held
// (line 430) and calls the application's stateCallback under it (lines
// 482-484), and src/client/ua_client_connect.c UA_Client_disconnect takes
// that lock first (line 3464), so it cannot run while a state callback is
// running on another thread. Its disconnectSecureChannel resets the
// reconnect state before closing (line 3421) and, when synchronous, runs
// the event loop until the channel is closed and reports the last state
// before returning (lines 3428-3443), so no reconnect step follows the
// return.

package reconnect

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

func TestCloseWaitsForTheReconnectMonitor(t *testing.T) {
	// knownBug records that gopcua does not do this yet; the text is logged in
	// place of a failure. ../README.md says when to delete it.
	const knownBug = "Close cancels the reconnect monitor and the publish loop and returns at once, so a monitor caught mid-step runs on after Close has returned and can still call into the application"

	// heldBound is how long the row gives Close to return while the
	// monitor is still held inside the application's callback. A Close
	// that waits for its loops cannot return at all until the release, so
	// only a Close that does not wait can be observed here; the bound
	// covers a loaded machine's CloseSession on the dead transport, which
	// is the slowest thing a waiting-free Close does.
	const heldBound = 5 * time.Second
	// closeBound is how long the row gives Close to finish once the row
	// has released the monitor it was holding. A Close that waits for its
	// loops ends with the monitor, in milliseconds; the bound covers a
	// loaded machine without giving a Close that ignores its ctx anywhere
	// to hide.
	const closeBound = 5 * time.Second
	// lateCallbackBound is how long the row watches for a callback after
	// Close has returned. On main the monitor's own deferred Closed state
	// arrives within instants of the release; the bound is the window the
	// row refuses to look away in.
	const lateCallbackBound = 2 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := newServer(ctx, runOptions{})
	if err != nil {
		t.Fatalf("could not set the test up: the scripted server could not start: %v", err)
	}
	defer func() { srv.ln.Close() }()

	// entered is closed by the client's own callback when the monitor
	// reaches it on Disconnected; release is what lets the monitor leave.
	entered := make(chan struct{})
	release := make(chan struct{})
	var held atomic.Bool
	var callbacks atomic.Int64

	c, err := opcua.NewClient(srv.endpoint,
		opcua.SecurityMode(ua.MessageSecurityModeNone),
		opcua.AutoReconnect(true),
		opcua.ReconnectInterval(100*time.Millisecond),
		opcua.RequestTimeout(3*time.Second),
		opcua.DialTimeout(3*time.Second),
		opcua.StateChangedFunc(func(s opcua.ConnState) {
			callbacks.Add(1)
			if s == opcua.Disconnected && held.CompareAndSwap(false, true) {
				close(entered)
				<-release
			}
		}),
	)
	if err != nil {
		t.Fatalf("could not set the test up: constructing the client: %v", err)
	}
	if err := c.Connect(ctx); err != nil {
		t.Fatalf("could not set the test up: the initial connect failed: %v", err)
	}

	// The subscription exists so that the server holds a Publish for the
	// drop to land on; the notifications themselves are not scored.
	notifs := make(chan *opcua.PublishNotificationData, 32)
	sub, err := c.Subscribe(ctx, &opcua.SubscriptionParameters{Interval: 200 * time.Millisecond}, notifs)
	if err != nil {
		t.Fatalf("could not set the test up: subscribing: %v", err)
	}
	go func() {
		for n := range notifs {
			dcn, ok := n.Value.(*ua.DataChangeNotification)
			if !ok || len(dcn.MonitoredItems) == 0 {
				continue
			}
			if seq, ok := dcn.MonitoredItems[0].Value.Value.Value().(int32); ok {
				srv.rec.recordDelivery(uint32(seq))
			}
		}
	}()
	item := opcua.NewMonitoredItemCreateRequestWithDefaults(monitoredNode, ua.AttributeIDValue, 1)
	if _, err := sub.Monitor(ctx, ua.TimestampsToReturnBoth, item); err != nil {
		t.Fatalf("could not set the test up: monitoring the item: %v", err)
	}

	// The stream must be live and one Publish held before the drop: the
	// drop commands the transport of the held Publish, so without one the
	// commanded drop never applies.
	if why := waitOn("no notification reached the application before the drop command",
		func() bool { return srv.rec.deliveryCount() > 0 }); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}
	if why := waitOn("the client never left a publish outstanding for the server to hold",
		func() bool { return srv.rec.heldPublishSeq() != 0 }); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	srv.drop()
	if why := waitOn("the commanded transport drop never applied",
		func() bool { return srv.rec.isDropApplied() }); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	// The monitor must be inside the application's callback before Close is
	// called, or the row would be hoping for the interleaving it exists to
	// catch.
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatalf("could not set the test up: the monitor never reported the dropped " +
			"link to the application's callback, so the row cannot hold it there")
	}

	closeCtx, closeCancel := context.WithTimeout(context.Background(), heldBound+closeBound+lateCallbackBound)
	defer closeCancel()
	closed := make(chan struct{})
	go func() {
		_ = c.Close(closeCtx)
		close(closed)
	}()

	// The monitor is held inside the application's callback. Close must not
	// return while it is.
	var returnedWhileHeld bool
	select {
	case <-closed:
		returnedWhileHeld = true
	case <-time.After(heldBound):
	}

	// Let the monitor go and require Close to finish with it. A Close that
	// is still running here is gopcua's own doing, not the fixture's.
	close(release)
	select {
	case <-closed:
	case <-time.After(closeBound):
		t.Errorf("gopcua's own behaviour made this run unscoreable: Close did not "+
			"return within %s of the monitor being released", closeBound)
		return
	}

	// Any callback from here on is a callback into an application Close has
	// already told it was finished with. The count is taken after Close
	// returned, so the states a waiting Close delivered before returning -
	// the monitor's own final Closed among them - are not misread as late.
	atClose := callbacks.Load()
	lateDeadline := time.After(lateCallbackBound)
	var lateCallback bool
late:
	for {
		if callbacks.Load() > atClose {
			lateCallback = true
			break late
		}
		select {
		case <-lateDeadline:
			break late
		case <-time.After(10 * time.Millisecond):
		}
	}

	switch {
	case (returnedWhileHeld || lateCallback) && knownBug != "":
		t.Logf("known bug: %s (Close returned while the monitor was held inside the "+
			"application's callback: %v; a state callback arrived after Close returned: %v)",
			knownBug, returnedWhileHeld, lateCallback)
	case !returnedWhileHeld && !lateCallback && knownBug != "":
		t.Errorf("this now passes (Close held off returning until the monitor ended and " +
			"no callback followed it out) - delete the knownBug constant, every arm that " +
			"reads it, and anything only those arms used, in the commit that fixed it")
	case returnedWhileHeld && lateCallback:
		t.Errorf("Close returned while the reconnect monitor was still inside the " +
			"application's StateChangedFunc, and a state callback arrived after Close " +
			"had returned: the monitor outlives the Close that claims to have closed it")
	case returnedWhileHeld:
		t.Errorf("Close returned while the reconnect monitor was still inside the " +
			"application's StateChangedFunc: the monitor outlives the Close that claims " +
			"to have closed it")
	case lateCallback:
		t.Errorf("a state callback arrived after Close had returned: the reconnect " +
			"monitor outlives the Close that claims to have closed it")
	}
}
