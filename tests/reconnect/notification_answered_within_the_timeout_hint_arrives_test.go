//go:build conformance

// A notification the server sends in answer to a Publish whose own
// timeoutHint is still alive when the server comes to process it reaches
// the application. OPC 10000-4 §7.32: the timeoutHint "is used in the
// Client side Communication Stack to set the timeout on a per-call base",
// and the Server's duty with it is quoted verbatim: "The Server shall
// check the timeoutHint parameter of a Publish request before processing a
// Publish response. If the request timed out, a Bad_Timeout Service result
// is sent and another Publish request is used." and "The value of 0
// indicates no timeout." A client whose hint is the subscription's
// keep-alive period - the interval §5.14.1.1(f) has the server answer
// within, "When the maximum keep-alive count is reached, a Publish request
// is de-queued and used to return a keep-alive Message." - declares a
// deadline at the instant the server is due to answer, so the server's own
// check races the keep-alive: an answer the server was free to send a
// little late, §5.14.1.1(c) "one is de-queued and processed by a
// Subscription related to this Session for each publishing cycle", is
// refused per the client's own declaration and the notification in it is
// never delivered. No clause fixes the hint's value, and this row does not
// score one: only that the deadline the client itself declared does not
// run out before an answer a server may lawfully still send. The
// conformance units the neighbouring rows quote - Subscription Client
// Basic's "Supply a sufficient number of Publish requests to the Server
// so that Notifications can be sent whenever a publish timer expires" -
// speak to supplying Publish requests and not to the hint; none was found
// that names it.
//
// The neighbouring rows.
// notification_answered_after_the_keepalive_period_arrives_test.go holds
// the same late answer against a server that does not check the hint, so
// it scores the client's wait alone; this row's server is the one §7.32
// has, which checks, so the hint the client sent on the Publish is what
// decides whether the answer is processed at all. The two rows agree
// while hint and wait are one value in the client; they come apart the
// day a client waits past the answer but declares a hint that has run
// out, which that row cannot see and this one scores.
// data_resumes_after_late_bad_no_subscription_test.go owns the
// HeldPublishOnCommand option this row runs on, and answers the held
// Publish with a fault on the test's command; this row's answer is
// decided by the hint's own clock instead of the command's.
//
// The scripted server is the default one with the HeldPublishOnCommand
// option, answering by the held Publish's own timeoutHint: the server
// grants a keep-alive count of 10, so with a publishing interval of
// hintPublishInterval the keep-alive period is hintKeepAlivePeriod, and
// the scenario has the server process the stream's second Publish - the
// one carrying the withheld notification - hintLateBy after it arrived:
// past the keep-alive period, inside one and a half of it. The client's
// RequestTimeout is below the keep-alive period, so the keep-alive sets
// the hint the client sends. See harness.go.
//
// The row asserts the outcome: the notification in the answer the server
// processed reached the application's own callback. It does not score the
// hint's number, only that the client's own declared deadline was still
// alive at the answer; which side of the wire lost the notification is the
// fixture's own reading, printed for the failure and not keyed on, since
// a refused answer carries the fault and a dropped one leaves no trace on
// the wire either way.
//
// The reference stacks, as read and not run.
// Eclipse Milo at 5fe65addec870a49ff24b419cb811d094a919f81 passes: PublishingManager.java getTimeoutHint takes the larger of the
// keep-alive period and the request timeout, times the pending Publish
// count, times 1.5, so against this row's keep-alive its hint is at least
// one and a half keep-alive periods.
// open62541 at 1deeb501d5173e337b9bf16d94598d8164b123ab passes:
// src/client/ua_client_subscriptions.c line 1929 gives every Publish a
// timeoutHint of ten minutes. No stack read fails it.

package reconnect

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

const (
	// hintPublishInterval times the scripted server's revised keep-alive
	// count of 10 is the keep-alive period the hint is scored against.
	hintPublishInterval = 400 * time.Millisecond
	hintKeepAlivePeriod = 10 * hintPublishInterval
	// hintLateBy is when the server processes the held Publish, measured
	// from its arrival: a quarter of the keep-alive period late.
	hintLateBy = hintKeepAlivePeriod * 5 / 4
	// hintAnswerBound is how long the row waits after the server has
	// processed the held Publish for the notification to reach the
	// application.
	hintAnswerBound = 2 * time.Second
)

// hintCheckedRun is one run of this row's scenario: the wire and the
// deliveries the harness records, plus the one fact of the answer that is
// this row's own construction. HintExpired says the server found the
// Publish's own timeoutHint run out when it came to process the answer,
// so it refused the answer with Bad_Timeout rather than sending the
// notification. The arm keys on the delivery and not on this; it only
// says which side of the wire the run lost the notification on.
type hintCheckedRun struct {
	runRecord
	HintExpired bool
}

func TestNotificationAnsweredWithinTheTimeoutHintArrives(t *testing.T) {
	// gopcua passes this since the timeoutHint its Publish carries is the
	// one and a half keep-alive periods it also waits.

	run := runHintCheckedAnswerScenario()

	if why := setupFailed(run.runRecord); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	switch {
	case heldDelivered(run.runRecord):
		t.Logf("notification %d, processed %s after its Publish arrived with a keep-alive period of "+
			"%s and inside the Publish's own timeoutHint, reached the application's own callback",
			run.HeldSeq, hintLateBy, hintKeepAlivePeriod)
	case run.HintExpired:
		t.Errorf("the server came to process the held Publish %s after it arrived, the keep-alive "+
			"period being %s, and the Publish's own timeoutHint had run out by then, so the server "+
			"refused the answer with Bad_Timeout and the notification in it never reached the "+
			"application within %s",
			hintLateBy, hintKeepAlivePeriod, hintAnswerBound)
	default:
		t.Errorf("the server processed the held Publish %s after it arrived, the keep-alive period "+
			"being %s, inside the Publish's own timeoutHint, and the notification in it never "+
			"reached the application within %s, so the client was no longer listening when the "+
			"answer arrived",
			hintLateBy, hintKeepAlivePeriod, hintAnswerBound)
	}
}

// runHintCheckedAnswerScenario drives the HeldPublishOnCommand server. It
// waits until the server holds a Publish, then has the server process
// that Publish hintLateBy after it arrived, by its own timeoutHint: the
// notification it withheld, or Bad_Timeout if the hint has run out. The
// record is frozen once the notification arrived or the bound ran out;
// HarnessErr is a stage the scenario could not reach.
func runHintCheckedAnswerScenario() hintCheckedRun {
	var run hintCheckedRun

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
	sub, err := c.Subscribe(ctx, &opcua.SubscriptionParameters{Interval: hintPublishInterval}, notifs)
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

	time.Sleep(hintLateBy)

	answered, expired := srv.answerOldestHeldPublishByItsHint()
	if !answered {
		run.HarnessErr = "the scripted server was not holding the Publish to answer"
		return run
	}
	run.HintExpired = expired

	deadline := time.After(hintAnswerBound)
	for {
		srv.snapshot(&run.runRecord)
		if heldDelivered(run.runRecord) {
			return run
		}
		select {
		case <-deadline:
			return run
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// answerOldestHeldPublishByItsHint answers the oldest Publish the server
// is holding the way §7.32 has a server answer one: with the notification
// it withheld, if the timeoutHint the Publish carried has not run out by
// the server's own clock, and with a Bad_Timeout ServiceFault if it has -
// "The Server shall check the timeoutHint parameter of a Publish request
// before processing a Publish response. If the request timed out, a
// Bad_Timeout Service result is sent and another Publish request is
// used." A hint of 0 means no timeout and never expires, and it reports
// the answer as (answered, expired), or (false, false) when no Publish is
// held. It leaves any later held Publish held.
func (s *server) answerOldestHeldPublishByItsHint() (answered, expired bool) {
	s.heldMu.Lock()
	if len(s.held) == 0 {
		s.heldMu.Unlock()
		return false, false
	}
	hp := s.held[0]
	s.held = s.held[1:]
	s.heldMu.Unlock()
	if hp.hint != 0 && time.Since(hp.arrived) > time.Duration(hp.hint)*time.Millisecond {
		hp.send(newServiceFault(hp.handle, ua.StatusBadTimeout))
		return true, true
	}
	hp.send(newPublishResponse(hp.handle, s.rec.heldPublishSeq(), s.available()))
	return true, false
}
