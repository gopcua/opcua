//go:build conformance

// Package reconnect holds the gopcua reconnect tests: one behaviour per file,
// with the clause it checks in the file's opening comment. This file is the
// fixture they all run against.
//
// The fixture is a scripted OPC UA server. It drops the transport on command,
// can refuse every connection after the drop, can refuse to transfer the
// subscription, and records what it decoded off the wire and what the
// client's callback received.
//
// The lost notification is constructed. The server answers the stream's first
// Publish and holds every later one: the notification gets a sequence number
// but is never sent. Once a Publish is held, the scenario resets the connection
// it is outstanding on, so the held notification cannot have reached the
// client. Nothing tells the session its transport is gone.
//
// Exactly one notification is lost in the stream, and the scenario checks
// it: after the first answer, publishStep holds every further Publish with no
// response and creates no notification for it, so however many Publishes a
// client keeps outstanding, exactly one sequence number is created and
// withheld -- the one availableSeqsLocked offers back and the one the rows
// name. HeldPublishOnCommand's run is the one exception, and it is no drop
// run: once the application's DeleteSubscriptions has been followed by its
// CreateSubscription, publishStep answers a Publish rather than holding
// it, so the replacement is served rather than starved; see the option. The
// one-lost check in runScenario guards the fixture itself: a
// held notification that is not the last one created means the fixture
// created more than the one notification the tests describe, and the run is
// reported as a setup failure instead.
//
// A run can ask for more than that one to be recoverable. runOptions.FurtherLost
// notifications are created as the drop is applied and go straight into the
// server's retransmission queue: responses that were sent and never received
// ("When the connection is lost, Publish responses may have been sent but not
// received by the Client", OPC 10000-4 §6.7). They are not part of the
// stream and do not touch the one-lost check, which is frozen first. They
// exist so that a Republish loop has a range to walk rather than a single
// number; the default is none.
//
// The sequence counter is global and never resets, so a subscription the
// client recreates after the drop does not start at 1: it looks like a gap to
// a client that detects loss by sequence gaps.
package reconnect

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/gopcua/opcua/uasc"
)

// publishPacing is how long the scripted server waits before answering a
// Publish. Without it the client would re-publish as fast as it is answered
// and flood the request log. The wait is off the receive path: serve()
// schedules every Publish response on a timer of its own, so one Publish
// waiting out the pacing delays nothing else queued on its connection.
const publishPacing = 200 * time.Millisecond

// settleDefault is how long a run goes on after the drop when the test sets no
// Settle.
const settleDefault = 5 * time.Second

// SubID is the subscription id the scripted server hands out; the scenario
// has one subscription.
const SubID uint32 = 42

// monitoredNode is the node the scenario monitors. The scripted server never
// reads it; it manufactures notifications instead.
var monitoredNode = ua.NewStringNodeID(1, "reconnect.value")

// requestRecord is one service request the scripted server decoded off the
// wire. Conn is the connection generation it arrived on, counting from 1.
// runRecord.DropConn says which generation was dropped. RepublishSeq is the
// sequence number a RepublishRequest asked for and is meaningless on any
// other service.
//
// Acks is what a PublishRequest acknowledged, in the order the client wrote
// them, and is meaningless on any other service. It is empty both for a
// Publish that acknowledged nothing and for every request that is not a
// Publish, so a reader that needs to tell those apart checks Service first.
//
// Monitored is the NodeID strings a CreateMonitoredItemsRequest asked to
// create, in request order, and is empty on any other service.
type requestRecord struct {
	Conn         int
	Service      string
	RepublishSeq uint32
	Acks         []ack
	Monitored    []string
}

// ack is one SubscriptionAcknowledgement the client put in a Publish.
type ack struct {
	SubID, Seq uint32
}

// clone copies the acknowledgement slice, so a test holding a snapshot cannot
// reach the recorder's live state.
func (r requestRecord) clone() requestRecord {
	r.Acks = append([]ack(nil), r.Acks...)
	r.Monitored = append([]string(nil), r.Monitored...)
	return r
}

// deliveryRecord is one notification the client's application callback
// received, carrying the sequence number the server encoded into the value.
type deliveryRecord struct {
	Seq uint32
	At  time.Time
}

// recorder collects what both ends saw while the run is live. Safe for
// concurrent use: the server serves each connection on its own goroutine and
// the drop watcher runs beside them.
type recorder struct {
	mu       sync.Mutex
	requests []requestRecord
	// last is the newest time stamp handed out; see stamp.
	last time.Time
	// now is the clock stamp reads; nil is time.Now. Only the harness's
	// own test sets it.
	now     func() time.Time
	accepts []time.Time // when each connection was accepted, refused ones included

	// publishes is how many Publish requests have been recorded so far, so
	// a scenario watching a run that has not ended can ask for one number
	// rather than a scan of the whole request log under the lock.
	publishes int

	// heldOnCommand is a copy of runOptions.HeldPublishOnCommand. The
	// writes to subsDeleted and subsRecreated check it, and heldAnswered is
	// set only by answerHeldPublish, which only a run with the option calls,
	// so a run without the option never sees any of the three turn true.
	heldOnCommand bool

	// heldAnswered is set once answerHeldPublish has answered every Publish
	// the server was holding, so publishStep hands fresh data out again:
	// the stream the HeldPublishOnCommand run stops is the one it restarts.
	heldAnswered bool
	// resendOnDrop is a copy of runOptions.ResendsUnackedSeq; see that
	// field. The re-send publishStep issues reads it, and nothing else: a
	// run without the option never reaches that arm.
	resendOnDrop bool
	// resendDone is set once the re-send has gone out, so the re-send
	// happens once per run, and resentSeq is the sequence number it
	// re-sent, and zero until it has gone out.
	resendDone bool
	resentSeq  uint32
	// dropStarted is set just before the connection is closed, so a client
	// that redials the instant it sees the reset is already refused.
	dropStarted bool
	// dropApplied is set once the close has succeeded; the scenario waits for
	// it.
	dropApplied bool
	// dropAt is taken with dropStarted, before the close. The reset goes out
	// inside the close, and a client can redial, ask and be delivered to
	// before the close returns, so an instant taken after it can postdate a
	// delivery the drop caused. A connection accepted before dropAt is not a
	// reconnection attempt.
	dropAt time.Time

	// hungUp is how many held-silent connections the client ended itself;
	// see holdSilent for why only the client's end counts while the run
	// is going. (The scenario's own client Close, which runs before the
	// cancel its defers pair with it, can end the attempt still in flight
	// once the gates have already read their counts; nothing scored reads
	// the counter after that, so the extra count is invisible.)
	hungUp int

	lastSeq        uint32   // highest notification sequence created so far
	seqAtDrop      uint32   // lastSeq when the drop was applied
	requestsAtDrop int      // len(requests) when the drop was applied; see requestTimelineAtDrop
	heldSeq        uint32   // sequence of the first held Publish; 0 = none
	queued         []uint32 // further sequence numbers kept for retransmission; see the package comment
	heldConn       int      // connection the first held Publish is outstanding on; 0 = none
	firstAnswered  bool     // the stream's first Publish has been answered, ever

	// subsDeleted is set once the application's DeleteSubscriptions has been
	// granted and cleared by the CreateSubscription that follows it. In
	// between the Session has no Subscription, and answer() faults a Publish
	// that arrives there with Bad_NoSubscription at once, which OPC 10000-4
	// §5.14.8.1 has a server do with one. subsRecreated is that
	// CreateSubscription's own mark, and it is the HeldPublishOnCommand
	// run's restart: a Publish that arrives after it is answered with fresh
	// data rather than held, because it belongs to the replacement the
	// application has just built and the same clause has the server serve
	// it. gopcua's own recreate path sends a DeleteSubscriptions too
	// (subscription.go recreate_delete, from client_sub.go), so this state
	// is kept only under HeldPublishOnCommand: without the option the
	// DeleteSubscriptions arm faults the request unsupported and neither
	// flag ever turns true.
	subsDeleted   bool
	subsRecreated bool

	// acked and republished are the sequence numbers the client has
	// acknowledged in a Publish and the ones a Republish has handed back.
	// Either one retires the number from the list the server advertises, so
	// availableSequenceNumbers holds only what the server still retains
	// (OPC 10000-4 §5.14.1.1); see offeredLocked. What a Republish is answered
	// with, answerableSeqsLocked, keeps every queued number, so a loop that
	// re-asks is answered rather than read as a walk that stopped short.
	acked       map[uint32]bool
	republished map[uint32]bool

	// activatedConns holds the connections ActivateSession has arrived on. It
	// is per connection because a reconnect must activate the session again.
	activatedConns map[int]bool
	// acksAnswered is how many acknowledgements the server has answered, over
	// the whole run; see answerAcks. It is moved only under RejectsFirstAck.
	acksAnswered int
	// activationFaulted is the fixture checking itself, and is empty while
	// the check holds. Every activation filter in this package reads "an
	// ActivateSessionRequest was recorded" as "the Session is activated on
	// that connection", which is true only because answer() returns success
	// for every one of them. A server scripted to refuse re-activation --
	// which reaching §5.14.7.1 would need, as
	// no_acknowledgements_when_nothing_is_available_test.go notes -- would
	// turn all of those filters into no-ops at once, and every row would go
	// on scoring clients against a Session the server had taken away. This
	// holds the reason the rows decline instead.
	activationFaulted string
	// anyMonitored is state of the whole fixture, unlike activatedConns: the
	// scenario has one subscription. A client that recreates the subscription
	// and then fails to recreate its monitored items gets keep-alives for the
	// rest of the run, and the row that notices reports missing notifications
	// rather than missing items.
	anyMonitored bool
	// seqAtRecreate is lastSeq at the moment the first CreateSubscription
	// after the drop arrived on a connection other than the dropped one; zero
	// while none has. Everything above it was
	// created for the replacement subscription, so it is the line between data
	// the client was still being given on the old one and data it earned by
	// recreating.
	seqAtRecreate uint32
	// recreateAfter is len(requests) at that same moment, so the requests
	// from it on are everything the client sent after that CreateSubscription
	// went over the wire. Zero while no such request has arrived, and that
	// sentinel cannot be mistaken for a real value: the request is recorded
	// before the arm that sets this runs, so the count is at least one
	// whenever the arm has run. The boundary is all it is: serve() records a
	// request before answer() reaches that arm, and another connection's
	// goroutine can append in between, so requests[recreateAfter-1] is not
	// reliably the CreateSubscription itself.
	recreateAfter int

	// deliveries is what the application's own notification callback
	// received. It belongs here and not beside the callback because the
	// record a test reads has to hold it and the request log as one value,
	// and one lock is the only way two slices written by different goroutines
	// can be read at one instant.
	deliveries []deliveryRecord
}

// recordDelivery is the application callback's one mutation.
func (o *recorder) recordDelivery(seq uint32) {
	o.mu.Lock()
	o.deliveries = append(o.deliveries, deliveryRecord{Seq: seq, At: o.stamp()})
	o.mu.Unlock()
}

func (o *recorder) deliveryCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.deliveries)
}

// publishCount is how many Publish requests the server has recorded so far.
// Unlike the runRecord a row reads, it counts a run that is still going: a
// scenario that watches its own stream while it runs polls it, as
// runImmediateKeepaliveScenario does to see the stream go live and to see it
// was still live when its scored window closed.
func (o *recorder) publishCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.publishes
}

// recordRequest takes the decoded request, so the call site does not need to
// know which services carry something worth keeping.
func (o *recorder) recordRequest(connID int, req ua.Request) {
	rr := requestRecord{Conn: connID, Service: serviceName(req)}
	switch r := req.(type) {
	case *ua.PublishRequest:
		for _, a := range r.SubscriptionAcknowledgements {
			rr.Acks = append(rr.Acks, ack{SubID: a.SubscriptionID, Seq: a.SequenceNumber})
		}
	case *ua.RepublishRequest:
		rr.RepublishSeq = r.RetransmitSequenceNumber
	case *ua.CreateMonitoredItemsRequest:
		for _, item := range r.ItemsToCreate {
			if item != nil && item.ItemToMonitor != nil && item.ItemToMonitor.NodeID != nil {
				rr.Monitored = append(rr.Monitored, item.ItemToMonitor.NodeID.String())
			}
		}
	}
	o.mu.Lock()
	if rr.Service == "ActivateSessionRequest" {
		if o.activatedConns == nil {
			o.activatedConns = map[int]bool{}
		}
		o.activatedConns[connID] = true
	}
	// The fixture grants every acknowledgement, so one that arrives retires
	// the number it names from the advertised list; see offeredLocked. The
	// subscription id is checked because a Publish carries whatever the
	// client put in it, and only this subscription's queue is being read.
	if rr.Service == "PublishRequest" {
		o.publishes++
		for _, a := range rr.Acks {
			if a.SubID == SubID {
				if o.acked == nil {
					o.acked = map[uint32]bool{}
				}
				o.acked[a.Seq] = true
			}
		}
	}
	o.requests = append(o.requests, rr)
	o.mu.Unlock()
}

// recordActivationFault keeps the first answer the scripted server gave an
// ActivateSessionRequest that was not a success, and ignores every other
// request. serve() calls it at the one point that holds both the request and
// the response it produced, so the usesSession gate at the top of answer(),
// the catch-all at the bottom and any arm added between them are covered
// without a call site of their own.
//
// It records rather than failing the test: this runs on the connection's own
// goroutine, and reaching for *testing.T from there races the test goroutine.
// setupFailed is what turns the record into a declined row.
//
// Five things stop an answer being a success. A ServiceFault and a non-OK
// ServiceResult are both visible to anyone grepping for newServiceFault. A
// Results entry that is not OK under an OK ServiceResult is the server
// accepting the request and rejecting the identity token in it, which
// refuses the activation without producing a fault anywhere, so a guard that
// looked only for faults would let that one through. No answer at all
// leaves the request recorded and the Session unactivated, which is the
// failure this whole check is about, reached by the one route that writes no
// status down anywhere. And an answer of any other type is the catch-all:
// nothing in answer() produces one today, and an arm that did would read as
// a grant without it.
//
// The nil it sees is the nil serve() sees, and it is only ever read for an
// ActivateSessionRequest: answer() returns nil for a held Publish on every
// run this package makes, which is the fixture's own mechanism and not a
// fault.
func (o *recorder) recordActivationFault(req ua.Request, resp ua.Response) {
	if _, isActivation := req.(*ua.ActivateSessionRequest); !isActivation {
		return
	}
	var why string
	switch act := resp.(type) {
	case nil:
		why = "never answered it"
	case *ua.ServiceFault:
		why = fmt.Sprintf("faulted it with %s", responseStatus(act))
	case *ua.ActivateSessionResponse:
		switch {
		case responseStatus(act) != ua.StatusOK:
			why = fmt.Sprintf("answered it %s", responseStatus(act))
		default:
			for i, st := range act.Results {
				if st != ua.StatusOK {
					why = fmt.Sprintf("accepted it and rejected identity token %d with %s", i, st)
					break
				}
			}
		}
	default:
		why = fmt.Sprintf("answered it with a %T", act)
	}
	if why == "" {
		return
	}
	o.mu.Lock()
	if o.activationFaulted == "" {
		o.activationFaulted = "the scripted server " + why + ", so the Session was not " +
			"activated on that connection. Every check in this package that filters on " +
			"activation reads the request and not the answer, and all of them are now " +
			"reading an activation that did not happen, so nothing this run recorded can " +
			"be scored"
	}
	o.mu.Unlock()
}

// stamp returns the time of an event recorded now, later than every stamp
// before it. The caller holds o.mu. On Windows the clock can return the same
// time for two events a millisecond apart, and a delivery or accept stamped
// with the drop's time would not count as after the drop.
func (o *recorder) stamp() time.Time {
	now := time.Now
	if o.now != nil {
		now = o.now
	}
	t := now()
	if !t.After(o.last) {
		t = o.last.Add(time.Nanosecond)
	}
	o.last = t
	return t
}

func (o *recorder) recordConn() {
	o.mu.Lock()
	o.accepts = append(o.accepts, o.stamp())
	o.mu.Unlock()
}

func (o *recorder) isDropStarted() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.dropStarted
}

// recordDropStarted marks the drop as under way and takes dropAt; see that
// field for why both happen before the close.
func (o *recorder) recordDropStarted() {
	o.mu.Lock()
	o.dropStarted = true
	o.dropAt = o.stamp()
	o.mu.Unlock()
}

// recordDropApplied freezes the sequence counter alongside the flag: the
// dropped connection serves nothing more, so this is how many notifications
// the server had created when the loss was made. The counter is frozen before
// the further lost notifications are created, so they are not counted as
// notifications the stream lost. It also freezes the length of the request
// log, so requestTimelineAtDrop names the requests recorded before the drop
// was marked applied; a quick redial can already have added some. Unlike
// dropAt, both describe the loss, which the close completes.
func (o *recorder) recordDropApplied(furtherLost int) {
	o.mu.Lock()
	o.dropApplied = true
	o.seqAtDrop = o.lastSeq
	o.requestsAtDrop = len(o.requests)
	for i := 0; i < furtherLost; i++ {
		o.lastSeq++
		o.queued = append(o.queued, o.lastSeq)
	}
	o.mu.Unlock()
}

// requestTimelineAtDrop names every request recorded up to the drop, service
// and connection, in order, as a runScenario one-lost failure's timeline. It
// reads only the frozen prefix of the log, so a client that redialed while
// the check was running cannot slip a request into it.
func (o *recorder) requestTimelineAtDrop() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := o.requestsAtDrop
	if n > len(o.requests) {
		n = len(o.requests)
	}
	parts := make([]string, 0, n)
	for _, r := range o.requests[:n] {
		parts = append(parts, fmt.Sprintf("conn %d %s", r.Conn, r.Service))
	}
	return strings.Join(parts, ", ")
}

func (o *recorder) dropStartedAt() time.Time {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.dropAt
}

func (o *recorder) isDropApplied() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.dropApplied
}

func (o *recorder) seqCreatedAtDrop() uint32 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.seqAtDrop
}

// acceptsAfterDrop is how many connections the server has accepted since the
// drop was commanded, counting a run that is still going the way a scenario
// watching its own stream polls publishCount. It reads the line recorder.dropAt
// draws -- "a connection accepted before dropAt is not a reconnection
// attempt" -- so this and the frozen record's AcceptedAt count the same
// accepts, and while no drop has started it is zero: no accept is after a
// drop that has not happened.
func (o *recorder) acceptsAfterDrop() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.dropStarted {
		return 0
	}
	n := 0
	for _, a := range o.accepts {
		if a.After(o.dropAt) {
			n++
		}
	}
	return n
}

// recordSilentHangup is holdSilent's one mutation: the client ended a
// connection the run was holding silent.
func (o *recorder) recordSilentHangup() {
	o.mu.Lock()
	o.hungUp++
	o.mu.Unlock()
}

// silentHangups is how many connections the run held silent that the client
// has since ended itself. While the run is going, that is the wire's own
// record of an open that ran out its request timeout -- the server holds
// the connection open and answers nothing, so nothing but the client's
// abandoned attempt can end it -- and a scenario watching its own run polls
// it to see a timeout happen.
func (o *recorder) silentHangups() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.hungUp
}

func (o *recorder) isActivated(connID int) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.activatedConns[connID]
}

// recordHeldAnswered marks the Publishes the server was holding as
// answered, so publishStep creates and hands out notifications again.
func (o *recorder) recordHeldAnswered() {
	o.mu.Lock()
	o.heldAnswered = true
	o.mu.Unlock()
}

// recordItemsMonitored is the CreateMonitoredItems arm's one mutation, and
// the only thing that turns the fixture's keep-alives back into data.
func (o *recorder) recordItemsMonitored() {
	o.mu.Lock()
	o.anyMonitored = true
	o.mu.Unlock()
}

// recordRepublished is the Republish arm's one mutation: a number the server
// has handed back comes off the list it advertises, whether or not the client
// has acknowledged it yet; see offeredLocked.
func (o *recorder) recordRepublished(seq uint32) {
	o.mu.Lock()
	if o.republished == nil {
		o.republished = map[uint32]bool{}
	}
	o.republished[seq] = true
	o.mu.Unlock()
}

// answerAcks hands out the results a Publish response carries for n
// acknowledgements, and counts the acknowledgements the server has answered
// across the run: the first is rejected with Bad_SequenceNumberUnknown and
// every later one is answered Good. It runs under the recorder's lock, beside
// the request log that records the same acknowledgements, so the two cannot
// disagree about which one was first. This is RejectsFirstAck's counter, and
// it is read by no other option.
func (o *recorder) answerAcks(n int) []ua.StatusCode {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]ua.StatusCode, n)
	for i := range out {
		if o.acksAnswered == 0 {
			out[i] = ua.StatusBadSequenceNumberUnknown
		} else {
			out[i] = ua.StatusOK
		}
		o.acksAnswered++
	}
	return out
}

// recordNewSubscription is the CreateSubscription arm's one mutation: a fresh
// subscription has nothing monitored on it yet, and the first one created
// after the drop fixes both the sequence number everything the replacement
// carries is above and the point in the request log the replacement starts
// at. All three are set together under the one lock. A Publish answered
// between the first two would be counted on the wrong side of that line, and
// a reader that could find the third without the second -- or the second
// without the third -- would have two answers to "did the client replace the
// subscription" and no reason for them to agree.
func (o *recorder) recordNewSubscription(connID int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.anyMonitored = false
	// recreateAfter is the flag rather than seqAtRecreate, because
	// seqAtRecreate is a sequence number and nothing here forbids it being
	// zero, while a recorded request count cannot be. dropStarted rather than
	// dropApplied, because a client can redial and recreate before the drop
	// watcher gets to mark the drop applied; and not on the dropped
	// connection, which can still hand over a request it read before the
	// reset.
	if o.dropStarted && connID != o.heldConn && o.recreateAfter == 0 {
		o.seqAtRecreate = o.lastSeq
		o.recreateAfter = len(o.requests)
	}
	// The HeldPublishOnCommand run's delete is closed by this replacement:
	// from here that run's stream answers a Publish rather than holding it.
	// The heldOnCommand check keeps the write gated with the rest of the
	// option's state, though the delete that reaches it is gated already.
	if o.heldOnCommand && o.subsDeleted {
		o.subsDeleted = false
		o.subsRecreated = true
	}
}

func (o *recorder) isAnyMonitored() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.anyMonitored
}

// recordSubscriptionsDeleted is the DeleteSubscriptions arm's one mutation:
// the Session has no Subscription from here until the next
// CreateSubscription, so a Publish that arrives in the gap is answered
// Bad_NoSubscription at once rather than held for a command that has
// nothing to do with it; see answer. It records nothing without
// HeldPublishOnCommand, so no other run's delete reaches it.
func (o *recorder) recordSubscriptionsDeleted() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.heldOnCommand {
		return
	}
	o.subsDeleted = true
}

// sessionHasNoSubscription reports whether the application has deleted its
// Subscription and not yet built the replacement, which is the window
// OPC 10000-4 §5.14.8.1 answers a Publish in with Bad_NoSubscription.
func (o *recorder) sessionHasNoSubscription() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.subsDeleted
}

// peekNextSeq is the sequence number the next notification will carry.
// Reading it does not use it up, so a keep-alive can carry it.
func (o *recorder) peekNextSeq() uint32 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.lastSeq + 1
}

func (o *recorder) heldPublishSeq() uint32 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.heldSeq
}

// availableSeqsLocked is what the server says it can still resend, read with
// the recorder's lock already held. An empty list claims it keeps no
// retransmission queue at all (OPC 10000-4 §5.14.1.1), so while a
// notification is held back this list names it -- except under
// NoRetransmissionQueue, where availableLocked throws the list away and makes
// that claim on purpose. Every Publish answer and every TransferResult
// carries it, and the two agree except under AdvertisesSentSequence, where a
// data PublishResponse carries its own sequence number as well; see
// availableWith. Only under RefusesTransfer does a Republish for that number
// actually get it back; the default server advertises it and then answers
// Bad_MessageNotAvailable, which is how republish_after_reconnect_test.go
// observes a client asking without being handed the answer.
// Everything from the first withheld notification to the last one queued as
// the drop was applied is in the list; anything the server creates after
// that is outside it. The list is contiguous because heldSeq and the
// FurtherLost numbers recordDropApplied queues behind it are consecutive, so
// a Republish loop walking it never meets a hole -- which would look to a
// test exactly like a client that stopped incrementing too early. A client
// with several Publishes outstanding does not put one there either:
// publishStep holds every Publish after the first held one without creating
// a notification, and runScenario's one-lost check fails the run as a setup
// failure if a held notification is ever not the last one created.
//
// This is what the server retains. What it advertises is offeredLocked,
// which takes off every number the client has acknowledged or been handed
// back through Republish; the queue itself does not shrink, so a Republish
// is answered the same however often it asks.
func (o *recorder) availableSeqsLocked() []uint32 {
	if o.heldSeq == 0 {
		return []uint32{}
	}
	last := o.heldSeq
	for _, q := range o.queued {
		if q > last {
			last = q
		}
	}
	seqs := make([]uint32, 0, last-o.heldSeq+1)
	for seq := o.heldSeq; seq <= last; seq++ {
		seqs = append(seqs, seq)
	}
	return seqs
}

// offeredLocked is the list the server tells the client it still has: what
// it retains, availableSeqsLocked, minus the numbers the client has
// acknowledged in a Publish or been handed back through Republish. Either
// event ends the server's reason for keeping a number in front of the
// client, so the list it advertises holds only what it still retains
// (OPC 10000-4 §5.14.1.1). A client that compares the list with what it
// already holds never sees a number it has dealt with come round again.
func (o *recorder) offeredLocked() []uint32 {
	seqs := o.availableSeqsLocked()
	out := seqs[:0]
	for _, seq := range seqs {
		if o.acked[seq] || o.republished[seq] {
			continue
		}
		out = append(out, seq)
	}
	return out
}

func (o *recorder) heldPublishConn() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.heldConn
}

// publishStep answers the stream's first Publish and holds every later one.
// After the drop it answers again with fresh data, so a client that notices a
// gap only when the next notification arrives has one to notice it in.
// The first Publish after the first answer is held and carries the withheld
// notification; every further Publish that arrives before the drop is held
// with no response and consumes no sequence number, so exactly one
// notification is withheld however many Publishes the client keeps
// outstanding -- except in the HeldPublishOnCommand run, where a Publish
// that arrives once the application's DeleteSubscriptions has been followed
// by its CreateSubscription is answered with fresh data rather than held:
// it is the replacement's own Publish, and OPC 10000-4 §5.14.8.1 has the
// server serve the Subscription the application has just built.
func (o *recorder) publishStep(connID int) (seq uint32, hold bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	// dropApplied is the drop run's restart, heldAnswered the
	// HeldPublishOnCommand run's, and subsRecreated the point in that run
	// where the replacement starts being served: once any of them holds,
	// every later Publish is answered with fresh data again. The option's
	// two flags are read only under heldOnCommand, so a run without the
	// option sees the answer publishStep has always given.
	if o.dropApplied || o.heldOnCommand && (o.heldAnswered || o.subsRecreated) {
		// The re-send is the ResendsUnackedSeq run's one backward step: the
		// number it hands back is the last one the client received before
		// the drop, whose acknowledgement went over the wire inside the
		// Publish this server is holding the answer to, so the drop took
		// the acknowledgement with it and the notification is still in the
		// retransmission queue; see that option. It creates nothing, so
		// lastSeq does not move, it answers the first Publish the server
		// answers after the drop, and it happens once: every later Publish
		// is answered with fresh data again. The heldSeq > 1 guard keeps
		// the zero value of ResentSeq meaning "nothing re-sent": the
		// re-send is heldSeq - 1, so a withheld first notification has no
		// earlier number to re-send, and the arm leaves ResentSeq zero.
		if o.dropApplied && o.resendOnDrop && !o.resendDone && o.heldSeq > 1 {
			o.resendDone = true
			o.resentSeq = o.heldSeq - 1
			return o.resentSeq, false
		}
		o.lastSeq++
		return o.lastSeq, false
	}
	if o.firstAnswered {
		if o.heldSeq == 0 {
			o.lastSeq++
			o.heldSeq = o.lastSeq
			if o.heldConn == 0 {
				o.heldConn = connID
			}
			return o.heldSeq, true
		}
		return 0, true
	}
	o.lastSeq++
	o.firstAnswered = true
	return o.lastSeq, false
}

// snapshot copies into out everything the run recorded, in one acquisition of
// the recorder's lock. The run is still live when this is called, so a second
// acquisition would let a request land between two reads and leave a record
// that describes no instant the run ever passed through: a CreateSubscription
// arriving after the deliveries were copied and before the pair
// recordNewSubscription sets was read puts RecreateAfter's line above every
// delivery in the record, and the row that reads the two together reports a
// client that was given nothing when it had been given everything.
func (s *server) snapshot(out *runRecord) {
	o := s.rec
	o.mu.Lock()
	defer o.mu.Unlock()
	requests := make([]requestRecord, len(o.requests))
	for i, r := range o.requests {
		requests[i] = r.clone()
	}
	out.Requests = requests
	out.Deliveries = append([]deliveryRecord(nil), o.deliveries...)
	out.AcceptedAt = append([]time.Time(nil), o.accepts...)
	out.HeldSeq = o.heldSeq
	out.LastSeq = o.lastSeq
	out.ResentSeq = o.resentSeq
	out.SeqAtRecreate = o.seqAtRecreate
	out.RecreateAfter = o.recreateAfter
	out.ActivationFaulted = o.activationFaulted
	out.Answerable = s.answerableSeqsLocked()
	out.Offered = s.availableLocked()
}

// runRecord is what one run reduces to: what both ends saw, frozen when the
// run ends. A test decides pass or fail from this value alone.
type runRecord struct {
	// Requests is every service request the server decoded, each with the
	// connection generation it arrived on.
	Requests []requestRecord
	// States is every connection state the client passed to
	// StateChangedFunc, in the order it passed them.
	States []opcua.ConnState
	// Deliveries is what the application's own callback received. It holds at
	// least one notification whenever HarnessErr is empty, because runScenario
	// waits for the callback before it commands the drop and every path out of
	// it that stops short of that sets HarnessErr.
	Deliveries []deliveryRecord
	// HeldSeq is the sequence number of the notification the server held back.
	// It is non-zero whenever HarnessErr is empty, because runScenario waits
	// for the server to be holding a Publish before it commands the drop and
	// every path out of it that stops short of that sets HarnessErr. The
	// request it was withheld from is never the stream's first Publish:
	// publishStep sets it only on the branch guarded by firstAnswered, which
	// an earlier call has to have taken.
	HeldSeq uint32
	// LastSeq is the highest sequence number the server created.
	LastSeq uint32
	// DropAt is taken just before the connection is closed, not when the
	// drop was commanded; see recorder.dropAt.
	DropAt time.Time
	// DropConn is the connection generation the drop was applied to. A
	// request on a higher one arrived on a reconnect; a fixed 2 would miscount
	// a client that dialled twice before the drop.
	DropConn int
	// AcceptedAt is when each connection was accepted, refused ones included.
	// A refused connection is served by nobody, so it shows up here and under
	// no request's Conn.
	AcceptedAt []time.Time
	// Answerable is every sequence number the server would have answered a
	// Republish for with the notification itself, ascending. Anything else got
	// Bad_MessageNotAvailable. Empty on the server that keeps no
	// retransmission queue, and empty under RepublishSubInvalid, where no
	// Republish is answered with anything: every one of them is faulted
	// Bad_SubscriptionIdInvalid instead. runScenario refuses to combine that
	// option with RefusesTransfer so that this stays the whole rule.
	Answerable []uint32
	// Offered is every sequence number the server told the client it still
	// had, which is what a keep-alive and a TransferResult carried verbatim and
	// what a data PublishResponse carried alongside its own sequence number
	// under AdvertisesSentSequence. It is empty under NoRetransmissionQueue,
	// which is the server saying it keeps no retransmission queue at all.
	// Answerable is the part of it the server would really have handed back,
	// and on the default server the two disagree on purpose; see
	// answerableSeqs.
	Offered []uint32
	// ResentSeq is the sequence number the server re-sent after the drop
	// under ResendsUnackedSeq -- the last one the client received before
	// it, whose acknowledgement went over the wire inside the Publish the
	// server was holding -- and zero on every other run, and on that one
	// too whenever no Publish arrived after the drop for the server to
	// answer.
	ResentSeq uint32
	// SeqAtRecreate is the highest sequence number the server had created when
	// the client's first CreateSubscription after the drop arrived on a
	// connection other than the dropped one, and zero when no such request
	// arrived. A notification above it was created for
	// the subscription the client put in place of the old one, and the server
	// creates none at all until something is monitored on that subscription,
	// so a delivery above it is the client receiving data again on a
	// subscription it rebuilt. A CreateSubscription that arrives before its
	// own connection's ActivateSession is faulted Bad_SessionNotActivated and
	// never reaches the arm that sets this, which is the same rule
	// republishSeqsAfterDrop reads for a Republish.
	SeqAtRecreate uint32
	// RecreateAfter is how many requests the server had recorded when that
	// same CreateSubscription arrived, and zero when no such request
	// arrived. Requests[RecreateAfter:] is everything recorded after that
	// moment, which is the boundary and no more than that: another
	// connection's goroutine can record a request between the recording of
	// the CreateSubscription and the arm that reads the count, so a request
	// that went over the wire after it can still land below the line; see
	// recorder.recreateAfter. It is set in the one locked block that sets
	// SeqAtRecreate, which is what makes "the client replaced the
	// subscription" and "here is the line its data has to be above" one
	// answer rather than two: a reader cannot find a replacement that the
	// line was never fixed for, or a line with no replacement under it.
	RecreateAfter int
	// HarnessErr is a stage the scenario could not reach; the test reports it
	// as a setup failure.
	HarnessErr string
	// ActivationFaulted is the fixture's own check on itself, and is empty
	// when it holds; see recorder.activationFaulted for what it guards.
	ActivationFaulted string
}

// setupFailed reports why the run never reached the point the test is about,
// or "" if it did. Whatever caused it, no test here can speak past it.
//
// It also carries the fixture's check on itself, and carries it first. Every
// row in the package calls this one and no row has to remember to call
// anything else, which is the point: a guard each row opts into is a guard a
// twelfth row forgets.
//
// Every check of this kind is named …SetupFailed, returns the reason or "",
// and is reported as "could not set the test up: %s": the reason is the
// row's, and the wording is the package's. A row consults one up front when
// nothing it scores could be true without it, and inside its switch when the
// violation it scores would show up anyway. Where it stands in that switch
// follows from what the other arms can read. It goes below them where a
// declining run can still carry the violation they score -- last in
// session_unused_before_activation_test.go and in
// new_session_only_after_failed_activation_test.go, and above the failing
// default arm in republish_after_reconnect_test.go -- so that a client which
// did the wrong thing is reported on that whatever the reason says, and a
// run which measured nothing is declined rather than passing. It goes first
// where a declining run leaves those arms nothing to read, or something that
// reads as evidence and is not: the three rows that call loopRanSetupFailed
// have no Republish loop to report on, and
// data_resumes_on_recreated_subscription_test.go has a run.SeqAtRecreate of
// zero, under which every delivery reads as data on a replacement. Each of
// those rows says in place which of the two it is doing.
//
// A row that carries a knownBug constant and has two kinds of decline splits
// them: the decline that is gopcua's own defect goes through the knownBug
// arm, and the one a conforming client earns is a t.Fatalf up with the
// preconditions. No row shows both halves today, because pull request 907
// fixed the defects the split was about;
// publish_resumes_when_republish_loop_ends_test.go keeps the conforming half
// in loopEndSetupFailed, and the half that was gopcua's defect there is an
// ordinary decline again.
func setupFailed(run runRecord) string {
	// Ahead of HarnessErr because it is worse: a stage the scenario could not
	// reach leaves the rows nothing to read, while an activation the server
	// did not grant leaves them something that reads as evidence and is not.
	if run.ActivationFaulted != "" {
		return run.ActivationFaulted
	}
	return run.HarnessErr
}

// reconnectSetupFailed reports why the run never got the client back onto an
// activated Session, or "" if it did. A client that never re-activated was
// never offered the Session's subscriptions back, so nothing it did or did
// not do with them is evidence.
func reconnectSetupFailed(run runRecord) string {
	for _, r := range afterDrop(run) {
		if r.Service == "ActivateSessionRequest" {
			return ""
		}
	}
	return "the client never activated a Session after the drop, so the Session's " +
		"subscriptions were never offered back to it"
}

// clientSilentSetupFailed reports why there is nothing of the client's to
// read after the drop, or "" if there is. A client that sent nothing at all
// has not declined to do anything in particular, so no row can score it.
func clientSilentSetupFailed(run runRecord) string {
	if len(afterDrop(run)) == 0 {
		return "the client sent nothing at all after the drop"
	}
	return ""
}

// republishesAfterDrop reads what the client sent on a connection it opened
// after the drop: how many Republish asked for the notification the server
// held, which other sequence numbers it asked for instead, and how many
// requests there were in all. The number asked for is the behaviour, not the
// service name: a client that republishes a number the server never held has
// not noticed what it lost.
//
// A Republish is counted only on a connection the client had already
// activated, which is republishSeqsAfterDrop's rule and for its reason:
// answer() faults a Republish that arrives before its own connection's
// ActivateSession with Bad_SessionNotActivated and never reaches the
// retransmission arm, so the server resends nothing and the client recovers
// nothing. Without the filter a client that pipelines Republish ahead of
// ActivateSession is read as having asked, and
// republish_after_reconnect_test.go reports a pass for a client that got its
// notification back no more than one that never asked at all.
//
// total is every post-drop request and is deliberately not filtered: it is
// the denominator the rows print, not a reading of the client.
func republishesAfterDrop(run runRecord) (asked int, wrongSeqs []uint32, total int) {
	activated := map[int]bool{}
	for _, r := range run.Requests {
		if r.Service == "ActivateSessionRequest" {
			activated[r.Conn] = true
		}
		if r.Conn <= run.DropConn {
			continue
		}
		total++
		switch {
		case r.Service != "RepublishRequest":
		case !activated[r.Conn]:
		case r.RepublishSeq == run.HeldSeq:
			asked++
		default:
			wrongSeqs = append(wrongSeqs, r.RepublishSeq)
		}
	}
	return asked, wrongSeqs, total
}

// republishSeqsAfterDrop is the sequence numbers the client asked the server
// to resend, in the order they went over the wire. It counts only what the
// client sent on a connection it opened after the drop and had already
// activated there: a Republish that arrives before that connection's
// ActivateSession is faulted with Bad_SessionNotActivated rather than
// answered by the retransmission rule, so it is not part of any loop.
// session_unused_before_activation_test.go is the row that scores a client
// for sending one.
func republishSeqsAfterDrop(run runRecord) []uint32 {
	var out []uint32
	activated := map[int]bool{}
	for _, r := range run.Requests {
		switch {
		case r.Service == "ActivateSessionRequest":
			activated[r.Conn] = true
		case r.Service == "RepublishRequest" && r.Conn > run.DropConn && activated[r.Conn]:
			out = append(out, r.RepublishSeq)
		}
	}
	return out
}

// loopRanSetupFailed reports why there was no Republish loop at all, or ""
// if one ran. All three rows that read the loop make it the first arm of
// their switch: the helpers below it read what the client asked for -- the
// last Republish in publish_resumes_when_republish_loop_ends_test.go and in
// new_subscription_after_republish_returns_invalid_id_test.go, the whole list
// of asks in republish_asks_for_each_missed_number_test.go -- and a run with
// no loop gives them nothing, so the reason has to decline it before anything
// is read from it.
//
// It subsumes reconnectSetupFailed, so the rows that call both call that one
// first: a client that never re-activated sent no Republish this reason would
// count, and without that order the narrower fact -- it was never offered the
// Session's subscriptions back -- would be reported as the broader one.
func loopRanSetupFailed(run runRecord) string {
	if len(republishSeqsAfterDrop(run)) == 0 {
		return "the client sent no Republish after the drop on a connection it had activated, so " +
			"no loop ran"
	}
	return ""
}

// afterDrop is every request the client sent on a connection it opened after
// the drop.
//
// Its rule parts company with the fixture's own whenever the client has more
// than one connection open before the drop: run.DropConn names only the
// connection the held Publish was on, and dropWatcher closes only that one,
// so a second pre-drop connection is above run.DropConn before the drop and
// alive after it, while the fixture's rule is the drop having been applied.
// No client here opens a second connection, so nothing has produced the
// disagreement; data_resumes_on_recreated_subscription_test.go, which cannot
// tolerate it, reads runRecord.RecreateAfter instead.
func afterDrop(run runRecord) []requestRecord {
	var out []requestRecord
	for _, r := range run.Requests {
		if r.Conn > run.DropConn {
			out = append(out, r)
		}
	}
	return out
}

// server is the scripted fixture the client under test talks to.
type server struct {
	rec      *recorder
	ln       *uacp.Listener
	endpoint string

	dropCh chan struct{} // the scenario's one-shot drop command
	opts   runOptions    // the run this server was scripted for

	// heldMu guards what answerHeldPublish needs: every Publish the option
	// is holding, each with the send onto the connection it arrived on and
	// the request handle its ServiceFault has to carry, and, once the
	// answers have gone out, the status they went out with, so a Publish
	// captured after the command is faulted with the same one. serve
	// captures every Publish the option holds, because a client may
	// pipeline several.
	heldMu      sync.Mutex
	held        []heldPublish
	heldFired   bool
	firedStatus ua.StatusCode

	mu    sync.Mutex         // guards conns
	conns map[int]*uacp.Conn // by connection generation
}

// newServer starts the scripted server on an OS-chosen port.
func newServer(ctx context.Context, opts runOptions) (*server, error) {
	ln, err := uacp.Listen(ctx, "opc.tcp://127.0.0.1:0", nil)
	if err != nil {
		return nil, err
	}
	s := &server{
		rec:      &recorder{heldOnCommand: opts.HeldPublishOnCommand, resendOnDrop: opts.ResendsUnackedSeq},
		ln:       ln,
		endpoint: "opc.tcp://" + ln.Addr().String(),
		dropCh:   make(chan struct{}, 1),
		opts:     opts,
		conns:    map[int]*uacp.Conn{},
	}
	go s.acceptLoop(ctx)
	go s.dropWatcher()
	return s, nil
}

// drop commands a TCP reset of the connection the held Publish is outstanding
// on. The session is not told.
func (s *server) drop() {
	select {
	case s.dropCh <- struct{}{}:
	default:
	}
}

// heldPublish is one Publish the server is holding under
// HeldPublishOnCommand: the send onto the connection it arrived on and its
// request handle, which the ServiceFault that answers it has to carry. hint
// is the timeoutHint the Publish carried, in milliseconds, and arrived is
// when the server captured it, so a row can check the hint the way
// OPC 10000-4 §7.32 has a server check it.
type heldPublish struct {
	send    func(ua.Response)
	handle  uint32
	hint    uint32
	arrived time.Time
}

// captureHeldPublish keeps what answering a Publish this server holds
// needs. It is called only under HeldPublishOnCommand, and on every Publish
// the option holds rather than only the first: a client that pipelines has
// several queued, and §5.14.8.1 (see answerHeldPublish) has every one of
// them answered when the last Subscription goes, so answering only the
// first would leave the rest with nothing ever coming back. The one race
// it closes is with the command itself: a Publish whose hold was decided
// before the command fired but that reaches this capture after it gets the
// fault then and there, because nothing would ever answer a hold taken
// once the command has gone out.
func (s *server) captureHeldPublish(send func(ua.Response), handle, hint uint32) {
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	if s.heldFired {
		go send(newServiceFault(handle, s.firedStatus))
		return
	}
	s.held = append(s.held, heldPublish{send: send, handle: handle, hint: hint, arrived: time.Now()})
}

// answerHeldPublish answers every Publish the server is holding with a
// ServiceFault carrying status, on the test's command, and the stream goes
// back to answering every later Publish with fresh data. It reports false
// when no Publish is held for it to answer. The burst is §5.14.8.1's own
// -- "all Publish requests still queued for that Session are de-queued
// and shall be returned with Bad_NoSubscription" -- and the status is the
// test's to name because the row it serves constructs the order the
// de-queued answers land in.
func (s *server) answerHeldPublish(status ua.StatusCode) bool {
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	if len(s.held) == 0 {
		return false
	}
	held := s.held
	s.held = nil
	s.heldFired = true
	s.firedStatus = status
	s.rec.recordHeldAnswered()
	for _, hp := range held {
		go hp.send(newServiceFault(hp.handle, status))
	}
	return true
}

// dropWatcher applies the commanded drop to the connection pinned by heldConn;
// the newest connection could already be a redial.
func (s *server) dropWatcher() {
	<-s.dropCh
	connID := s.rec.heldPublishConn()
	s.mu.Lock()
	conn := s.conns[connID]
	s.mu.Unlock()
	applied := false
	if conn != nil {
		// Marked and timestamped before the close; see recorder.dropAt.
		s.rec.recordDropStarted()
		_ = conn.SetLinger(0)
		applied = conn.Close() == nil
	}
	if applied {
		s.rec.recordDropApplied(s.opts.FurtherLost)
	}
}

func (s *server) acceptLoop(ctx context.Context) {
	for {
		c, err := s.ln.Accept(ctx)
		if err != nil {
			// uacp.Listener.Accept returns an error for a failed UACP
			// handshake as well as for a closed listener, and the two mean
			// opposite things here: one client gave up part way through
			// Hello, or the run is over. Returning on both would end the
			// server for every later connection because one client aborted,
			// and the rows would then fail a client for something the
			// fixture did.
			if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
				return
			}
			continue
		}
		s.rec.recordConn()
		// The silence is armed by the drop having started, the same line
		// RefuseAfterDrop reads below, so a redial the instant the client
		// sees the reset already meets it.
		if s.opts.SilentAfterDrop && s.rec.isDropStarted() {
			go s.holdSilent(ctx, c)
			continue
		}
		// The Hello/Acknowledge handshake is already done, so closing here
		// fails the client's OpenSecureChannel.
		if s.opts.RefuseAfterDrop && s.rec.isDropStarted() {
			_ = c.Close()
			continue
		}
		s.mu.Lock()
		connID := len(s.conns) + 1
		s.conns[connID] = c
		s.mu.Unlock()
		go s.serve(ctx, connID, c)
	}
}

// holdSilent holds a connection the run has gone silent on: it reads and
// discards everything the client sends and answers nothing, for as long as
// the run goes on. The read is the hold -- the connection stays open and the
// client's writes are consumed, so the only end it can meet is one of the two
// ends choosing it, and the hold names which. The client hanging up is
// recorded, because while the run is going the server has answered nothing
// and the client has closed the connection itself, its open having run out
// the request timeout; the run ending is the scenario's own close and
// records nothing.
func (s *server) holdSilent(ctx context.Context, c *uacp.Conn) {
	defer c.Close() // releases the discard read when the run ends
	hungUp := make(chan struct{})
	go func() {
		defer close(hungUp)
		buf := make([]byte, 4096)
		for {
			if _, err := c.Read(buf); err != nil {
				return
			}
		}
	}()
	select {
	case <-hungUp:
		s.rec.recordSilentHangup()
	case <-ctx.Done():
	}
}

func (s *server) serve(ctx context.Context, connID int, c *uacp.Conn) {
	cfg := &uasc.Config{
		SecurityPolicyURI: ua.SecurityPolicyURINone,
		SecurityMode:      ua.MessageSecurityModeNone,
		Lifetime:          uint32(time.Hour / time.Millisecond),
	}
	errch := make(chan error, 8)
	// Channel, sequence and token ids differ per connection.
	sc, err := uasc.NewServerSecureChannel(s.endpoint, c, cfg, errch, uint32(1000+connID), uint32(100*connID+1), uint32(2000+connID))
	if err != nil {
		return
	}
	defer sc.Close()

	// send serialises every write to this connection: the paced Publish
	// responses below go out from goroutines of their own, and one writer is
	// the only thing keeping two of them from interleaving on the channel.
	sendMu := sync.Mutex{}
	send := func(reqID uint32, resp ua.Response) {
		sendMu.Lock()
		defer sendMu.Unlock()
		_ = sc.SendResponseWithContext(ctx, reqID, resp)
	}

	for {
		msg := sc.Receive(ctx)
		if msg == nil || msg.Err != nil {
			return
		}
		req := msg.Request()
		if req == nil {
			continue
		}
		s.rec.recordRequest(connID, req)

		resp := s.answer(connID, req)
		s.rec.recordActivationFault(req, resp)
		if resp == nil {
			// Under HeldPublishOnCommand these held Publishes are the ones
			// the test answers later with answerHeldPublish, so keep what
			// answering each of them needs.
			if _, isPublish := req.(*ua.PublishRequest); isPublish && s.opts.HeldPublishOnCommand {
				s.captureHeldPublish(func(r ua.Response) { send(msg.RequestID, r) },
					req.Header().RequestHandle, req.Header().TimeoutHint)
			}
			continue
		}
		if _, isPublish := req.(*ua.PublishRequest); isPublish {
			// AnswersPublishesAtOnce is the broken server: the answer leaves
			// the moment the request arrives, so nothing on the server paces
			// the stream and the client's own request rate is the only brake
			// on it. See the option.
			if s.opts.AnswersPublishesAtOnce {
				send(msg.RequestID, resp)
				continue
			}
			// Paced off the receive path: the response goes out from a timer
			// of its own, so a Publish waiting out publishPacing delays no
			// other request queued on this connection. It used to sleep here,
			// in the serve loop, where N pipelined Publishes held everything
			// behind them for N times the pacing.
			go func(reqID uint32, resp ua.Response) {
				select {
				case <-ctx.Done():
				case <-time.After(publishPacing):
				}
				send(reqID, resp)
			}(msg.RequestID, resp)
			continue
		}
		send(msg.RequestID, resp)
	}
}

func (s *server) answer(connID int, req ua.Request) ua.Response {
	h := req.Header().RequestHandle
	if usesSession(serviceName(req)) && !s.rec.isActivated(connID) {
		return newServiceFault(h, ua.StatusBadSessionNotActivated)
	}
	if _, isRead := req.(*ua.ReadRequest); isRead && s.opts.RefuseReadAfterDrop && s.rec.isDropStarted() {
		return newServiceFault(h, ua.StatusBadServerHalted)
	}
	switch r := req.(type) {
	case *ua.CreateSessionRequest:
		return &ua.CreateSessionResponse{
			ResponseHeader:        newResponseHeader(h, ua.StatusOK),
			SessionID:             ua.NewNumericNodeID(1, 6000),
			AuthenticationToken:   ua.NewNumericNodeID(0, 7000),
			RevisedSessionTimeout: 60000,
			ServerEndpoints:       []*ua.EndpointDescription{anonymousAuthEndpoint(s.endpoint)},
			ServerSignature:       &ua.SignatureData{},
		}

	case *ua.ActivateSessionRequest:
		// The session survives the drop, so re-activation succeeds.
		return &ua.ActivateSessionResponse{
			ResponseHeader: newResponseHeader(h, ua.StatusOK),
			ServerNonce:    nil,
			Results:        []ua.StatusCode{},
		}

	case *ua.CloseSessionRequest:
		return &ua.CloseSessionResponse{ResponseHeader: newResponseHeader(h, ua.StatusOK)}

	case *ua.ReadRequest:
		return &ua.ReadResponse{
			ResponseHeader: newResponseHeader(h, ua.StatusOK),
			Results: []*ua.DataValue{{
				EncodingMask: ua.DataValueValue,
				Value:        ua.MustVariant([]string{"http://opcfoundation.org/UA/"}),
			}},
		}

	case *ua.CreateSubscriptionRequest:
		s.rec.recordNewSubscription(connID)
		return &ua.CreateSubscriptionResponse{
			ResponseHeader:            newResponseHeader(h, ua.StatusOK),
			SubscriptionID:            SubID,
			RevisedPublishingInterval: r.RequestedPublishingInterval,
			RevisedLifetimeCount:      1000,
			RevisedMaxKeepAliveCount:  10,
		}

	case *ua.CreateMonitoredItemsRequest:
		if r.SubscriptionID == SubID {
			s.rec.recordItemsMonitored()
		}
		results := make([]*ua.MonitoredItemCreateResult, len(r.ItemsToCreate))
		for i, item := range r.ItemsToCreate {
			if s.opts.RejectsMonitoredNode != nil && item != nil && item.ItemToMonitor != nil &&
				item.ItemToMonitor.NodeID != nil &&
				item.ItemToMonitor.NodeID.String() == s.opts.RejectsMonitoredNode.String() {
				// OPC 10000-4 §5.13.2.2 (Table 63): no monitoredItemId
				// unless the item was created.
				results[i] = &ua.MonitoredItemCreateResult{StatusCode: ua.StatusBadNodeIDUnknown}
				continue
			}
			results[i] = &ua.MonitoredItemCreateResult{
				StatusCode:              ua.StatusOK,
				MonitoredItemID:         uint32(i + 1),
				RevisedSamplingInterval: 200,
				RevisedQueueSize:        1,
			}
		}
		return &ua.CreateMonitoredItemsResponse{
			ResponseHeader:  newResponseHeader(h, ua.StatusOK),
			Results:         results,
			DiagnosticInfos: []*ua.DiagnosticInfo{},
		}

	case *ua.DeleteSubscriptionsRequest:
		// The application's own delete, which OPC 10000-4 §5.14.8.1 answers
		// by de-queuing the Session's still-queued Publish requests and
		// returning each with Bad_NoSubscription. The harness grants the
		// delete only under HeldPublishOnCommand -- gopcua's own recreate
		// path sends one too (subscription.go recreate_delete, from
		// client_sub.go), and the runs without the option faulted it
		// unsupported before the option existed, so they still do. The held
		// Publishes' fault is answerHeldPublish's to command, so the row that
		// constructs the order owns the timing, while a Publish that arrives
		// in the empty window this opens is the server's to answer at once,
		// and the Publish arm does.
		if !s.opts.HeldPublishOnCommand {
			return newServiceFault(h, ua.StatusBadServiceUnsupported)
		}
		s.rec.recordSubscriptionsDeleted()
		results := make([]ua.StatusCode, len(r.SubscriptionIDs))
		for i := range results {
			results[i] = ua.StatusOK
		}
		return &ua.DeleteSubscriptionsResponse{
			ResponseHeader:  newResponseHeader(h, ua.StatusOK),
			Results:         results,
			DiagnosticInfos: []*ua.DiagnosticInfo{},
		}

	case *ua.PublishRequest:
		// A Publish that arrives while the Session has no Subscription is
		// answered at once with Bad_NoSubscription, which OPC 10000-4
		// §5.14.8.1 has a conforming server do with it, rather than held for
		// a command that has nothing to do with it. sessionHasNoSubscription
		// reads state kept only under HeldPublishOnCommand, so without the
		// option the check is never taken.
		if s.opts.HeldPublishOnCommand && s.rec.sessionHasNoSubscription() {
			return newServiceFault(h, ua.StatusBadNoSubscription)
		}
		// With nothing monitored there is no data, only keep-alives. Neither
		// arm sleeps: the pacing is serve's, on a timer off the receive path.
		if !s.rec.isAnyMonitored() {
			return s.withAckResults(newKeepAliveResponse(h, s.rec.peekNextSeq(), s.available()), r)
		}
		seq, hold := s.rec.publishStep(connID)
		if hold {
			return nil
		}
		return s.withAckResults(newPublishResponse(h, seq, s.availableWith(seq)), r)

	case *ua.TransferSubscriptionsRequest:
		if s.opts.RefusesTransfer {
			return newServiceFault(h, ua.StatusBadServiceUnsupported)
		}
		results := make([]*ua.TransferResult, len(r.SubscriptionIDs))
		for i := range r.SubscriptionIDs {
			results[i] = &ua.TransferResult{
				StatusCode:               ua.StatusOK,
				AvailableSequenceNumbers: s.available(),
			}
		}
		return &ua.TransferSubscriptionsResponse{
			ResponseHeader:  newResponseHeader(h, ua.StatusOK),
			Results:         results,
			DiagnosticInfos: []*ua.DiagnosticInfo{},
		}

	case *ua.RepublishRequest:
		// A known gap: the subscription id is neither checked here nor kept by
		// recordRequest, which takes only RetransmitSequenceNumber. A client
		// asking for the right numbers against a subscription that never
		// existed therefore scores as a correct walk in
		// republish_asks_for_each_missed_number_test.go and
		// publish_resumes_when_republish_loop_ends_test.go, and as a correct
		// ask in republish_after_reconnect_test.go. It is an oversight rather
		// than a judgement that the id does not matter: a Publish's
		// acknowledgements are recorded with their SubID, and the
		// CreateMonitoredItems arm does check r.SubscriptionID == SubID.
		// Closing it means faulting a mismatch here and keeping the id on
		// requestRecord so those rows can read it.
		if s.opts.RepublishSubInvalid {
			return newServiceFault(h, ua.StatusBadSubscriptionIDInvalid)
		}
		if slices.Contains(s.answerableSeqs(), r.RetransmitSequenceNumber) {
			s.rec.recordRepublished(r.RetransmitSequenceNumber)
			return newRepublishResponse(h, r.RetransmitSequenceNumber)
		}
		return newServiceFault(h, ua.StatusBadMessageNotAvailable)
	}
	// Services the scenario does not script fault.
	return newServiceFault(h, ua.StatusBadServiceUnsupported)
}

// answerableSeqs is every sequence number a Republish gets a notification
// back for. Under RefusesTransfer the server keeps the retransmission queue
// OPC 10000-4 §5.14.1.1 describes: the notification it withheld is in it,
// and so is anything FurtherLost queued behind it. Otherwise the server has no
// message to give back at all. Either way OPC 10000-4 §6.7 names
// Bad_MessageNotAvailable as the status that ends the Republish loop, and that
// is what every other sequence number gets. RepublishSubInvalid is answered
// above this and never reaches it, and runScenario refuses to combine the two,
// so the list is empty whenever that option is set.
//
// runRecord.Answerable is this list, so a test reads the one rule the server
// answers by rather than restating it.
func (s *server) answerableSeqs() []uint32 {
	s.rec.mu.Lock()
	defer s.rec.mu.Unlock()
	return s.answerableSeqsLocked()
}

func (s *server) answerableSeqsLocked() []uint32 {
	if !s.opts.RefusesTransfer {
		return nil
	}
	return s.rec.availableSeqsLocked()
}

// available is what the server tells the client it still has: the list a
// keep-alive and a TransferResult carry, and the one availableWith builds a
// data PublishResponse's list from. It is the recorder's offeredLocked --
// what it retains with everything the client has acknowledged or been handed
// back through Republish taken off -- except under NoRetransmissionQueue,
// where the server keeps no retransmission queue and says so with an empty
// list on every answer, as OPC 10000-4
// §5.14.5.2 requires of such a server and as gopcua's own server does.
//
// runRecord.Offered is this list, so a test reads what the client was told
// rather than restating the rule the server told it by.
func (s *server) available() []uint32 {
	s.rec.mu.Lock()
	defer s.rec.mu.Unlock()
	return s.availableLocked()
}

func (s *server) availableLocked() []uint32 {
	if s.opts.NoRetransmissionQueue {
		return []uint32{}
	}
	return s.rec.offeredLocked()
}

// availableWith is the list a data PublishResponse carries: what the server
// still has, and under AdvertisesSentSequence the sequence number of that
// response as well. The server has just created that notification and has not
// given it away yet, so it is available for retransmission by the same rule as
// everything else in the queue, and it sorts above all of them.
func (s *server) availableWith(seq uint32) []uint32 {
	available := s.available()
	if !s.opts.AdvertisesSentSequence || slices.Contains(available, seq) {
		return available
	}
	return append(available, seq)
}

// withAckResults fills in the Results list of the Publish response it is
// handed, one result per acknowledgement in the request it answers, the way
// OPC 10000-4 §5.14.5.2 pairs the results with the acknowledgements. It is
// RejectsFirstAck's whole mechanism, and it does nothing on every other
// run: without the option, and for a request that acknowledged nothing, the
// response goes back exactly as its constructor built it, Results and all;
// a held Publish gets no response to fill in at all.
func (s *server) withAckResults(resp ua.Response, req *ua.PublishRequest) ua.Response {
	if !s.opts.RejectsFirstAck || resp == nil || len(req.SubscriptionAcknowledgements) == 0 {
		return resp
	}
	pub := resp.(*ua.PublishResponse)
	pub.Results = s.rec.answerAcks(len(req.SubscriptionAcknowledgements))
	return pub
}

// usesSession reports whether a service request counts as using the Session.
// The fixture faults one that arrives before the connection's
// ActivateSession, and session_unused_before_activation_test.go reads the
// same rule: one statement of one domain fact.
func usesSession(service string) bool {
	switch service {
	case "CreateSessionRequest", "ActivateSessionRequest", "CloseSessionRequest",
		"GetEndpointsRequest", "FindServersRequest":
		return false
	}
	return true
}

func serviceName(v any) string {
	return strings.TrimPrefix(fmt.Sprintf("%T", v), "*ua.")
}

func newResponseHeader(handle uint32, status ua.StatusCode) *ua.ResponseHeader {
	return &ua.ResponseHeader{
		Timestamp:          time.Now(),
		RequestHandle:      handle,
		ServiceResult:      status,
		ServiceDiagnostics: &ua.DiagnosticInfo{},
		StringTable:        []string{},
		AdditionalHeader:   ua.NewExtensionObject(nil),
	}
}

// responseStatus is the ServiceResult a response carried. A response with no
// header at all reads as StatusBadInternalError rather than as success: it is
// not an answer the client can act on, and recordActivationFault is the only
// caller, where reading it as success would be the one wrong answer.
func responseStatus(resp ua.Response) ua.StatusCode {
	if h := resp.Header(); h != nil {
		return h.ServiceResult
	}
	return ua.StatusBadInternalError
}

func newServiceFault(handle uint32, status ua.StatusCode) ua.Response {
	return &ua.ServiceFault{ResponseHeader: newResponseHeader(handle, status)}
}

// newNotification builds a notification whose value is its own sequence
// number, so a delivery record shows which one the client received.
func newNotification(seq uint32) *ua.NotificationMessage {
	return &ua.NotificationMessage{
		SequenceNumber: seq,
		PublishTime:    time.Now(),
		NotificationData: []*ua.ExtensionObject{
			ua.NewExtensionObject(&ua.DataChangeNotification{
				MonitoredItems: []*ua.MonitoredItemNotification{{
					ClientHandle: 1,
					Value:        &ua.DataValue{EncodingMask: ua.DataValueValue, Value: ua.MustVariant(int32(seq))},
				}},
				DiagnosticInfos: []*ua.DiagnosticInfo{},
			}),
		},
	}
}

func newPublishResponse(handle, seq uint32, available []uint32) *ua.PublishResponse {
	return &ua.PublishResponse{
		ResponseHeader:           newResponseHeader(handle, ua.StatusOK),
		SubscriptionID:           SubID,
		AvailableSequenceNumbers: available,
		MoreNotifications:        false,
		NotificationMessage:      newNotification(seq),
		Results:                  []ua.StatusCode{},
		DiagnosticInfos:          []*ua.DiagnosticInfo{},
	}
}

// newRepublishResponse hands back a notification the server still has, which
// is how a client recovers one it missed.
func newRepublishResponse(handle, seq uint32) *ua.RepublishResponse {
	return &ua.RepublishResponse{
		ResponseHeader:      newResponseHeader(handle, ua.StatusOK),
		NotificationMessage: newNotification(seq),
	}
}

// newKeepAliveResponse answers a Publish with no data. It carries the sequence
// number the next notification will use.
func newKeepAliveResponse(handle, nextSeq uint32, available []uint32) *ua.PublishResponse {
	return &ua.PublishResponse{
		ResponseHeader: newResponseHeader(handle, ua.StatusOK),
		SubscriptionID: SubID,
		NotificationMessage: &ua.NotificationMessage{
			SequenceNumber:   nextSeq,
			PublishTime:      time.Now(),
			NotificationData: []*ua.ExtensionObject{},
		},
		AvailableSequenceNumbers: available,
		Results:                  []ua.StatusCode{},
		DiagnosticInfos:          []*ua.DiagnosticInfo{},
	}
}

func anonymousAuthEndpoint(url string) *ua.EndpointDescription {
	return &ua.EndpointDescription{
		EndpointURL: url,
		Server: &ua.ApplicationDescription{
			ApplicationURI:  "urn:reconnect:server",
			ProductURI:      "urn:reconnect:server",
			ApplicationName: ua.NewLocalizedText("reconnect"),
			ApplicationType: ua.ApplicationTypeServer,
			DiscoveryURLs:   []string{url},
		},
		SecurityMode:      ua.MessageSecurityModeNone,
		SecurityPolicyURI: ua.SecurityPolicyURINone,
		UserIdentityTokens: []*ua.UserTokenPolicy{{
			PolicyID:  "anonymous_none",
			TokenType: ua.UserTokenTypeAnonymous,
		}},
		TransportProfileURI: "http://opcfoundation.org/UA-Profile/Transport/uatcp-uasc-uabinary",
	}
}

// runOptions configures one scenario run.
type runOptions struct {
	// RefuseAfterDrop closes every connection accepted once the drop has started.
	RefuseAfterDrop bool
	// RefuseReadAfterDrop answers every Read with Bad_ServerHalted once the
	// drop has started. The connection, the secure channel and the
	// activation still succeed, so a client that restores its Session then
	// fails at UpdateNamespaces, a step after the channel is open.
	RefuseReadAfterDrop bool
	// RefusesTransfer selects the other server this package scripts: one that
	// answers TransferSubscriptions with Bad_ServiceUnsupported, as gopcua's
	// own server does, and that still holds the notification it withheld, so a
	// Republish asking for that sequence number gets it back. The default
	// server is the opposite on both counts.
	RefusesTransfer bool
	// FurtherLost is how many notifications beyond the held one the server
	// creates as the drop is applied and keeps in its retransmission queue,
	// never having reached the client. They give a Republish loop a range to
	// walk; see the package comment. Only the RefusesTransfer server answers a
	// Republish at all, so on the other one this changes nothing but the
	// sequence numbers the stream resumes at.
	FurtherLost int
	// RepublishSubInvalid answers every Republish with
	// Bad_SubscriptionIdInvalid, the status OPC 10000-4 §6.7 makes the Client
	// answer by creating a new Subscription. It cannot be combined with
	// RefusesTransfer: both decide what a Republish is answered with, and
	// runRecord.Answerable could then say neither.
	RepublishSubInvalid bool
	// NoRetransmissionQueue makes the server say it keeps no retransmission
	// queue: every PublishResponse and every TransferResult carries an empty
	// availableSequenceNumbers. OPC 10000-4 §5.14.5.2 gives that list its
	// meaning, and gopcua's own server is one of these. It cannot be combined
	// with RefusesTransfer, which selects the server that does keep the queue
	// and hands notifications back out of it.
	NoRetransmissionQueue bool
	// AdvertisesSentSequence puts the sequence number of a data PublishResponse
	// into that response's own availableSequenceNumbers, which OPC 10000-4
	// §5.14.5.2 requires of a server that keeps a retransmission queue: the
	// list holds everything available for retransmission "including the
	// sequence number of this response if it is not a keep-alive Message".
	// Without it the fixture advertises nothing until it has withheld
	// something, so the one notification it hands over before the drop arrives
	// with an empty list, and a client that reads the list acknowledges
	// nothing in the whole run. It cannot be combined with
	// NoRetransmissionQueue, which is the server that keeps no queue to
	// advertise.
	AdvertisesSentSequence bool
	// RejectsFirstAck makes the server answer the first acknowledgement it
	// ever answers with Bad_SequenceNumberUnknown and every later one with
	// StatusOK, one result per acknowledgement in the request the way
	// OPC 10000-4 §5.14.5.2 pairs them. The option exists for the server that
	// has dropped a notification but keeps the rest of its queue: it rejects
	// one acknowledgement and keeps advertising, so the client's requirement
	// to acknowledge what it receives does not end with the rejection. The
	// count is of answered acknowledgements: a held Publish is never answered
	// with acknowledgement results at all - on the drop runs nothing answers
	// it, and on the HeldPublishOnCommand run the fault that answers it
	// carries none - so an acknowledgement it carried is not rejected but
	// withheld. It cannot be combined with NoRetransmissionQueue, whose empty
	// list tells the client to acknowledge nothing while later Good results
	// would tell it the opposite. Without the option every Publish response
	// keeps the empty Results list it has always carried.
	RejectsFirstAck bool
	// RejectsMonitoredNode, when set, makes the server refuse every
	// MonitoredItem created on that node: the CreateMonitoredItems call is
	// answered Good, and that item's result carries Bad_NodeIdUnknown and no
	// monitoredItemId, the operation-level refusal of OPC 10000-4 §5.13.2.4
	// (Table 65). Every other item is created as before.
	RejectsMonitoredNode *ua.NodeID
	// HeldPublishOnCommand holds the stream's second Publish - the first
	// after the first answered one, whose notification the run withholds -
	// and answers it with nothing until the test calls answerHeldPublish,
	// which faults every Publish the server is holding with a status the
	// test names and starts the stream answering every later Publish with
	// fresh data again; see answerHeldPublish for the clause behind the
	// burst and publishStep for the restart. The DeleteSubscriptions arm
	// grants the delete only under it, and a Publish that arrives in the
	// empty Session it leaves is faulted Bad_NoSubscription at once, while
	// one that arrives after the CreateSubscription that follows is
	// answered rather than held, so the replacement is served from its own
	// first Publish on. Nothing the option adds is reachable with it unset:
	// gopcua's own recreate path sends a DeleteSubscriptions too
	// (subscription.go recreate_delete, from client_sub.go), and the runs
	// without the option keep faulting it unsupported. gopcua keeps one
	// Publish outstanding and is blocked inside the held one throughout, so
	// none of this changes what gopcua is scored on. The run shape is the
	// test's own rather than runScenario's, because that one is the drop's.
	HeldPublishOnCommand bool
	// AnswersPublishesAtOnce makes the server answer every Publish the
	// moment it arrives, instead of publishPacing later. This is not a
	// conforming server: OPC 10000-4 §5.14.1.1(c) has one queue each Publish
	// and answer at most one per Subscription per publishing cycle ("Publish
	// requests are normally queued to the Session as they are received, and
	// one is de-queued and processed by a Subscription related to this
	// Session for each publishing cycle, if there are Notifications to
	// report"), and §5.14.5.1 makes that queueing
	// the expectation the client's request rate rests on ("It is expected
	// that the Publish requests are queued in the Server") while allowing the
	// client to send at whatever rate it likes ("the Client may wish to issue
	// a Publish request immediately after creating a Subscription, and
	// thereafter, immediately after receiving a Publish response"). This
	// server also never returns Bad_TooManyPublishRequests, §5.14.5.1's own
	// brake on an unbounded request rate. §5.14.1.1 has a Client be
	// prepared for the answers regardless ("A Client shall be prepared for
	// receiving Publish responses for a Subscription more frequently than the
	// corresponding publishing interval"), and the row that owns this option
	// scores that preparedness: with nothing on the server pacing or refusing
	// the stream, the client's request rate is the only brake left. Servers
	// that answer every Publish at once exist; the row exists because one of
	// them was measured burning a client core. The default answers stay
	// paced, because every other run in this package holds a Publish or
	// answers one per publishing cycle, and would otherwise flood its own
	// request log the way the publishPacing comment describes.
	AnswersPublishesAtOnce bool
	// SilentAfterDrop makes the server go silent once the drop has started:
	// every connection it accepts from then on completes the
	// Hello/Acknowledge handshake and is then held open with no answer,
	// reading and discarding everything the client sends, so the client's
	// OpenSecureChannel runs out its request timeout against a connection
	// that is alive on the server's side. The hold is a silence and not a
	// close because a close is a different test: a connection the server
	// closes hands the client io.EOF and the client tears the channel down
	// itself, which is RefuseAfterDrop's server; a connection the server
	// holds leaves the channel's fate to the client alone, and that is the
	// behaviour the rows that own this option score.
	//
	// NOT-TESTED.md names the capability in its table -- "a run that goes
	// silent without closing the transport" -- and the behaviour that table
	// row blocks stays blocked even with this option, for the reason the
	// same file's keep-alive paragraph gives: that row needs a stream that
	// stalls while the subscription's own connection is live, and readings
	// that are not anchored on DropAt and DropConn, while this silence arms
	// only after a drop -- so it is a reconnect attempt's open that meets
	// it, never a held Publish. It cannot be combined with RefuseAfterDrop,
	// which ends every post-drop connection at once while this holds each
	// one open.
	SilentAfterDrop bool
	// ReconnectInterval is the client's wait between reconnection attempts;
	// zero means 100ms.
	ReconnectInterval time.Duration
	// Settle is how long to wait after the drop before snapshotting; zero means
	// settleDefault.
	Settle time.Duration
	// ResendsUnackedSeq has the server answer the first Publish it answers
	// after the drop with the last notification the client received before
	// it, instead of a fresh one. That notification's acknowledgement went
	// over the wire inside the Publish the server is holding the answer to,
	// and the drop took the connection before that Publish was answered, so
	// the acknowledgement never took effect and the notification is still
	// in the server's retransmission queue: OPC 10000-4 §5.14.1.1 has the
	// server keep an unacknowledged notification available for
	// retransmission, and §5.14.1.4 identifies a notification by its
	// sequence number, so what the client receives is a repeat of one it
	// already delivered and not a new notification. The stream goes on with
	// fresh numbers after it. It cannot be combined with NoRetransmissionQueue,
	// whose server keeps no retransmission queue to re-send out of.
	ResendsUnackedSeq bool
}

// streamWithHeldPublish subscribes c to the monitored node, records every
// delivered notification in srv's recorder, and waits until the stream is
// live and the server is holding a Publish for a drop to land on. It
// returns "" or the reason the stream could not be brought to that point.
// runScenario and the Close row both call it.
func streamWithHeldPublish(ctx context.Context, c *opcua.Client, srv *server) string {
	notifs := make(chan *opcua.PublishNotificationData, 32)
	sub, err := c.Subscribe(ctx, &opcua.SubscriptionParameters{Interval: 200 * time.Millisecond}, notifs)
	if err != nil {
		return fmt.Sprintf("subscribing: %v", err)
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
		return fmt.Sprintf("monitoring the item: %v", err)
	}

	// Wait until the stream is live: the application's callback has received
	// a notification.
	deadline := time.After(10 * time.Second)
	for {
		if srv.rec.deliveryCount() > 0 {
			break
		}
		select {
		case <-deadline:
			return "no notification reached the application before the drop command"
		case <-time.After(20 * time.Millisecond):
		}
	}

	// Wait until the server is holding a Publish, so that its notification
	// cannot reach the client before the drop.
	heldDeadline := time.After(10 * time.Second)
	for {
		if srv.rec.heldPublishSeq() != 0 {
			break
		}
		select {
		case <-heldDeadline:
			return "the client never left a publish outstanding for the server to hold; the loss could not be constructed"
		case <-time.After(10 * time.Millisecond):
		}
	}
	return ""
}

// runScenario drives one reconnect scenario against the scripted server and
// returns the runRecord the test reads. It never aborts: a stage it could not
// reach is recorded in HarnessErr.
func runScenario(opts runOptions) (out runRecord) {
	if opts.RepublishSubInvalid && opts.RefusesTransfer {
		out.HarnessErr = "RepublishSubInvalid and RefusesTransfer both decide what a Republish is " +
			"answered with, so runRecord.Answerable could not say what the server would have handed back"
		return out
	}
	if opts.AdvertisesSentSequence && opts.NoRetransmissionQueue {
		out.HarnessErr = "AdvertisesSentSequence has the server advertise the notification it is " +
			"sending and NoRetransmissionQueue has it advertise nothing at all, so the server would " +
			"have been telling the client two different things"
		return out
	}
	if opts.NoRetransmissionQueue && opts.RefusesTransfer {
		out.HarnessErr = "NoRetransmissionQueue says the server keeps no retransmission queue and " +
			"RefusesTransfer selects the server that keeps one and hands notifications back out of " +
			"it, so the server would have been telling the client two different things"
		return out
	}
	if opts.RejectsFirstAck && opts.NoRetransmissionQueue {
		out.HarnessErr = "NoRetransmissionQueue advertises nothing, which tells the client to " +
			"acknowledge nothing, and RejectsFirstAck answers the acknowledgements after the first " +
			"with Good, which tells it the opposite, so the server would have been telling the " +
			"client two different things"
		return out
	}
	if opts.ResendsUnackedSeq && opts.NoRetransmissionQueue {
		out.HarnessErr = "ResendsUnackedSeq re-sends out of a retransmission queue and " +
			"NoRetransmissionQueue is the server that keeps none, so the server would " +
			"have been telling the client two different things"
		return out
	}
	if opts.SilentAfterDrop && opts.RefuseAfterDrop {
		out.HarnessErr = "SilentAfterDrop holds every connection accepted after the drop open " +
			"and answers nothing, and RefuseAfterDrop closes each at once, so the server would " +
			"have been telling the client two different things"
		return out
	}
	if opts.Settle == 0 {
		opts.Settle = settleDefault
	}
	if opts.ReconnectInterval == 0 {
		opts.ReconnectInterval = 100 * time.Millisecond
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := newServer(ctx, opts)
	if err != nil {
		out.HarnessErr = fmt.Sprintf("the scripted server could not start: %v", err)
		return out
	}
	defer func() { srv.ln.Close() }()

	var (
		statesMu sync.Mutex
		states   []opcua.ConnState
	)
	defer func() {
		statesMu.Lock()
		out.States = append([]opcua.ConnState(nil), states...)
		statesMu.Unlock()
	}()

	c, err := opcua.NewClient(srv.endpoint,
		opcua.SecurityMode(ua.MessageSecurityModeNone),
		opcua.AutoReconnect(true),
		opcua.ReconnectInterval(opts.ReconnectInterval),
		opcua.RequestTimeout(3*time.Second),
		opcua.DialTimeout(3*time.Second),
		opcua.StateChangedFunc(func(st opcua.ConnState) {
			statesMu.Lock()
			states = append(states, st)
			statesMu.Unlock()
		}),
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

	if why := streamWithHeldPublish(ctx, c, srv); why != "" {
		out.HarnessErr = why
		return out
	}

	srv.drop()
	dropDeadline := time.After(2 * time.Second)
	for {
		if srv.rec.isDropApplied() {
			out.DropAt = srv.rec.dropStartedAt()
			out.DropConn = srv.rec.heldPublishConn()
			break
		}
		select {
		case <-dropDeadline:
			out.HarnessErr = "the commanded transport drop never applied"
			return out
		case <-time.After(10 * time.Millisecond):
		}
	}

	// One notification is lost, not several: see the package comment. The
	// check guards the fixture itself, so the requests recorded up to the
	// drop go with the failure: a held notification that is not the last one
	// created is a fixture bug, and the timeline shows which requests
	// produced it.
	if held, created := srv.rec.heldPublishSeq(), srv.rec.seqCreatedAtDrop(); held != created {
		out.HarnessErr = fmt.Sprintf("the server held notification %d back and created %d more before the "+
			"drop, so more than the one notification the tests describe was lost (requests up to "+
			"the drop: %s)",
			held, created-held, srv.rec.requestTimelineAtDrop())
		return out
	}

	time.Sleep(opts.Settle)

	srv.snapshot(&out)
	return out
}

// waitOn polls ok until it holds and returns "" then, or the reason when the
// deadline passes first.
func waitOn(reason string, ok func() bool) string {
	deadline := time.After(10 * time.Second)
	for !ok() {
		select {
		case <-deadline:
			return reason
		case <-time.After(10 * time.Millisecond):
		}
	}
	return ""
}

// The silent-dial rows -- open_times_out_is_torn_down_test.go and
// retrying_against_a_silent_server_accumulates_nothing_test.go -- score
// what a wire record cannot carry: a channel whose open never completed
// leaves no request on the log, and the goroutine it leaves behind is the
// whole behaviour. Their witness is here, and the two rows share it.
const (
	// silentRequestTimeout is the RequestTimeout the silent-dial rows give
	// the client they score. It is how long an open against the post-drop
	// silence takes to fail, so it sets the pace of both rows' runs: one
	// timeout per attempt, and a reconnect interval shorter than it
	// between attempts.
	silentRequestTimeout = 1 * time.Second

	// silentDialTimeout is the DialTimeout the silent-dial rows give the
	// client they score. A connect that failed in its handshake instead
	// of its open ran to this and never created a channel, so it is also
	// the ceiling on a scored connect: at or past it the run declined,
	// having asked no teardown of the client.
	silentDialTimeout = 3 * time.Second

	// teardownGrace is how long a secure channel dispatcher that is on its
	// way out may take to be gone, once the client that started it has been
	// closed. It is the bound the silent-dial rows score their teardown
	// within; a dispatcher still running past it has outlived every
	// teardown the client owes, which is the leak.
	teardownGrace = 5 * time.Second

	// dispatcherStackMark identifies a secure channel dispatcher goroutine
	// in a stack dump. The module path prefix may vary; the
	// package-qualified function name does not.
	dispatcherStackMark = "uasc.(*SecureChannel).dispatcher("
)

// dispatcherCount returns how many secure channel dispatcher goroutines are
// running and the stack dump it counted them in. The witness counts
// goroutines, never CPU: a leaked dispatcher spins and burns a core, but a
// core is the machine's to account for and a goroutine is the client's own
// resource, alive or gone.
func dispatcherCount() (n int, dump string) {
	buf := make([]byte, 1<<20)
	for {
		written := runtime.Stack(buf, true)
		if written < len(buf) {
			dump := string(buf[:written])
			return strings.Count(dump, dispatcherStackMark), dump
		}
		buf = make([]byte, 2*len(buf)) // the dump did not fit: grow and retry
	}
}

// dispatcherBlock returns the first whole goroutine stack of dump that is
// running a secure channel dispatcher, the one a failure reports as its
// evidence. It returns the empty string when there is none.
func dispatcherBlock(dump string) string {
	at := strings.Index(dump, dispatcherStackMark)
	if at < 0 {
		return ""
	}
	// The dump runs whole goroutine blocks together, "goroutine N ..."
	// separated by a blank line, so the block the dispatcher is in runs from
	// the goroutine header above the mark to the next one below it.
	start := strings.LastIndex(dump[:at], "\ngoroutine ")
	if start < 0 {
		start = 0 // the dispatcher is in the dump's first block
	} else {
		start++
	}
	if end := strings.Index(dump[start:], "\n\ngoroutine "); end >= 0 {
		return dump[start : start+end]
	}
	return dump[start:]
}

// dispatchersSettle waits for the count of secure channel dispatcher
// goroutines to come back down to baseline and reports how many are still
// above it once grace has passed. It is the scored bound of the two
// silent-dial rows and not a liveness gate, which is why it is not waitOn:
// waitOn's deadline is the suite's own ten seconds for a stream to come
// live, while grace is the row's own name for how long a teardown may take.
// The rows count against a baseline of their own run rather than against
// zero, because a dispatcher some earlier test leaked is alive in the count
// the whole run through and is none of this run's to answer for. The dump
// comes back with the count so the failure that reports it can show one
// dispatcher whole.
func dispatchersSettle(baseline int, grace time.Duration) (left int, dump string) {
	deadline := time.Now().Add(grace)
	for {
		now, d := dispatcherCount()
		if now <= baseline {
			return 0, ""
		}
		if time.Now().After(deadline) {
			return now - baseline, d
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The retry rows, retry_delay_after_failed_open_test.go and
// retry_delay_after_failed_session_step_test.go, share these.
const (
	shortInterval = 300 * time.Millisecond
	longInterval  = 1200 * time.Millisecond

	// settleRetries replaces settleDefault for these runs: long enough for
	// about eleven attempts at the short interval and three at the long one.
	settleRetries = 3500 * time.Millisecond

	// minRetryAttempts is the fewest attempts that give one gap to measure.
	minRetryAttempts = 2
)

// A tripwire for the retry window, not a check: all of it is constants,
// so a settleRetries shortened, or a longInterval lengthened, until the
// window no longer holds minRetryAttempts fails the build rather than a
// run. The long
// interval is the binding one; the short one is well inside the window.
//
// It budgets a whole interval more than the attempts need: minRetryAttempts
// attempts leave minRetryAttempts-1 gaps between them, and the extra
// interval is slack for the time the client spends noticing the drop
// before the first attempt, which no gap covers.
const _ = uint64(settleRetries - minRetryAttempts*longInterval)

// smallestGap reports the smallest gap between the connection attempts the
// client made after the drop, and how many it made. It reads AcceptedAt rather
// than request connections because a refused attempt leaves no request. Below
// minRetryAttempts there is no gap to measure and smallest is zero.
func smallestGap(run runRecord) (smallest time.Duration, attempts int) {
	var at []time.Time
	for _, a := range run.AcceptedAt {
		if a.After(run.DropAt) {
			at = append(at, a)
		}
	}
	if len(at) < minRetryAttempts {
		return 0, len(at)
	}

	smallest = at[1].Sub(at[0])
	for i := 2; i < len(at); i++ {
		if gap := at[i].Sub(at[i-1]); gap < smallest {
			smallest = gap
		}
	}
	return smallest, len(at)
}
