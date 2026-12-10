//go:build conformance

// A notification the server sends in answer to a Publish after the
// subscription's keep-alive period reaches the application. OPC 10000-4
// §5.14.1.1 (f): "When the maximum keep-alive count is reached, a Publish
// request is de-queued and used to return a keep-alive Message." and (c):
// "Publish requests are normally queued to the Session as they are received,
// and one is de-queued and processed by a Subscription related to this
// Session for each publishing cycle, if there are Notifications to report."
// §7.32, on timeoutHint: "This timeout in milliseconds is used in the Client
// side Communication Stack to set the timeout on a per-call base." A client
// whose per-call timeout is the keep-alive period gives the Publish up at the
// instant the server is due to answer it, so any answer that arrives a little
// late - a slow link, a server that answers its keep-alive late - is dropped,
// and a notification in it is lost.
//
// The neighbouring rows.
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
// of it. The client's RequestTimeout is below the keep-alive period, so the
// keep-alive sets the client's Publish timeout. See harness.go.
//
// The row asserts the outcome: the notification in the late answer reached
// the application's own callback. It does not ask how long the client waits,
// only that it was still listening lateBy after it sent the Publish. The arm
// keys on an absence, because a dropped answer leaves no trace on the wire.
// The run records whether the client sent another Publish before the answer,
// which is the client giving the held one up, and prints it.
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
	// knownBug records that gopcua does not do this yet; the text is logged in
	// place of a failure. ../README.md says when to delete it.
	const knownBug = "the client times a Publish out at exactly the keep-alive period plus 250 ms, so it drops an answer the server sends a little later, and the notification in it is never delivered or republished"

	run := runLateKeepAliveAnswerScenario()

	if why := setupFailed(run.Post); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	delivered := slices.ContainsFunc(run.Post.Deliveries, func(d deliveryRecord) bool {
		return d.Seq == run.Post.HeldSeq
	})

	switch {
	case !delivered && knownBug != "":
		t.Logf("known bug: %s (the server answered the held Publish with notification %d after %s, "+
			"the keep-alive period being %s; the client sent %d Publish before the answer)",
			knownBug, run.Post.HeldSeq, lateBy, keepAlivePeriod, run.PublishesBeforeAnswer)
	case delivered && knownBug != "":
		t.Errorf("this now passes (notification %d, answered %s after its Publish arrived with a "+
			"keep-alive period of %s, reached the application) - delete the knownBug constant, "+
			"every arm that reads it, and anything only those arms used, in the commit that fixed it",
			run.Post.HeldSeq, lateBy, keepAlivePeriod)
	case delivered:
		t.Logf("notification %d, answered %s after its Publish arrived with a keep-alive period of "+
			"%s, reached the application's own callback", run.Post.HeldSeq, lateBy, keepAlivePeriod)
	default:
		t.Errorf("the server answered the held Publish with notification %d %s after it arrived, the "+
			"keep-alive period being %s, and it never reached the application within %s (the client "+
			"sent %d Publish before the answer)", run.Post.HeldSeq, lateBy, keepAlivePeriod,
			lateAnswerBound, run.PublishesBeforeAnswer)
	}
}

// lateKeepAliveRun is one run of this row's scenario. PublishesBeforeAnswer
// counts the Publish requests that arrived after the held one and before the
// answer: a client that gave the held Publish up sends another. Post is the
// record frozen once the notification arrived or the bound ran out, and
// Post.HarnessErr is a stage the scenario could not reach.
type lateKeepAliveRun struct {
	PublishesBeforeAnswer int
	Post                  runRecord
}

// runLateKeepAliveAnswerScenario drives the HeldPublishOnCommand server. It
// waits until the server holds a Publish, then answers that Publish with its
// withheld notification lateBy after it arrived.
func runLateKeepAliveAnswerScenario() lateKeepAliveRun {
	var run lateKeepAliveRun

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
		opcua.RequestTimeout(time.Second),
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
	sub, err := c.Subscribe(ctx, &opcua.SubscriptionParameters{Interval: publishInterval}, notifs)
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

	// The held Publish's arrival is taken when heldPublishSeq turns non-zero,
	// at most one poll after the server set it.
	heldAt, timedOut := pollUntil(10*time.Second, func() bool { return srv.rec.heldPublishSeq() != 0 })
	if timedOut {
		run.Post.HarnessErr = "the client never left a publish outstanding for the server to hold"
		return run
	}
	var held runRecord
	srv.snapshot(&held)

	time.Sleep(time.Until(heldAt.Add(lateBy)))

	var before runRecord
	srv.snapshot(&before)
	for _, r := range before.Requests[len(held.Requests):] {
		if r.Service == "PublishRequest" {
			run.PublishesBeforeAnswer++
		}
	}

	if !srv.answerOldestHeldPublishWithItsNotification() {
		run.Post.HarnessErr = "the scripted server was not holding the Publish to answer"
		return run
	}

	deadline := time.After(lateAnswerBound)
	for {
		srv.snapshot(&run.Post)
		if slices.ContainsFunc(run.Post.Deliveries, func(d deliveryRecord) bool { return d.Seq == run.Post.HeldSeq }) {
			return run
		}
		select {
		case <-deadline:
			return run
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// answerOldestHeldPublishWithItsNotification answers the first Publish the
// server is holding with the notification it withheld from it, the way a
// server de-queues the oldest queued Publish for a notification (§5.14.1.1
// (c)), and leaves any later held Publish held. It reports false when no
// Publish is held.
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

// pollUntil polls ok every 10 ms until it holds and returns the time it did,
// or reports true when timeout passes first.
func pollUntil(timeout time.Duration, ok func() bool) (time.Time, bool) {
	deadline := time.Now().Add(timeout)
	for !ok() {
		if time.Now().After(deadline) {
			return time.Time{}, true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return time.Now(), false
}
