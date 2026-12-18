//go:build conformance

// A request whose send blocks on a peer that has stopped reading gives
// up at its caller's deadline: the client arms each chunk's write
// deadline from the request timeout capped by the caller's context
// deadline, so the call returns to its caller when that deadline passes
// and not when the request timeout does. The request timeout is the
// clock the client puts on the wire - the timeoutHint in the
// RequestHeader, OPC 10000-4, tells the server how long the client
// will wait for the answer - and OPC 10000-6 §6.7.2 governs how one
// request spans chunks; neither says when a client stops writing one,
// and no OPC UA clause binds this behaviour. What the row scores is the
// Go contract's deadline half: "A Context with a deadline is canceled
// after the deadline passes." (go/src/context/context.go:16 in go1.27.5,
// read from go env GOROOT; the transport package's deadline row quotes
// the same line for the handshake). Before
// https://github.com/gopcua/opcua/pull/975 the send armed each chunk's
// write deadline from the request timeout alone, so with the request
// timeout an hour and the caller's deadline four seconds, the call
// stayed blocked in its write until the hour passed.
//
// Neighbouring rows:
// security_token_lifetime_is_measured_from_receipt_test.go and
// expired_security_token_is_rejected_test.go score the token lifecycle
// around the channel; service_fault_leaves_the_channel_open_test.go
// scores the channel's survival of an answer,
// received_sequence_number_is_verified_test.go its verification of the
// chunks it receives, and
// late_fault_fails_only_its_own_request_test.go which of the requests
// in flight a fault for one of them fails. All five score what arrives
// over the wire from the peer, and none reaches this row's case: the
// shared peer reads and answers every request the client sends.
// never_written_request_consumes_no_sequence_number_test.go also scores
// the channel's own send, the numbers on the chunks it writes, where
// this row scores what the caller's blocked call does when the peer
// stops reading.
//
// The row runs against the scripted peer from harness.go, under
// SecurityPolicy None, with the hour-long token no renewal interrupts.
// The peer stalls: the script's answer hook closes the row's armed
// channel once it has decoded the row's arming Read and then blocks on
// the row's stall channel, so the peer's read loop never reaches any
// byte after it. The held-answer precedent is the lifetime row's
// createSessionDelay, and like it the stall is the row's own stimulus,
// not a bound the harness owns. The arming Read is the first MSG the
// channel-only client sends, so the stall is armed before the scored
// request's first chunk reaches the socket: the connection hands the
// peer its bytes in order, and the armed channel tells the row the
// hook has fired before it sends anything the stall must hold back.
// The scored request is a Write whose one ByteString value is
// bigWriteSize bytes, so it spans hundreds of chunks - 64 MiB is far
// past any socket buffer a kernel hands loopback unconfigured, so the
// write blocks a few hundred kilobytes in rather than the row hoping
// for a buffer small enough to notice. The client is the real
// opcua.Client, launched by the row under SecurityPolicy None with a
// request timeout of an hour and AutoReconnect(false) - nothing in the
// story reconnects, and the row does not score a redial - and the
// channel opens through the harness's openChannel. See harness.go.
//
// The row asserts that the Write returns within verdictMargin after
// its context's deadline, scoring the return's wall-clock stamp
// against the deadline the way the transport package's deadline row
// scores Dial's. It deliberately asserts nothing about the error the
// call returns - a fixed tree surfaces the write failure the expired
// connection deadline induces, and the contract fixes that the call
// returns, not the wording - and nothing about how many chunks reached
// the peer, because the stalled peer reads none of them: the row
// cannot see the block itself, only the return, which is why the
// request is big enough that the block is certain. It declines, and
// does not score, when the fixture fails its half: the peer not
// decoding the arming Read within armingBound means the stall was
// never armed and the blocked send the row scores cannot be
// constructed, and the harness's setupCheck split covers the rest, a
// dial that never opened included. A frame the harness flags as the
// client's own bytes is not a decline: the setup check reports it as
// gopcua's behaviour and the row scores it with t.Errorf. A return
// stamped before the deadline is a red the row names: the peer was
// alive and silent, so a library that gave up before the context did
// is the library's own doing. The client has no close of its own here:
// on an unfixed tree the scored call is still blocked when the row has
// its verdict, and the peer's teardown in t.Cleanup closes the
// connection and releases it, the transport package's own pattern for
// a call left blocked.
//
// No reference stack has been read for this behaviour: the deadline is
// the Go contract's, which the C and Java stacks do not carry, and
// that is the transport package's finding for the same contract on
// the handshake.
package securechannel

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

const (
	// armingMark is the MaxAge the row's arming Read is stamped with: a
	// fractional value no Read of the library's carries - the service
	// fault row marks its Reads the same way - so the script stalls on
	// exactly the row's own request and the stall cannot arm on
	// anything the library sends for itself.
	armingMark = 4242.5

	// bigWriteSize is the size of the ByteString the scored Write
	// carries, in bytes. It is load-bearing as a size and nothing
	// else: the row scores no value the request carries, only how the
	// call's send behaves once the request is far larger than the
	// connection's buffers. 64 MiB sits far past any socket buffer a
	// kernel hands a loopback connection it was not configured for, so
	// the send blocks a few hundred kilobytes in on any plausible
	// machine and the row never depends on a buffer being small.
	bigWriteSize = 64 << 20

	// callerDeadline is how long before its context's deadline the
	// scored Write is issued. The fixed tree encodes the request and
	// fills the connection's buffers in well under a second, so the
	// deadline lands while the send is blocked in its write; the four
	// seconds are the margin a loaded machine takes to get there, not a
	// timing assumption about the library.
	callerDeadline = 4 * time.Second

	// verdictMargin is how far past the context's deadline the verdict
	// window runs: the connection deadline a fixed tree arms fires at
	// the deadline itself, and the margin is what the error takes to
	// travel back to the caller on a loaded machine, never the thing
	// the verdict waits on.
	verdictMargin = 2 * time.Second

	// armingBound is how long the row waits for the peer to decode the
	// arming Read. The peer reads it in milliseconds on loopback, so
	// the bound is a safety margin against a loaded machine and its
	// passing means the stall was never armed, a decline and not a
	// score.
	armingBound = 2 * time.Second

	// stallDialBound is the bound the row passes the harness's openChannel.
	// A channel opens in well under a second on loopback; the bound
	// only keeps a wedge from holding the row.
	stallDialBound = 6 * time.Second

	// stallRequestTimeout is the request timeout the row launches its client
	// with: an hour, far past the caller's deadline, so on a tree that
	// arms the chunk write deadlines from the request timeout alone the
	// blocked send outlives the row's whole verdict window and the row
	// can tell that tree from a fixed one.
	stallRequestTimeout = time.Hour
)

func TestABlockedSendGivesUpAtTheCallersDeadline(t *testing.T) {
	// The stall: the answer hook fires on the peer's serve goroutine
	// once, on the arming Read; it signals the row and then holds the
	// peer's read loop until the row's teardown releases it. The Once
	// guards the close - the hook cannot fire for the arming Read twice,
	// and the guard says so in code.
	var armedOnce sync.Once
	armed := make(chan struct{})
	stall := make(chan struct{})
	release := func() { close(stall) }

	token := channelToken{
		channelID: 1,
		tokenID:   1,
		createdAt: time.Now(),
		lifetime:  uint32(time.Hour / time.Millisecond),
	}
	peer, teardown, why := startPeer(peerScript{
		issue: token,
		renew: token,
		answer: func(req ua.Request, reqID uint32) ua.Response {
			if isArmingRead(req) {
				armedOnce.Do(func() { close(armed) })
				<-stall
			}
			return nil
		},
	})
	t.Cleanup(release)
	t.Cleanup(teardown)
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	client, err := opcua.NewClient("opc.tcp://"+peer.addr(),
		opcua.SecurityPolicy(ua.SecurityPolicyURINone),
		opcua.SecurityMode(ua.MessageSecurityModeNone),
		opcua.AutoReconnect(false),
		opcua.RequestTimeout(stallRequestTimeout),
	)
	if err != nil {
		t.Fatalf("could not set the test up: build the client: %v", err)
	}

	if why, fromGopcua := openChannel(client, peer, stallDialBound); why != "" {
		if fromGopcua {
			t.Errorf("gopcua's own behaviour made this run unscoreable: %s", why)
			return
		}
		t.Fatalf("could not set the test up: %s", why)
	}

	// Arm the stall: the arming Read's send completes - it is one small
	// chunk - and its response never comes, so the call parks in the
	// client's own wait until the row's teardown ends it. The row does
	// not score the call; only the peer's decoding of it matters, and
	// the armed channel says the hook fired.
	armingCtx, armingCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer armingCancel()
	go func() { _, _ = client.Read(armingCtx, armingRead()) }()
	select {
	case <-armed:
	case <-time.After(armingBound):
		t.Fatalf("could not set the test up: the peer did not decode "+
			"the arming Read within %v, so the stall was never armed "+
			"and the blocked send this row scores cannot be constructed",
			armingBound)
	}

	// The scored call: the big Write, issued against its own deadline.
	// It runs on its own goroutine because on an unfixed tree it stays
	// blocked past the row's whole verdict window, and the row must be
	// free to score that.
	deadline := time.Now().Add(callerDeadline)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	out := make(chan sendOutcome, 1)
	go func() {
		_, err := client.Write(ctx, bigWrite())
		out <- sendOutcome{err: err, at: time.Now()}
	}()

	o, returned := awaitSend(out, time.Until(deadline.Add(verdictMargin)))

	if why, fromGopcua := peer.setupCheck(); why != "" {
		if fromGopcua {
			t.Errorf("gopcua's own behaviour made this run unscoreable: %s", why)
			return
		}
		t.Fatalf("could not set the test up: %s", why)
	}

	switch {
	case !returned:
		t.Errorf("the context's deadline expired and the Write was "+
			"still blocked %v after it", verdictMargin)
	case o.at.Before(deadline):
		t.Errorf("the Write returned (%v) before the context's deadline "+
			"expired - the library gave up before the context did", o.err)
	default:
		t.Logf("the Write returned %v within %v of its context's "+
			"deadline", o.err, verdictMargin)
	}
}

// armingRead is the small single-chunk Read that arms the row's stall:
// the namespace-array node the harness's own Reads ask for, stamped
// with the armingMark MaxAge that tells it from every Read the library
// sends for itself. No arm scores its answer; the script sends none.
func armingRead() *ua.ReadRequest {
	return &ua.ReadRequest{
		MaxAge: armingMark,
		NodesToRead: []*ua.ReadValueID{{
			NodeID:      ua.NewNumericNodeID(0, 2255),
			AttributeID: ua.AttributeIDValue,
		}},
	}
}

// isArmingRead reports whether req is the row's own arming Read.
func isArmingRead(req ua.Request) bool {
	r, ok := req.(*ua.ReadRequest)
	return ok && r.MaxAge == armingMark
}

// bigWrite is the scored request: one WriteValue carrying a ByteString
// of bigWriteSize bytes, so the request spans hundreds of chunks and
// its send cannot finish against a peer that reads nothing. The value
// is arbitrary and no arm scores it; the size is the whole point and
// bigWriteSize says why.
func bigWrite() *ua.WriteRequest {
	return &ua.WriteRequest{
		NodesToWrite: []*ua.WriteValue{{
			NodeID:      ua.NewNumericNodeID(0, 2255),
			AttributeID: ua.AttributeIDValue,
			Value: &ua.DataValue{
				EncodingMask: ua.DataValueValue,
				Value:        ua.MustVariant(make([]byte, bigWriteSize)),
			},
		}},
	}
}

// sendOutcome is one return of the scored call: the moment it returned
// on the wall clock, and what it returned.
type sendOutcome struct {
	err error
	at  time.Time
}

// awaitSend waits for the scored call's return until the verdict window
// ends, then takes the one non-blocking read the window's last instant
// can leave uncollected, and reports whether the call returned within
// the window. It returns plain values; the row's switch turns them
// into its score. It is the transport package's awaitOutcome in this
// package's shape, holding a call instead of a dial.
func awaitSend(out <-chan sendOutcome, window time.Duration) (sendOutcome, bool) {
	select {
	case o := <-out:
		return o, true
	case <-time.After(window):
		select {
		case o := <-out:
			return o, true
		default:
			return sendOutcome{}, false
		}
	}
}
