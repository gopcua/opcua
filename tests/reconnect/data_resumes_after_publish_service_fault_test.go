//go:build conformance

// A client whose Publish is answered with a ServiceFault keeps supplying
// Publish requests, so its subscription goes on receiving notifications.
// Conformance units 744/2284, Subscription Client Basic: the client shall
// "Supply a sufficient number of Publish requests to the Server so that
// Notifications can be sent whenever a publish timer expires." OPC 10000-4
// §7.34: "The ServiceFault parameter shall be returned instead of the
// Service response message when the serviceResult is a StatusCode with
// Severity Bad." §5.3: "A bad code is returned in serviceResult if the
// Service itself failed." The fault answers the one Publish that drew it;
// nothing in the clauses tells the client to stop publishing on it.
//
// The neighbouring rows.
// data_resumes_after_late_bad_no_subscription_test.go answers the held
// Publish with Bad_NoSubscription after the application replaced its
// subscription, a status gopcua names and handles on its own; this row
// answers it with Bad_ResourceUnavailable, a status gopcua does not name.
// ../securechannel/service_fault_leaves_the_channel_open_test.go scores that
// a faulted Read leaves the channel open; this row scores what the publish
// loop does on that open channel after a faulted Publish.
//
// The scripted server is the default one with the HeldPublishOnCommand
// option and no delete: the server holds the stream's second Publish, and
// the scenario commands its answer, a ServiceFault carrying
// Bad_ResourceUnavailable, after which the server answers every later
// Publish with fresh data. The scenario is this row's own, because
// runScenario's shape is the drop's. See harness.go.
//
// The row asserts the outcome: a notification the server created after the
// fault reached the application's own callback within publishFaultBound. It
// does not ask how the client gets there - an immediate Publish, one after a
// backoff, or a reconnect. The arm keys on an absence, no fresh notification,
// because a parked publish loop leaves no presence on the wire; the setup
// waits for a live stream and a held Publish before the fault and checks the
// fault went onto the connection, so the client has reached the stimulus.
// The client's RequestTimeout outlasts the bound, so a client that never saw
// the fault cannot time the held Publish out and pass.
//
// The reference stacks, as read and not run.
// open62541 at 1deeb501d5173e337b9bf16d94598d8164b123ab passes:
// src/client/ua_client.c lines 596-600 and 619 decode a ServiceFault into the
// Publish response, src/client/ua_client_subscriptions.c returns for it at
// lines 1750-1755 because it names no known subscription, and the response
// callback refills at lines 1852-1853.
// Eclipse Milo at 5fe65addec870a49ff24b419cb811d094a919f81 passes:
// PublishingManager.java handlePublishFailure (line 1128) refills on any
// status it does not name, at lines 1230-1231. No stack read fails it.

package reconnect

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

// publishFaultBound is how long the row waits, after the server has answered
// the held Publish with the fault, for a notification the server created
// after it. The server paces every answer publishPacing, so a client that
// publishes again at once is answered within one pacing; the bound is fifteen
// pacings, room for a client that backs off before retrying, and a parked
// loop sends nothing however long the row waits.
const publishFaultBound = 3 * time.Second

// publishFaultStatus is the status the held Publish is faulted with: Bad, so
// it travels as a ServiceFault, and outside the statuses that mean the
// channel or the session is gone, so the fault is the answer to one Publish.
var publishFaultStatus = ua.StatusBadResourceUnavailable

func TestDataResumesAfterPublishServiceFault(t *testing.T) {
	// knownBug records that gopcua does not do this yet; the text is logged in
	// place of a failure. ../README.md says when to delete it.
	const knownBug = "a Publish answered with a ServiceFault that does not mean the channel or session is gone pauses the publish loop, and only a reconnect or a new Subscribe resumes it, so the client stays Connected and never publishes again"

	faulted, post := runPublishServiceFaultScenario()

	if why := setupFailed(post); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}
	if post.FaultsSent == 0 {
		t.Fatalf("could not set the test up: the scripted server did not get the ServiceFault " +
			"onto the connection")
	}

	fresh := freshDeliveriesAfterFault(faulted, post)
	published := publishesAfterFault(faulted, post)

	switch {
	case len(fresh) == 0 && published == 0 && knownBug != "":
		t.Logf("known bug: %s (the client sent %d Publish after the held one was faulted with "+
			"%s, and no notification created after the fault reached the application within %s)",
			knownBug, published, publishFaultStatus, publishFaultBound)
	case len(fresh) == 0 && knownBug != "":
		t.Errorf("the client sent %d Publish after the held one was faulted with %s, but no "+
			"notification created after the fault reached the application within %s; the "+
			"knownBug constant does not describe this", published, publishFaultStatus, publishFaultBound)
	case len(fresh) > 0 && knownBug != "":
		t.Errorf("this now passes (notifications %v, created after the held Publish was faulted "+
			"with %s, reached the application) - delete the knownBug constant, every arm that "+
			"reads it, and anything only those arms used, in the commit that fixed it",
			fresh, publishFaultStatus)
	case len(fresh) > 0:
		t.Logf("notifications %v, created after the held Publish was faulted with %s, reached the "+
			"application's own callback (the client sent %d Publish after the fault)",
			fresh, publishFaultStatus, published)
	default:
		t.Errorf("the server answered the held Publish with a ServiceFault carrying %s, and the "+
			"client sent %d Publish after it, but no notification created after the fault reached "+
			"the application within %s (%d reached it in all, none above sequence %d)",
			publishFaultStatus, published, publishFaultBound, len(post.Deliveries), faulted.LastSeq)
	}
}

// runPublishServiceFaultScenario drives the HeldPublishOnCommand server. It
// waits until the stream is live and one Publish is held, then commands that
// Publish's ServiceFault. faulted is the record frozen the moment the fault
// was commanded, and post the same frozen once a fresh notification arrived
// or the bound ran out. post.HarnessErr is a stage the scenario could not
// reach.
func runPublishServiceFaultScenario() (faulted, post runRecord) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := newServer(ctx, runOptions{HeldPublishOnCommand: true})
	if err != nil {
		post.HarnessErr = fmt.Sprintf("the scripted server could not start: %v", err)
		return faulted, post
	}
	defer func() { srv.ln.Close() }()

	c, err := opcua.NewClient(srv.endpoint,
		opcua.SecurityMode(ua.MessageSecurityModeNone),
		opcua.AutoReconnect(true),
		opcua.ReconnectInterval(100*time.Millisecond),
		opcua.RequestTimeout(10*time.Second),
		opcua.DialTimeout(3*time.Second),
	)
	if err != nil {
		post.HarnessErr = fmt.Sprintf("constructing the client: %v", err)
		return faulted, post
	}
	if err := c.Connect(ctx); err != nil {
		post.HarnessErr = fmt.Sprintf("the initial connect failed: %v", err)
		return faulted, post
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = c.Close(closeCtx)
		closeCancel()
	}()

	notifs := make(chan *opcua.PublishNotificationData, 32)
	sub, err := c.Subscribe(ctx, &opcua.SubscriptionParameters{Interval: 200 * time.Millisecond}, notifs)
	if err != nil {
		post.HarnessErr = fmt.Sprintf("subscribing: %v", err)
		return faulted, post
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
		post.HarnessErr = fmt.Sprintf("monitoring the item: %v", err)
		return faulted, post
	}

	if why := waitOn("no notification reached the application before the fault",
		func() bool { return srv.rec.deliveryCount() > 0 }); why != "" {
		post.HarnessErr = why
		return faulted, post
	}
	if why := waitOn("the client never left a publish outstanding for the server to hold",
		func() bool { return srv.rec.heldPublishSeq() != 0 }); why != "" {
		post.HarnessErr = why
		return faulted, post
	}

	srv.snapshot(&faulted)

	// heldPublishSeq is set before serve captures the held Publish, so the
	// answer is retried until there is one to answer.
	if why := waitOn("the scripted server was not holding the Publish to answer",
		func() bool { return srv.answerHeldPublish(publishFaultStatus) }); why != "" {
		post.HarnessErr = why
		return faulted, post
	}

	deadline := time.After(publishFaultBound)
	for {
		srv.snapshot(&post)
		if len(freshDeliveriesAfterFault(faulted, post)) > 0 {
			return faulted, post
		}
		select {
		case <-deadline:
			return faulted, post
		case <-time.After(20 * time.Millisecond):
		}
	}
}
