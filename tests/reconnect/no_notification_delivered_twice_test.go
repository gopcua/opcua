//go:build conformance

// A client does not hand the application a notification the server has
// already delivered when it re-sends it in answer to a Publish. OPC
// 10000-4 §5.14.1.4 identifies a notification by its
// sequence number, and §5.14.6's Republish service returns exactly the
// notification a sequence number names, so the pair of subscription and
// sequence number is a notification's identity: a client that delivers the
// same number twice hands the application one notification as two. A server
// with a retransmission queue sends a number again whenever its
// acknowledgement did not take -- §5.14.1.1 keeps an unacknowledged
// notification available for retransmission -- and a reconnected client
// meets such repeats as a matter of course, because a drop can take the
// acknowledgement over the wire with it, so recognizing a repeat is the
// client's and not the application's to do.
//
// The neighbouring rows.
// missed_notification_recovered_when_transfer_refused_test.go runs the same
// server and scores the Republish walk that recovers the notification the
// server withheld; this row scores what the client does with the opposite
// case, a notification the server still has because the client already
// received it. no_acknowledgements_when_nothing_is_available_test.go is
// the one row that still carries a knownBug constant today.
//
// The scripted server is the RefusesTransfer one with ResendsUnackedSeq: the
// subscription survives the drop, the client recovers the withheld number
// through Republish, and the first Publish the server answers after the
// drop carries the last number the client received before it, whose
// acknowledgement went over the wire inside the Publish the server was
// holding. See harness.go.
//
// The row asserts the outcome: no sequence number reaches the application's
// own callback twice in the whole run, the re-sent one included. It does not
// assert what the client acknowledged -- a repeat may be acknowledged again,
// since its first acknowledgement never took effect -- and it does not score
// the walk, which missed_notification_recovered_when_transfer_refused_
// test.go owns. A run whose client delivered nothing past the withheld
// number is declined: such a client may have suppressed the re-sent one or
// never received it, and the run cannot tell the two apart.
//
// The reference stacks were not read. What would settle each is whether it
// keeps, per subscription, the sequence numbers it has already delivered
// and drops a repeat before the application's callback.
//
// The republish walk's own ordering, a watermark that must not move
// backwards when it restores a number below one an in-flight Publish
// delivered, would need a new fixture arm to score and is out of scope
// here; a unit test in client_sub_test.go covers the rule instead.
//
// gopcua passes this row. The defect was measured on main 55151a8:
// handleNotification_NeedsSubMuxLock (client_sub.go) logged "Data loss?" on
// a sequence number it was not expecting and delivered it anyway, and the
// fix suppresses a number at or behind the last one the client delivered
// while still acknowledging it, so the server can drop it from its
// retransmission queue.

package reconnect

import (
	"slices"
	"testing"
)

func TestNoNotificationDeliveredTwice(t *testing.T) {
	run := runScenario(runOptions{RefusesTransfer: true, ResendsUnackedSeq: true})

	if why := setupFailed(run); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}
	if why := reconnectSetupFailed(run); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}
	if why := resendReachedSetupFailed(run); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	dups := duplicateDeliveries(run)

	switch {
	case len(dups) > 0:
		t.Errorf("the server re-sent notification %d and the client delivered %v twice, so it "+
			"handed the application one notification as two", run.ResentSeq, dups)
	default:
		t.Logf("the server re-sent notification %d, and the client delivered every notification "+
			"exactly once (the client received %d notifications in all)", run.ResentSeq, len(run.Deliveries))
	}
}

// duplicateDeliveries is every sequence number the application's own
// callback received more than once, ascending. The count spans the whole
// run rather than the part after the drop: the re-sent number was delivered
// before the drop, so its repeat is a pair of deliveries that straddles the
// drop, and a reader that counted only one side of it would find nothing.
func duplicateDeliveries(run runRecord) []uint32 {
	counts := map[uint32]int{}
	for _, d := range run.Deliveries {
		counts[d.Seq]++
	}
	var dups []uint32
	for seq, n := range counts {
		if n > 1 {
			dups = append(dups, seq)
		}
	}
	slices.Sort(dups)
	return dups
}

// resendReachedSetupFailed reports why the run cannot say whether the client
// suppressed the re-sent notification, or "" if it can. The server answered
// a Publish with it, so a client that delivered a notification created past
// the withheld one had already received the re-send: that notification was
// the answer to a later Publish than the re-send was, and the connection
// was live for both. A client that delivered no such notification may never
// have received the re-send at all, and its clean delivery list would then
// be worth nothing.
func resendReachedSetupFailed(run runRecord) string {
	if run.ResentSeq == 0 {
		return "the scripted server never answered a Publish with the notification it was still " +
			"holding in its retransmission queue, so no repeat ever went over the wire"
	}
	for _, d := range run.Deliveries {
		if d.Seq > run.HeldSeq {
			return ""
		}
	}
	return "the client delivered no notification the server created past the withheld one, so it " +
		"may never have received the re-sent one, and nothing it did with repeats can be scored"
}
