//go:build conformance

// A notification the server sends in answer to a Publish after the
// subscription's keep-alive period reaches the application. OPC 10000-4
// §5.14.1.1 (f): "When the maximum keep-alive count is reached, a Publish
// request is de-queued and used to return a keep-alive Message." and (c):
// "Publish requests are normally queued to the Session as they are received,
// and one is de-queued and processed by a Subscription related to this
// Session for each publishing cycle, if there are Notifications to report."
// §7.32, on timeoutHint: "This timeout in milliseconds is used in the Client
// side Communication Stack to set the timeout on a per-call base." and "The
// Server shall check the timeoutHint parameter of a Publish request before
// processing a Publish response. If the request timed out, a Bad_Timeout
// Service result is sent and another Publish request is used." A client whose
// timeout is the keep-alive period makes the keep-alive race the server's own
// hint check, and gives the Publish up at the instant the server is due to
// answer it, so an answer that arrives a little late is dropped and a
// notification in it is lost. A field PLC that granted a 300 s keep-alive
// answered idle Publishes 309 to 314 s after they were sent.
//
// The neighbouring rows.
// notification_answered_within_the_timeout_hint_arrives_test.go answers the
// same late Publish from a server that checks the Publish's timeoutHint, so
// it scores the hint the client declares as well as how long it waits.
// data_resumes_after_late_bad_no_subscription_test.go also answers a held
// Publish on command, with a ServiceFault; this row answers it with a
// notification, and times the answer against the keep-alive period instead
// of against the application's own calls.
//
// The scripted server is the default one with the HeldPublishOnCommand
// option. It grants a keep-alive count of 10, so with a publishing interval
// of publishInterval the keep-alive period is keepAlivePeriod. The server
// holds the stream's second Publish, which carries the withheld
// notification, and the scenario answers that Publish with the notification
// lateBy after it arrived: past the keep-alive period, inside one and a half
// of it. Against a client whose timeoutHint is one and a half keep-alive
// periods that answer is inside the hint, so the scored run is one a
// conforming server produces. The client's RequestTimeout is below the
// keep-alive period, so the keep-alive sets the client's Publish timeout.
// See harness.go.
//
// The row asserts the outcome: the notification in the late answer reached
// the application's own callback. It does not ask how long the client waits,
// only that it was still listening lateBy after it sent the Publish. The arm
// keys on an absence, because a dropped answer leaves no trace on the wire.
//
// The reference stacks, as read and not run.
// Eclipse Milo at 5fe65addec870a49ff24b419cb811d094a919f81 passes:
// PublishingManager.java getTimeoutHint (lines 1934-1970) takes the larger of
// the keep-alive period and the request timeout, times the pending Publish
// count, times 1.5.
// open62541 at 1deeb501d5173e337b9bf16d94598d8164b123ab passes:
// src/client/ua_client_subscriptions.c line 1929 gives every Publish a
// timeoutHint of ten minutes. No stack read fails it.

package reconnect

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

const (
	// publishInterval times the scripted server's revised keep-alive count of
	// 10 is the keep-alive period.
	publishInterval = 400 * time.Millisecond
	keepAlivePeriod = 10 * publishInterval
	// lateBy is when the server answers the held Publish, measured from its
	// arrival: a quarter of the keep-alive period late.
	lateBy = keepAlivePeriod * 5 / 4
	// lateAnswerBound is how long the row waits after the answer for the
	// notification to reach the application.
	lateAnswerBound = 2 * time.Second
)

func TestNotificationAnsweredAfterTheKeepAlivePeriodArrives(t *testing.T) {
	// gopcua passes this since its Publish timeout outlasts the keep-alive
	// period.

	run := runLateKeepAliveAnswerScenario()

	if why := setupFailed(run); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	switch {
	case heldDelivered(run):
		t.Logf("notification %d, answered %s after its Publish arrived with a keep-alive period of "+
			"%s, reached the application's own callback", run.HeldSeq, lateBy, keepAlivePeriod)
	default:
		t.Errorf("the server answered the held Publish with notification %d %s after it arrived, the "+
			"keep-alive period being %s, and it never reached the application within %s",
			run.HeldSeq, lateBy, keepAlivePeriod, lateAnswerBound)
	}
}

// heldDelivered reports whether the notification the server withheld reached
// the application's own callback.
func heldDelivered(run runRecord) bool {
	return slices.ContainsFunc(run.Deliveries, func(d deliveryRecord) bool { return d.Seq == run.HeldSeq })
}

// runLateKeepAliveAnswerScenario drives the HeldPublishOnCommand server. It
// waits until the server holds a Publish, then answers that Publish with its
// withheld notification lateBy later. The record is frozen once the
// notification arrived or the bound ran out; HarnessErr is a stage the
// scenario could not reach.
func runLateKeepAliveAnswerScenario() runRecord {
	var run runRecord

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := newServer(ctx, runOptions{HeldPublishOnCommand: true})
	if err != nil {
		run.HarnessErr = fmt.Sprintf("the scripted server could not start: %v", err)
		return run
	}
	defer func() { srv.ln.Close() }()

	c, err := opcua.NewClient(srv.endpoint,
		opcua.SecurityMode(ua.MessageSecurityModeNone),
		opcua.AutoReconnect(true),
		opcua.ReconnectInterval(100*time.Millisecond),
		opcua.RequestTimeout(time.Second),
		opcua.DialTimeout(3*time.Second),
	)
	if err != nil {
		run.HarnessErr = fmt.Sprintf("constructing the client: %v", err)
		return run
	}
	if err := c.Connect(ctx); err != nil {
		run.HarnessErr = fmt.Sprintf("the initial connect failed: %v", err)
		return run
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = c.Close(closeCtx)
		closeCancel()
	}()

	notifs := make(chan *opcua.PublishNotificationData, 32)
	sub, err := c.Subscribe(ctx, &opcua.SubscriptionParameters{Interval: publishInterval}, notifs)
	if err != nil {
		run.HarnessErr = fmt.Sprintf("subscribing: %v", err)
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
		run.HarnessErr = fmt.Sprintf("monitoring the item: %v", err)
		return run
	}

	if why := waitOn("the client never left a publish outstanding for the server to hold",
		func() bool { return srv.rec.heldPublishSeq() != 0 }); why != "" {
		run.HarnessErr = why
		return run
	}

	time.Sleep(lateBy)

	if !srv.answerOldestHeldPublishWithItsNotification() {
		run.HarnessErr = "the scripted server was not holding the Publish to answer"
		return run
	}

	deadline := time.After(lateAnswerBound)
	for {
		srv.snapshot(&run)
		if heldDelivered(run) {
			return run
		}
		select {
		case <-deadline:
			return run
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// answerOldestHeldPublishWithItsNotification answers the oldest held Publish
// with its withheld notification, or reports false when none is held.
func (s *server) answerOldestHeldPublishWithItsNotification() bool {
	s.heldMu.Lock()
	if len(s.held) == 0 {
		s.heldMu.Unlock()
		return false
	}
	hp := s.held[0]
	s.held = s.held[1:]
	s.heldMu.Unlock()
	hp.send(newPublishResponse(hp.handle, s.rec.heldPublishSeq(), s.available()))
	return true
}
