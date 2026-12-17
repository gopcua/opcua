//go:build conformance

// Retrying against a silent server accumulates nothing.
//
// OPC 10000-6 §7.1.1: "If the TransportConnection breaks the SecureChannel
// is interrupted and a new SecureChannel needs to be created" -- the
// reconnect loop this row runs is the clause's own, and every SecureChannel
// it creates ends the way §7.1.5 has a fatal one end: "If a Client
// encounters a fatal error, it shall report the error to the application
// and send a CloseSecureChannel Message", and §7.1.4's close names the
// client's half of that end: "The Client closes the connection by sending
// a CloseSecureChannel request and closing the socket gracefully".
// (§7.1.4's "shall release all resources allocated for the channel" binds
// the Server that receives the close, so the client's own resources for
// the channel are gopcua's to see to -- which is why the row scores its
// own.) Each new channel's open runs out its request timeout against the
// silence, which is that fatal error once per attempt; the resources are
// the secure channel dispatcher each open starts before it sends the
// OpenSecureChannel request (uasc.SecureChannel.open), and no conformance
// unit covers it: the nearest client units -- Session Client Auto
// Reconnect, and the Base Client Behaviour facet, which defers
// reconnection behaviour to "a test lab" -- say nothing about what a
// failed attempt leaves behind, and no unit counts a client's goroutines.
// So the row scores gopcua's own contract -- a reconnect loop
// that keeps trying against a server that never answers must not keep the
// channels of the attempts that failed -- the way
// retry_delay_after_failed_open_test.go scores its own.
//
// The neighbouring rows. retry_delay_after_failed_open_test.go runs the
// same reconnect loop this row runs, against the other post-drop server:
// its server refuses every connection and it measures the gap between the
// attempts, where this one holds each connection silent and counts what
// each attempt leaves behind.
// open_times_out_is_torn_down_test.go is the same silence in the
// embedder's shape -- one client, one dial, no reconnection -- where this
// row gives the loop back to the library and scores the accumulation the
// loop makes of its own failed attempts.
//
// The scripted server is the default one with the SilentAfterDrop option
// open_times_out_is_torn_down_test.go owns: after the scripted drop every
// connection the server accepts completes the Hello/Acknowledge handshake
// and is then held silent, so each of the reconnect loop's opens runs out
// its request timeout against a live connection. The scenario is this
// row's own, because runScenario's shape is the drop's and settles for a
// fixed window, while this row gates on what the loop did. The dispatcher
// witness the row scores with is shared with
// open_times_out_is_torn_down_test.go and, untagged, the root package's
// client_dial_closes_dispatcher_after_failed_open_test.go.
// See harness.go.
//
// The row asserts the outcome: after the drop has been applied, the
// reconnect loop has made at least two connection attempts into the
// silence, and at least one of its opens has run out its request timeout
// -- witnessed on the wire by the client hanging up a connection the
// server was holding, which nothing but an abandoned attempt can end
// while the run is going -- the client is closed and the count of secure
// channel dispatcher goroutines is back at the run's own baseline within
// teardownGrace. The bound is baseline and not some allowance: on unfixed
// gopcua each timed-out open leaks one dispatcher, which outlives any
// grace, so a run that scored one or two leaks green would be scoring the
// leak it exists to catch. The witness counts goroutines, never CPU, and
// does not prefer any teardown design: any client that leaves no
// dispatcher running passes, however it closes the channels. It does not
// score when the client retries -- retry_delay_after_failed_open_test.go
// does that -- nor whether the client reconnects, which against this
// silence no client can. The row is red on unfixed gopcua, where the loop
// leaves one spinning dispatcher per timed-out open for the life of the
// process, and carries no knownBug constant because it travels with the
// fix that closes the failed open's channel.
//
// The reference stacks were not read for this row, and the reason is the
// witness: it counts goroutines inside gopcua's own runtime, and no other
// stack shares them. The contract it scores is gopcua's own teardown, in
// the manner of retry_delay_after_failed_open_test.go's own-contract
// clause; a stack without a per-channel read task cannot leak one, and a
// stack with one meets the same contract or leaks. Silence here means
// nobody checked.

package reconnect

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

func TestRetryingAgainstASilentServerAccumulatesNothing(t *testing.T) {
	run := runSilentRetryScenario()

	if why := setupFailed(run.Rec); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	left, dump := dispatchersSettle(run.Baseline, teardownGrace)
	if left > 0 {
		t.Errorf("the client's reconnect loop made %d connection attempt(s) into the silence "+
			"and hung up on %d of them, the client was closed, and %d secure channel "+
			"dispatcher goroutine(s) were still running %s later, so the loop accumulated "+
			"the channels of the attempts whose opens ran out: each timed-out open left "+
			"its dispatcher behind. One of them:\n%s",
			run.Attempts, run.HungUp, left, teardownGrace, dispatcherBlock(dump))
		return
	}
	t.Logf("the reconnect loop's timed-out opens accumulated nothing: no dispatcher above "+
		"the baseline of %d within %s (%d attempt(s) after the drop, %d hung up)",
		run.Baseline, teardownGrace, run.Attempts, run.HungUp)
}

// silentRetryRun is one run of the silent-retry scenario: the wire record
// the run reduces to, and the witnesses the wire cannot carry. Baseline is
// how many secure channel dispatcher goroutines were running before the
// client connected, which is what the scored teardown is counted from.
// Attempts is how many connections the server accepted after the drop, and
// HungUp is how many of those the client hung up on -- the wire's own
// record of an open that ran out its request timeout, since the server
// holds each silent connection open and only the client's abandoned
// attempt can end one while the run is going.
type silentRetryRun struct {
	Rec      runRecord
	Baseline int
	Attempts int
	HungUp   int
}

// runSilentRetryScenario drives a healthy stream to a held Publish, drops
// the connection under it, and lets the library's own reconnect loop
// redial into the post-drop silence: AutoReconnect is left on and the
// reconnect interval is short, so the loop's attempts follow one another
// quickly while each open takes a whole request timeout to fail. The gates
// run while the scenario is still going, and the client is closed when it
// returns, which is what the row then scores the teardown of.
func runSilentRetryScenario() silentRetryRun {
	var run silentRetryRun

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := newServer(ctx, runOptions{SilentAfterDrop: true})
	if err != nil {
		run.Rec.HarnessErr = fmt.Sprintf("the scripted server could not start: %v", err)
		return run
	}
	defer func() { srv.ln.Close() }()

	baseline, _ := dispatcherCount()
	run.Baseline = baseline

	c, err := opcua.NewClient(srv.endpoint,
		opcua.SecurityMode(ua.MessageSecurityModeNone),
		opcua.AutoReconnect(true),
		opcua.ReconnectInterval(100*time.Millisecond),
		opcua.RequestTimeout(silentRequestTimeout),
		opcua.DialTimeout(silentDialTimeout),
	)
	if err != nil {
		run.Rec.HarnessErr = fmt.Sprintf("constructing the client: %v", err)
		return run
	}
	if err := c.Connect(ctx); err != nil {
		run.Rec.HarnessErr = fmt.Sprintf("the initial connect failed: %v", err)
		return run
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = c.Close(closeCtx)
		closeCancel()
	}()

	notifs := make(chan *opcua.PublishNotificationData, 32)
	sub, err := c.Subscribe(ctx, &opcua.SubscriptionParameters{Interval: 200 * time.Millisecond}, notifs)
	if err != nil {
		run.Rec.HarnessErr = fmt.Sprintf("subscribing: %v", err)
		return run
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
		run.Rec.HarnessErr = fmt.Sprintf("monitoring the item: %v", err)
		return run
	}

	// The stream must be live and holding a Publish before the drop can be
	// applied to anything: the delivery is the stream's liveness and the
	// held Publish is the connection the drop resets.
	if why := waitOn("no notification reached the application before the drop",
		func() bool { return srv.rec.deliveryCount() > 0 }); why != "" {
		run.Rec.HarnessErr = why
		return run
	}
	if why := waitOn("the client never left a Publish outstanding for the server to hold",
		func() bool { return srv.rec.heldPublishSeq() != 0 }); why != "" {
		run.Rec.HarnessErr = why
		return run
	}

	srv.drop()
	if why := waitOn("the commanded transport drop never applied",
		func() bool { return srv.rec.isDropApplied() }); why != "" {
		run.Rec.HarnessErr = why
		return run
	}
	run.Rec.DropAt = srv.rec.dropStartedAt()
	run.Rec.DropConn = srv.rec.heldPublishConn()

	// Liveness gates: the loop must actually have run into the silence, and
	// its opens must actually have run out. A client that never redialled
	// leaves the second gate nothing to read, and a client that never had
	// an open time out -- because the endpoint refused or ended the
	// connections instead of holding them -- never hangs up on one.
	if why := waitOn("the client's reconnect loop never made a second connection attempt "+
		"into the silence",
		func() bool { return srv.rec.acceptsAfterDrop() >= 2 }); why != "" {
		run.Rec.HarnessErr = why
		return run
	}
	if why := waitOn("no open ever ran out its request timeout against the silence: the client "+
		"never hung up a connection the server was holding",
		func() bool { return srv.rec.silentHangups() >= 1 }); why != "" {
		run.Rec.HarnessErr = why
		return run
	}

	run.Attempts = srv.rec.acceptsAfterDrop()
	run.HungUp = srv.rec.silentHangups()
	srv.snapshot(&run.Rec)
	return run
}
