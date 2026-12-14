//go:build conformance

// A channel whose open times out is torn down.
//
// OPC 10000-6 §7.1.5: "If a Client encounters a fatal error, it shall
// report the error to the application and send a CloseSecureChannel
// Message." An open that runs out its request timeout against a connection
// the server holds open is that fatal error, and §7.1.4 is the other half:
// "The Client closes the connection by sending a CloseSecureChannel request
// and closing the socket gracefully", and the connection's end takes the
// channel with it -- the client's own resources for the channel end with
// the connection, so a channel whose open never completed has nothing to
// outlive the attempt that failed. No conformance unit covers it: the
// nearest client units -- Session Client Auto Reconnect, and the Base
// Client Behaviour facet, which defers reconnection behaviour to "a test
// lab" -- say nothing about what a failed open leaves behind, and no unit
// counts a client's goroutines. The resource this row scores -- the secure
// channel dispatcher the open starts before it sends the
// OpenSecureChannel request (uasc.SecureChannel.open) -- is gopcua's own,
// so the row scores the client's own teardown contract, the way
// retry_delay_after_failed_open_test.go scores its own.
//
// The neighbouring rows. retry_delay_after_failed_open_test.go is the
// nearest: its client also meets a post-drop server it cannot open
// against, and it too scores the client's own contract rather than a
// clause's wording -- but it times when the client retries and this row
// counts what a failed attempt leaves behind, and its server refuses where
// this one holds silent.
// retrying_against_a_silent_server_accumulates_nothing_test.go scores the
// same silence with the library's own reconnect loop driving the attempts;
// this row isolates one dial, the shape an embedder without AutoReconnect
// gets, and no row before this one configures the client with
// AutoReconnect(false).
// publishes_are_spaced_after_keepalive_answers_test.go is the row whose
// shape this one borrows: a runOptions server arm the row owns, liveness
// gates that decline a run which never reached its stimulus, and a bound
// the row asserts rather than a presence it hopes for.
//
// The scripted server is the default one with the SilentAfterDrop option,
// which this row owns: after the scripted drop every connection the server
// accepts completes the Hello/Acknowledge handshake and is then held
// silent, so the client's open runs out its request timeout against a
// connection that is alive on the server's side. The scenario is this
// row's own, because runScenario's shape is the drop's and its client
// reconnects, while this row's client does not. The dispatcher witness the
// row scores with is shared with
// retrying_against_a_silent_server_accumulates_nothing_test.go, and with
// the root package's client_dial_closes_dispatcher_after_failed_open_
// test.go, which plain go test runs without this tag. See harness.go.
//
// The row asserts the outcome: once the client that failed has been
// closed, the count of secure channel dispatcher goroutines is back at the
// run's own baseline within teardownGrace. The witness counts goroutines,
// never CPU: a leaked dispatcher spins and burns a core, but a core is the
// machine's to account for and a goroutine is the client's own resource,
// alive or gone. It does not prefer any teardown design -- Dial closing
// the channel it abandons, or the dispatcher treating a dead connection as
// a reason to stop: any client that leaves no dispatcher running passes.
// Two liveness gates decline a run whose stimulus they cannot vouch for:
// the scored connect must actually fail, and it must have taken at least
// the client's request timeout, which a refusal cannot -- ECONNREFUSED
// fails at once -- and neither can a closed connection, which hands the
// client io.EOF: only a held silence runs the open out to its timeout. The
// prime client that arms the drop is scored for nothing: its teardown is
// the ordinary Close path, which unfixed gopcua also honours -- the leak is
// in the failed open's path -- and the scenario waits for its dispatcher
// to be gone before the scored dial runs, so the baseline the row counts
// from is clean. The row is red on unfixed gopcua, where the failed open's
// dispatcher spins on the closed connection for the life of the process,
// and carries no knownBug constant because it travels with the fix that
// closes the failed open's channel.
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

func TestOpenTimesOutIsTornDown(t *testing.T) {
	run := runOpenTimeoutScenario()

	if why := setupFailed(run.Rec); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	left, dump := dispatchersSettle(run.Baseline, teardownGrace)
	if left > 0 {
		t.Errorf("the client's open ran out its %s request timeout against a silent endpoint "+
			"and the client was closed, but %d secure channel dispatcher goroutine(s) were still "+
			"running %s later, so the channel the failed open started was never torn down. "+
			"One of them:\n%s",
			silentRequestTimeout, left, teardownGrace, dispatcherBlock(dump))
		return
	}
	t.Logf("the failed open was torn down: no dispatcher above the baseline of %d within %s "+
		"(the connect took %s and failed with %q)",
		run.Baseline, teardownGrace, run.OpenTook, run.OpenErr)
}

// openTimeoutRun is one run of the silent-dial scenario: the wire record
// the run reduces to, and the witnesses the wire cannot carry. Baseline is
// how many secure channel dispatcher goroutines were running before any
// client connected, which is what the scored teardown is counted from.
// OpenTook is how long the scored client's connect ran before it failed,
// which is the gate that vouches for the silence, and OpenErr is what it
// failed with, for the log.
type openTimeoutRun struct {
	Rec      runRecord
	Baseline int
	OpenTook time.Duration
	OpenErr  string
}

// runOpenTimeoutScenario arms the scripted server's silence and dials a
// client of its own into it. The silence is the drop's aftermath, so the
// run first drives a prime client through the stream the drop needs -- a
// subscription, a monitored item, a delivery, a held Publish -- and drops
// it. The prime client is configured without AutoReconnect so it cannot
// redial and occupy the silence before the scored client reaches it, and
// the scenario waits for the prime's own channel to be gone before the
// scored dial runs, so the count the row scores starts clean. The scored
// client is the embedder's shape: AutoReconnect(false), one connect, one
// close, and no reconnection anywhere.
func runOpenTimeoutScenario() openTimeoutRun {
	var run openTimeoutRun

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

	// The prime client: the stream the drop needs, on a client that will
	// not redial once the drop has reset it.
	p, err := opcua.NewClient(srv.endpoint,
		opcua.SecurityMode(ua.MessageSecurityModeNone),
		opcua.AutoReconnect(false),
		opcua.RequestTimeout(3*time.Second),
		opcua.DialTimeout(silentDialTimeout),
	)
	if err != nil {
		run.Rec.HarnessErr = fmt.Sprintf("constructing the prime client: %v", err)
		return run
	}
	if err := p.Connect(ctx); err != nil {
		run.Rec.HarnessErr = fmt.Sprintf("the prime client could not connect: %v", err)
		return run
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = p.Close(closeCtx)
		closeCancel()
	}()

	notifs := make(chan *opcua.PublishNotificationData, 32)
	sub, err := p.Subscribe(ctx, &opcua.SubscriptionParameters{Interval: 200 * time.Millisecond}, notifs)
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
	if why := waitOn("the prime client never left a Publish outstanding for the server to hold",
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

	// End the prime client and wait for its channel to be gone: the
	// teardown this row scores is the scored client's, and the baseline it
	// is counted from must not carry the prime's dispatcher when the scored
	// dial runs.
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = p.Close(closeCtx)
	closeCancel()
	if why := waitOn("the prime client's channel did not tear down when it was closed",
		func() bool { n, _ := dispatcherCount(); return n <= baseline }); why != "" {
		run.Rec.HarnessErr = why
		return run
	}

	// The scored client: one connect into the silence.
	c, err := opcua.NewClient(srv.endpoint,
		opcua.SecurityMode(ua.MessageSecurityModeNone),
		opcua.AutoReconnect(false),
		opcua.RequestTimeout(silentRequestTimeout),
		opcua.DialTimeout(silentDialTimeout),
	)
	if err != nil {
		run.Rec.HarnessErr = fmt.Sprintf("constructing the client: %v", err)
		return run
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = c.Close(closeCtx)
		closeCancel()
	}()

	start := time.Now()
	dialErr := c.Connect(ctx)
	run.OpenTook, run.OpenErr = time.Since(start), fmt.Sprint(dialErr)
	if dialErr == nil {
		run.Rec.HarnessErr = "the silent endpoint let the scored client connect, " +
			"so no open ever ran out its request timeout"
		return run
	}
	// The silence gate: only a connection that is held open while answering
	// nothing runs the open out to its request timeout.
	if run.OpenTook < silentRequestTimeout {
		run.Rec.HarnessErr = fmt.Sprintf("the scored client's connect failed in %s, less than "+
			"its %s request timeout, so the endpoint refused or ended the connection rather "+
			"than holding it silent: %v",
			run.OpenTook, silentRequestTimeout, dialErr)
		return run
	}
	// The other side of the silence gate: a connect that ran to its whole
	// dial timeout failed in its handshake, before any open reached the
	// silence, so no channel was ever created and no teardown was asked
	// of the client -- a run that cannot be scored, not a pass.
	if run.OpenTook >= silentDialTimeout {
		run.Rec.HarnessErr = fmt.Sprintf("the scored client's connect took %s, its whole dial "+
			"timeout, so it failed before the open reached the silence: %v",
			run.OpenTook, dialErr)
		return run
	}

	srv.snapshot(&run.Rec)
	return run
}
