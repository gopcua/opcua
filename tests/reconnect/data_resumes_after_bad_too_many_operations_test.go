//go:build conformance

// A client whose Publish is answered with a service fault whose status leaves
// the Session and the channel usable keeps supplying Publish requests, so
// notifications keep reaching the application. Conformance units 744/2284,
// Subscription Client Basic: the client shall "Supply a sufficient number of
// Publish requests to the Server so that Notifications can be sent whenever a
// publish timer expires." OPC 10000-4 §5.3: "A bad code is returned in
// serviceResult if the Service itself failed. In this case, a ServiceFault
// shall be returned instead of the Service response message" -- the fault is
// the server's answer to the one request that drew it -- and the same clause
// continues: "a Client shall expect other common StatusCodes defined in
// Table 178 and Table 179", whose Bad_TooManyOperations is "The request could
// not be processed because it specified too many operations" (Table 178).
// None of that takes the Session or the channel away, and §5.14.5.1 has the
// client issue a Publish "immediately after receiving a Publish response", so
// a client that parks its publish loop on such a fault abandons a Session the
// server has left open with only an unrelated Subscribe or reconnect to
// restart the loop.
//
// The neighbouring rows.
// data_resumes_after_late_bad_no_subscription_test.go scores a fault of the
// same shape whose Bad_NoSubscription (OPC 10000-4 §5.14.5.3, Table 90: "There
// is no Subscription available for this session") does mean the subscription
// is gone, so pausing is the answer the replacement's own Subscribe resumes;
// this row's fault means nothing is gone and nothing resumes the loop but the
// loop itself. publish_resumes_when_republish_loop_ends_test.go counts the
// Publishes after a Republish loop ends; this row counts them after a faulted
// Publish, as that one does after its own stimulus.
//
// The scripted server is the default one with the HeldPublishOnCommand
// option: the server holds the stream's second Publish and this row commands
// its answer, a ServiceFault carrying Bad_TooManyOperations, with nothing
// deleted, no drop commanded and no replacement built - the run is this row's
// own, because runScenario's shape is the drop's. See harness.go.
//
// The row asserts the outcome: a notification the server created after the
// fault reached the application's own callback within serviceFaultBound. It
// does not ask how the client supplies Publishes - one at a time, a counter,
// a chain, or a reconnect that ends by resuming the loop - only that
// notifications arrive again. The arm keys on an absence, no notification
// after the fault, because a parked loop leaves no presence on the wire, and
// the setup checks make sure the client reached the stimulus first;
// ../README.md's paragraph on keying an arm on an absence is the rule this
// follows.
//
// The reference stacks, as read and not run.
// open62541 at 48ce546d80e6432d236a7a28b90d09bfa1f21386 passes:
// src/client/ua_client_subscriptions.c counts the answer against the
// outstanding Publishes whatever its status (line 1722), logs one it does not
// recognize and returns (the catch-all at line 1793), and
// processPublishResponseAsync refills while any subscription exists (line
// 1866). Eclipse Milo at c0a059954d8c75a15f343aa85d7a34642f63e46b passes:
// PublishingManager.java handlePublishFailure ends in an else that calls
// maybeSendPublishRequests() for every status it does not name (lines
// 1221-1223). node-opcua at e2118a4228316e89d3b8992105c49136dd794030 passes:
// client_publish_engine.ts internalSendPublishRequest leaves the refill
// armed for any error its named statuses do not match and re-sends while
// subscriptions are active (lines 385-393). UA-.NETStandard and asyncua were
// not read.

package reconnect

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

// serviceFaultBound is how long the row waits, after the server has answered
// the held Publish with a ServiceFault, for a notification the server created
// after that answer. A client that does not park pauses its own retry for one
// second and the server paces every answer publishPacing, so the honest wait
// is one retry pause plus one pacing plus scheduling; the bound is several
// seconds of grace on top, which covers a loaded machine without giving a
// parked loop anywhere to hide: a parked loop sends nothing however long the
// row waits.
const serviceFaultBound = 5 * time.Second

func TestDataResumesAfterBadTooManyOperations(t *testing.T) {
	run := runServiceFaultScenario(ua.StatusBadTooManyOperations)

	if why := setupFailed(run.Post); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	fresh := freshDeliveriesAfterServiceFault(run)
	published := publishesAfterServiceFault(run)

	switch {
	case len(fresh) > 0:
		t.Logf("notifications %v, created after the held Publish was answered with a "+
			"Bad_TooManyOperations ServiceFault, reached the application's own callback "+
			"(the client sent %d Publish after the fault was commanded)", fresh, published)
	default:
		t.Errorf("the server answered the held Publish with a Bad_TooManyOperations "+
			"ServiceFault that left the Session and the channel usable, and the client "+
			"sent %d Publish after the fault was commanded, but no notification the "+
			"server created after the fault reached the application within %s "+
			"(%d reached it in all, none above sequence %d)",
			published, serviceFaultBound, len(run.Post.Deliveries), run.Faulted.LastSeq)
	}
}

// serviceFaultRun is one run of this row's scenario. Faulted is the wire and
// the deliveries frozen the moment the fault was commanded, and Post the
// same frozen after the bound. Everything past Faulted's request log and
// sequence counter is the client's own doing after the fault reached it.
type serviceFaultRun struct {
	Faulted runRecord
	Post    runRecord
}

// freshDeliveriesAfterServiceFault is the sequence numbers the application's
// own callback received that the server created after the fault was
// commanded. The server creates a notification only in answer to a Publish,
// so a delivery above Faulted's LastSeq is data a Publish after the fault
// carried back: the server held its one outstanding notification back and
// answered the Publish carrying it with the fault instead, so nothing below
// that line can have arrived after the fault at all.
func freshDeliveriesAfterServiceFault(run serviceFaultRun) []uint32 {
	var out []uint32
	for _, d := range run.Post.Deliveries {
		if d.Seq > run.Faulted.LastSeq {
			out = append(out, d.Seq)
		}
	}
	return out
}

// publishesAfterServiceFault counts the Publish requests the client sent
// after the fault was commanded. Faulted is frozen at that moment, so
// everything past its request log is the client's own doing after the fault
// reached it.
func publishesAfterServiceFault(run serviceFaultRun) int {
	n := 0
	for _, r := range run.Post.Requests[len(run.Faulted.Requests):] {
		if r.Service == "PublishRequest" {
			n++
		}
	}
	return n
}

// runServiceFaultScenario drives the HeldPublishOnCommand server. It waits
// until the stream is live and one Publish is held, then commands that
// Publish's answer with a ServiceFault carrying status - and nothing else:
// no delete, no replacement, no drop, so nothing but the client's own
// publish loop can start the stream again, which is the separation from
// data_resumes_after_late_bad_no_subscription_test.go this row scores.
func runServiceFaultScenario(status ua.StatusCode) serviceFaultRun {
	var run serviceFaultRun

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := newServer(ctx, runOptions{HeldPublishOnCommand: true})
	if err != nil {
		run.Post.HarnessErr = fmt.Sprintf("the scripted server could not start: %v", err)
		return run
	}
	defer func() { srv.ln.Close() }()

	c, err := opcua.NewClient(srv.endpoint,
		opcua.SecurityMode(ua.MessageSecurityModeNone),
		opcua.AutoReconnect(true),
		opcua.ReconnectInterval(100*time.Millisecond),
		opcua.RequestTimeout(3*time.Second),
		opcua.DialTimeout(3*time.Second),
	)
	if err != nil {
		run.Post.HarnessErr = fmt.Sprintf("constructing the client: %v", err)
		return run
	}
	if err := c.Connect(ctx); err != nil {
		run.Post.HarnessErr = fmt.Sprintf("the initial connect failed: %v", err)
		return run
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = c.Close(closeCtx)
		closeCancel()
	}()

	notifs := make(chan *opcua.PublishNotificationData, 32)
	params := &opcua.SubscriptionParameters{Interval: 200 * time.Millisecond}
	sub, err := c.Subscribe(ctx, params, notifs)
	if err != nil {
		run.Post.HarnessErr = fmt.Sprintf("subscribing: %v", err)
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
		run.Post.HarnessErr = fmt.Sprintf("monitoring the item: %v", err)
		return run
	}

	// Wait until the stream is live and one Publish is held: the publish
	// loop is then blocked on that Publish, so the fault the scenario is
	// about to command is the next thing that reaches it.
	if why := waitOn("no notification reached the application before the fault",
		func() bool { return srv.rec.deliveryCount() > 0 }); why != "" {
		run.Post.HarnessErr = why
		return run
	}
	if why := waitOn("the client never left a publish outstanding for the server to hold",
		func() bool { return srv.rec.heldPublishSeq() != 0 }); why != "" {
		run.Post.HarnessErr = why
		return run
	}

	// The freeze the counts and the deliveries are read from: everything
	// past it happened after the fault was commanded.
	srv.snapshot(&run.Faulted)

	if !srv.answerHeldPublish(status) {
		run.Post.HarnessErr = "the scripted server was not holding the Publish to answer"
		return run
	}

	deadline := time.After(serviceFaultBound)
	for {
		srv.snapshot(&run.Post)
		if len(freshDeliveriesAfterServiceFault(run)) > 0 {
			break
		}
		select {
		case <-deadline:
			// the bound is up: Post is what the client did with it
			return run
		case <-time.After(20 * time.Millisecond):
		}
	}
	// A grace period, so the Publishes the client sent while the row was
	// noticing the delivery are recorded in Post too.
	time.Sleep(300 * time.Millisecond)
	srv.snapshot(&run.Post)
	return run
}
