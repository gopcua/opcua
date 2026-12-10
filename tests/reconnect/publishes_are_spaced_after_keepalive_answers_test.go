//go:build conformance

// A client that has just been answered with a keep-alive does not send its
// next Publish at network speed: the row bounds its request rate by the
// revised publishing interval it negotiated. No clause in OPC 10000-4 sets
// that bound, and §5.14.5.1 allows the opposite — "In many cases, the Client
// may wish to issue a Publish request immediately after creating a
// Subscription, and thereafter, immediately after receiving a Publish
// response" — because the same clause makes the server carry the rate: "It is
// expected that the Publish requests are queued in the Server", and
// §5.14.1.1(c) makes queueing a rate — "Publish requests are normally queued
// to the Session as they are received, and one is de-queued and processed by
// a Subscription related to this Session for each publishing cycle, if there
// are Notifications to report" — so a conforming server answers at most once
// per publishing cycle however fast the client asks. The row's server answers
// every Publish the moment it arrives, with a keep-alive ("Each keep-alive
// Message is a response to a Publish request in which the notificationMessage
// parameter does not contain any Notifications", §5.14.1.1(f)), which
// §5.14.1.1 has the client prepared for — "A Client shall be prepared for
// receiving Publish responses for a Subscription more frequently than the
// corresponding publishing interval" — and the client's own rate is then the
// only brake on the stream. The bound the row asserts is the client's own
// contract, the way retry_delay_after_failed_open_test.go's is, and no
// conformance unit sets one: Subscription Client Basic asks for enough
// Publish requests ("Supply a sufficient number of Publish requests to
// the Server so that Notifications can be sent whenever a publish timer
// expires") and Subscription Client Publish Multiple asks for more, never
// for fewer, and Subscription PublishRequest Queue Overflow is a server's
// unit — Bad_TooManyPublishRequests, the feedback the row's server never
// gives. What the bound derives from is the
// publishing interval's own meaning: "The publishing interval of a
// Subscription defines the cyclic rate at which the Subscription executes.
// Each time it executes, it attempts to send a NotificationMessage to the
// Client" (§5.14.1.1(b)). After an answer with no data, nothing can be sent
// before the Subscription's next publishing cycle, so Publish requests spaced
// closer than a fraction of the interval cannot return data sooner — and
// §5.14.2.2's revisedPublishingInterval, "The actual publishing interval that
// the Server will use", is the one number the client holds for that.
//
// The other row that scores when the client acts is
// retry_delay_after_failed_open_test.go, which times reconnection attempts
// against the configured ReconnectInterval; this one times Publish requests
// against the revised publishing interval, a rate the client negotiated
// rather than a setting it was given. Three rows count Publish requests:
// publish_resumes_when_republish_loop_ends_test.go after a Republish loop
// ends, data_resumes_after_late_bad_no_subscription_test.go after a held
// Publish is answered, and data_resumes_on_recreated_subscription_test.go
// after the drop; all count them for presence, and none scores how many a
// steady stream carries.
//
// The scripted server is the default one with the AnswersPublishesAtOnce
// option, which this row owns. Nothing is monitored on the subscription, so
// the Publish arm answers every Publish with a keep-alive, and the option has
// it answer at once rather than publishPacing later. The scenario is this
// row's own, because runScenario's shape is the drop's: nothing is lost here
// and nothing recovers, and the row scores a steady stream. See harness.go.
//
// The row asserts the count: no more than maxPublishesPerInterval Publish
// requests per revised publishing interval, counted from the subscription's
// own CreateSubscription to the end of the window. A client that spaces
// requests by a tenth of the revised interval sends about ten per interval
// and passes with margin; a client that re-sends on every answer sends
// thousands per window, measured in this window. A machine starved hard
// enough can push an unpaced client under the bound, so the deletion
// arm's verdict below is only trustworthy on a run that was not starved. It
// does not score the requests sent before any subscription exists, when there
// is no revised publishing interval to derive a floor from; it does not score
// what the answers carried, which is the fixture's own keep-alive arm; and it
// does not prefer any pacing design, only the outcome: any client under the
// bound passes. The arm keys on a presence, the count above the bound, and
// two liveness gates keep a silent client out of the passing arm, because a
// parked loop satisfies any ceiling by sending nothing: the scenario declines
// a stream that was never live, and one that had stopped before the window
// closed.
//
// The reference stacks, as read and not run. Both would fail this row against
// this fixture, for the same reason unpatched gopcua does, and neither is a
// reason to drop it, the way retry_delay_after_failed_open_test.go keeps its
// own two: the request rate is the client library's own — the application
// owns no publish loop — so a stack that re-sends on every answer carries the
// spin this row scores, and failing it is that stack's defect rather than a
// disagreement about the bound. open62541 at
// 0c32c81a0222e6334958570edd366a6b9193bf7e keeps a fixed pool of outstanding
// Publish requests (src/client/ua_client_subscriptions.c,
// __Client_Subscriptions_backgroundPublish, refilled by
// processPublishResponseAsync on every response; the pool's default is 10,
// plugins/ua_config_default.c) and spaces nothing by the publishing interval;
// its Bad_TooManyPublishRequests arm shrinks the pool, which is the
// server-feedback brake §5.14.5.1 describes and this server never applies.
// Eclipse Milo at 2df808e8be65a9ef54343f05de521637f772e463 fills a pipeline of
// min(subscriptions + 1, maxPendingPublishRequests) and refills it on every
// response (PublishingManager.java, maybeSendPublishRequests and
// releasePendingPublish, the depth from getMaxPendingPublishes); a keep-alive
// response takes the same path as a data one, so this server spins it too.
// node-opcua, UA-.NETStandard and asyncua were not read.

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
	// publishingInterval is the interval the scenario asks for. The
	// CreateSubscription arm echoes the request, so it is also the revised
	// publishing interval the bound derives from.
	publishingInterval = 100 * time.Millisecond

	// scoredWindow is how long the scenario waits before freezing the wire.
	// It holds a whole number of publishing intervals, because the bound is
	// counted by the interval.
	scoredWindow = 3 * time.Second

	// maxPublishesPerInterval is the most Publish requests the row allows
	// per revised publishing interval. A client that spaces requests by a
	// tenth of the interval sends about ten per interval and holds it with
	// margin; a client that re-sends on every answer sends thousands per
	// window. Any spacing of a twentieth of the interval or slower passes.
	maxPublishesPerInterval = 20
)

// A tripwire, not a check: all of it is constants, so a scoredWindow
// shortened below one publishing interval fails the build rather than a
// run. Below one interval, int(scoredWindow/publishingInterval) would be
// zero, and the count below divides by it.
const _ = uint64(scoredWindow - publishingInterval)

func TestPublishesAreSpacedAfterKeepaliveAnswers(t *testing.T) {
	// knownBug records that gopcua does not do this yet; the text is logged
	// in place of a failure. ../README.md says when to delete it. It links
	// no issue because none has been filed upstream yet.
	const knownBug = "the publish loop sends its next Publish the moment the previous answer arrives, so a server that answers every Publish at once with a keep-alive sets the client's request rate, and the loop spins at network speed"

	run := runImmediateKeepaliveScenario()

	if why := setupFailed(run); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}
	if why := keepaliveStreamSetupFailed(run); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	boundary := subscriptionBoundary(run)
	published := publishesAfter(run, boundary)
	bound := maxPublishesPerInterval * int(scoredWindow/publishingInterval)
	perInterval := published / int(scoredWindow/publishingInterval)

	switch {
	case published > bound && knownBug != "":
		t.Logf("known bug: %s (the client sent %d Publish requests after the subscription was created in a %s window, about %d per revised publishing interval of %s, where the bound is %d per interval)",
			knownBug, published, scoredWindow, perInterval, publishingInterval, maxPublishesPerInterval)
	case published <= bound && knownBug != "":
		t.Errorf("this now passes (the client sent %d Publish requests after the subscription was created in a %s window, about %d per revised publishing interval of %s, at or under the bound of %d per interval) - delete the knownBug constant, every arm that reads it, and anything only those arms used, in the commit that fixed it",
			published, scoredWindow, perInterval, publishingInterval, maxPublishesPerInterval)
	case published <= bound:
		t.Logf("the client sent %d Publish requests after the subscription was created in a %s window, about %d per revised publishing interval of %s, at or under the bound of %d per interval",
			published, scoredWindow, perInterval, publishingInterval, maxPublishesPerInterval)
	default:
		t.Errorf("the client sent %d Publish requests after the subscription was created in a %s window, about %d per revised publishing interval of %s, above the bound of %d per interval, so the server's answer rate set the client's request rate",
			published, scoredWindow, perInterval, publishingInterval, maxPublishesPerInterval)
	}
}

// runImmediateKeepaliveScenario drives the AnswersPublishesAtOnce server: it
// connects, creates a subscription with nothing monitored, and lets the
// client publish at the keep-alive stream for the scored window. The
// subscription's RequestTimeout outlasts the whole scenario on purpose: the
// publish timeout derives from it, so a client whose Publish is never
// answered holds that one request until the run is over rather than timing
// out into a second, which is what makes the liveness gate below read a
// second Publish as an answer come back.
func runImmediateKeepaliveScenario() runRecord {
	var out runRecord

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := newServer(ctx, runOptions{AnswersPublishesAtOnce: true})
	if err != nil {
		out.HarnessErr = fmt.Sprintf("the scripted server could not start: %v", err)
		return out
	}
	defer func() { srv.ln.Close() }()

	c, err := opcua.NewClient(srv.endpoint,
		opcua.SecurityMode(ua.MessageSecurityModeNone),
		opcua.AutoReconnect(true),
		opcua.ReconnectInterval(100*time.Millisecond),
		opcua.RequestTimeout(30*time.Second),
		opcua.DialTimeout(3*time.Second),
	)
	if err != nil {
		out.HarnessErr = fmt.Sprintf("constructing the client: %v", err)
		return out
	}
	if err := c.Connect(ctx); err != nil {
		out.HarnessErr = fmt.Sprintf("the initial connect failed: %v", err)
		return out
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = c.Close(closeCtx)
		closeCancel()
	}()

	// The subscription is created and then left with nothing monitored, so
	// every Publish the client sends is answered with a keep-alive. Nothing
	// ever reaches notifs — a keep-alive carries no NotificationData — but
	// Subscription.notify blocks on a full channel, so the drain is the same
	// as the harness's own, and a fixture bug that delivered data would show
	// up as a recorded delivery instead of a wedged client.
	notifs := make(chan *opcua.PublishNotificationData, 32)
	if _, err := c.Subscribe(ctx, &opcua.SubscriptionParameters{Interval: publishingInterval}, notifs); err != nil {
		out.HarnessErr = fmt.Sprintf("subscribing: %v", err)
		return out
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

	// Liveness gate: a second Publish after the subscription exists can only
	// have been freed by an answer to the first, because the publish timeout
	// outlasts the scenario. The baseline can already include that first
	// Publish, so the gate asks for two. Without it, a client that parked
	// its publish loop before sending anything would satisfy the bound by
	// silence and the count below would measure no stream at all.
	baseline := srv.rec.publishCount()
	if why := waitOn("the client sent no second Publish after the subscription was created, so no keep-alive ever reached it and the stream the row scores was never live",
		func() bool { return srv.rec.publishCount() >= baseline+2 }); why != "" {
		out.HarnessErr = why
		return out
	}

	time.Sleep(scoredWindow)
	srv.snapshot(&out)

	// The window's own liveness: the stream was still sending when the
	// window closed, so the count it produced measured a client that was
	// publishing. The snapshot above froze the count; this gate reads the
	// recorder past it, so a stream that stopped before the close is
	// declined rather than scored.
	atClose := srv.rec.publishCount()
	if why := waitOn("the client's publish stream stopped before the scored window closed, so the window measured no live stream",
		func() bool { return srv.rec.publishCount() > atClose }); why != "" {
		out.HarnessErr = why
		return out
	}
	return out
}

// subscriptionBoundary is the index of the subscription's own
// CreateSubscription in the recorded requests, and -1 when the wire shows
// none. The row counts Publish requests after it, so the count starts where
// the subscription exists.
func subscriptionBoundary(run runRecord) int {
	boundary := -1
	for i, r := range run.Requests {
		if r.Service == "CreateSubscriptionRequest" {
			boundary = i
		}
	}
	return boundary
}

// publishesAfter is how many Publish requests the client sent after the
// boundary index. The scenario has one connection that is activated before
// anything is scored, so no per-connection or per-activation filter applies.
func publishesAfter(run runRecord, boundary int) int {
	n := 0
	for _, r := range run.Requests[boundary+1:] {
		if r.Service == "PublishRequest" {
			n++
		}
	}
	return n
}

// keepaliveStreamSetupFailed reports why the run is not the keep-alive
// stream the row scores, or "" if it is. Both checks are tripwires on the scenario's own
// shape rather than readings of the client, and neither can fire while
// runImmediateKeepaliveScenario keeps the shape it keeps: Subscribe answered
// records a CreateSubscription, and nothing in the scenario or the client
// sends a CreateMonitoredItems. The first holds the row's baseline, since the
// bound is derived from a subscription that exists, and the second holds its
// premise, since a monitored item would turn the fixture's answers into data
// and the stream would no longer be a keep-alive one.
func keepaliveStreamSetupFailed(run runRecord) string {
	if subscriptionBoundary(run) < 0 {
		return "the wire shows no CreateSubscription, so there is no subscription whose revised " +
			"publishing interval could bound the client's requests"
	}
	for _, r := range run.Requests {
		if r.Service == "CreateMonitoredItemsRequest" {
			return "the wire shows a CreateMonitoredItems, so something was monitored and the " +
				"server's answers were data rather than keep-alives"
		}
	}
	return ""
}
