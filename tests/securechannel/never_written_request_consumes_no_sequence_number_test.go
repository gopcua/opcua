//go:build conformance

// A request whose send writes no chunk consumes no SequenceNumber:
// the numbers of the chunks the client does write still increment by
// exactly one across the failed request, so the request the
// application sends next carries the successor of the last number the
// client put on the wire.
//
// The clause: OPC 10000-6 §6.7.2.4: "The SequenceNumber does not
// reset when a new TokenId is issued and it shall be incremented by
// exactly one for each MessageChunk sent." A number drawn for a
// request that is never written is spent without a chunk to show for
// it: the next chunk the client writes arrives at the peer carrying
// the previous number plus two, and a receiver that verifies the
// numbers - as OPC 10000-6 §6.7.7 orders and gopcua's own receive
// path has since https://github.com/gopcua/opcua/pull/952 - rejects
// it with Bad_SequenceNumberInvalid and closes the channel, which is
// how https://github.com/gopcua/opcua/issues/970 saw it: the request
// after the failed one times out while State() still reads Connected.
// The clause binds the sender's own arithmetic, and the row scores
// that arithmetic on the wire; the receiving half of §6.7.2.4 is
// received_sequence_number_is_verified_test.go's, not this row's.
//
// Neighbouring rows: received_sequence_number_is_verified_test.go
// scores the receiving half of §6.7.2.4 - the channel rejecting a
// chunk whose number reuses or skips one - where this row scores the
// sending half, a client that skips no number itself;
// expired_security_token_is_rejected_test.go scores the token check
// §6.7.7 orders beside the sequence-number check, where this row
// scores a client that owes its peer well-formed numbers rather than
// one that checks what it receives; security_token_lifetime_is_
// measured_from_receipt_test.go scores the clock that decides when a
// token expires, which this row holds fixed with an hour of lifetime
// so no renewal comes near it; service_fault_leaves_the_channel_open_
// test.go scores a well-formed answer's effect on the channel, where
// this row scores what the channel puts on the wire before any
// answer. The package's README held the sender direction of §6.7.2.4
// out of the suite as spec-clean on every tree measured; that
// measurement had driven only exchanges that succeed - no row had
// failed a request mid-channel - and
// https://github.com/gopcua/opcua/issues/970 measured the
// failed-request path and found the skip, so the direction became
// this row and the README says so.
//
// The row runs against the scripted peer from harness.go - a fresh
// peer and a fresh client each arm, under SecurityPolicy None - one
// arm per way a request can fail before its first byte reaches the
// socket: a Read on a context that is already cancelled, and a Write
// whose body cannot encode. Each arm's client is the real
// opcua.Client, driven through Dial and no further: no session and
// no monitor - Dial starts neither - keeps the arm's requests the
// whole exchange the arm scores. The peer answers every Read the way
// the received-sequence row's peer does, with its own well-behaved
// counter, and the arm reads the client's own chunk bytes itself
// through the peer's sawMSG hook, which hands each MSG frame over
// before the codec touches it - never through the codec, per the
// fixture's own rule. The arm opens the channel, sends a Read with a
// healthy context - the ground, the number the rest of the arm is
// scored against - sends the failed request, whose outcome the row
// holds as its stimulus and never scores, then sends a second Read
// with a healthy context and closes the client. The numbers gopcua's
// client writes on this story, measured: 1 on the OPN, 2 on the
// ground Read, 3 on the follow-up.
// See harness.go.
//
// The row asserts that the SequenceNumbers of the client's MSG
// chunks, in the order the peer received them, each carry exactly
// the previous one plus one, on both arms - a skip between
// consecutive chunks is the presence the red arm keys on, because a
// number spent on a chunk that was never sent is exactly the
// violation, and a fixed client shows no skip. It deliberately does
// not assert which error the failed request returns - the Go
// contract "A Context may be canceled to indicate that work done on
// its behalf should stop." (go/src/context/context.go:15) binds the
// call to stop, not the error's wording, and the transport package's
// handshake rows score that contract on Dial's half. It does not
// assert the first chunk's absolute number - the clause binds the
// increment, not where a client starts counting; gopcua's own start
// at 1 is its choice, and the numbers the header names are the
// measured ones, not the score's input. It does not assert
// wraparound, which the receiving rows key on when they check it and
// this story's numbers do not reach. It does not score the follow-up
// Read's body or State() after the failed request: the peer here
// receives and answers whatever number the client wrote, so the
// follow-up body arrives on a tree that skips a number too, and the
// score is the numbers themselves - the client-visible consequence,
// a verifying peer closing the channel, is issue #970's report and
// the receiving rows' clause, not this row's reach. It declines, and
// does not score, when the fixture fails its half or a stage the
// story needs never ran - the shared setup check splits the peer's
// own failure from the client's own bytes, and the row prints the
// decline or scores gopcua's behaviour per ../README.md - and a
// ground Read whose body never reached the caller leaves the arm
// unscoreable the way the received-sequence row's ground does: the
// base number was never written by an exchange that completes. An
// arm whose Reads never both reached the peer is scored as gopcua's
// own failure, never declined, the same split the received-sequence
// row's readArrived check makes: the setup check holds the peer's
// half clean, so a request that never arrived can only be the
// client's. gopcua does not pass this row on every tree: on a tree
// without the fix, measured on current main while this row was
// drafted, each arm's failed request drew a number that no chunk
// carried, and the follow-up Read's chunk arrived at the peer
// carrying 4 after the ground's 2, the skip of issue #970; the row
// passes with https://github.com/gopcua/opcua/pull/972's fix, which
// takes the number only when a chunk is written.
//
// No reference stack has been read for this behaviour; the
// measurement on the trees this row was authored against is the
// row's own.
package securechannel

import (
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

// failWithCancelledContext sends one Read on a context the row
// cancelled before the call: the request the application has already
// given up on, the first arm's way of never writing a chunk. It
// returns the call's error for the row to hold and never score; it
// returns plain values.
func failWithCancelledContext(c *opcua.Client) error {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.Read(ctx, &ua.ReadRequest{
		NodesToRead: []*ua.ReadValueID{{
			NodeID:      ua.NewNumericNodeID(0, 2255),
			AttributeID: ua.AttributeIDValue,
		}},
	})
	return err
}

// plainInt is not an OPC UA built-in, so wrapped in an ExtensionObject
// it fails encoding with "unsupported type: int" - a failure the send
// reaches after the message has drawn its first SequenceNumber and
// before any chunk is written.
type plainInt struct {
	N int
}

// failWithUnencodableBody sends one Write whose body cannot encode:
// the second arm's way of never writing a chunk. It returns the call's
// error for the row to hold and never score; it returns plain values.
func failWithUnencodableBody(c *opcua.Client) error {
	eo := &ua.ExtensionObject{
		TypeID:       ua.NewTwoByteExpandedNodeID(0),
		EncodingMask: ua.ExtensionObjectBinary,
		Value:        &plainInt{N: 1},
	}
	dv := &ua.DataValue{Value: ua.MustVariant(eo)}
	dv.UpdateMask()
	_, err := c.Write(context.Background(), &ua.WriteRequest{
		NodesToWrite: []*ua.WriteValue{{
			NodeID:      ua.NewNumericNodeID(0, 2253),
			AttributeID: ua.AttributeIDValue,
			Value:       dv,
		}},
	})
	return err
}

// chunkSequenceNumber reads the SequenceNumber out of one MSG frame
// the client sent, straight from the bytes and never through the
// codec, per the fixture's own rule: under SecurityPolicy None the
// frame is a MessageHeader of twelve bytes - three of message type,
// one of chunk type, four of size, four of secure channel id - then a
// SymmetricSecurityHeader of four, then the SequenceHeader, so the
// number is the four little-endian bytes at offset sixteen (OPC
// 10000-6 §6.7.2). It reports false when the frame is too short to
// hold the number; such a frame fails the codec right after the hook
// hands it over, and the setup check reports it as the client's own
// bytes, so the row never scores it. It returns plain values.
func chunkSequenceNumber(frame []byte) (uint32, bool) {
	if len(frame) < 20 {
		return 0, false
	}
	return binary.LittleEndian.Uint32(frame[16:20]), true
}

// senderArmOutcome is what one arm's run left within the row's reach.
// It holds no handle on the peer: the runner reads the peer's records
// and the hook's numbers after the arm's exchange is over, so the row
// never races a live connection for them.
type senderArmOutcome struct {
	groundArrived   bool
	readArrived     int
	numbers         []uint32
	setupWhy        string
	setupFromGopcua bool
}

// runSenderArm runs one arm of the row end to end: a fresh peer under
// SecurityPolicy None, whose OPN response is stamped with its first
// chunk and whose answers to the arm's Reads come from its own
// well-behaved counter. The peer's sawMSG hook hands each MSG frame
// it receives to the runner, which reads the SequenceNumber out of
// the bytes itself. The arm launches a fresh client - the real
// opcua.Client, driven through Dial and no further - sends the ground
// Read, the failed request and the follow-up Read, each bounded by
// answerBound, and closes the client within openBound. It returns
// what the arm's run left to score and the peer's teardown for the
// row to register with t.Cleanup; a peer that could not be started,
// a client that could not be built or a channel that never opened is
// a decline whichever side caused it, reported through o.setupWhy and
// printed by the row with "could not set the test up", per
// ../README.md. The runner never aborts the test; it returns plain
// values.
func runSenderArm(failRequest func(c *opcua.Client) error) (o senderArmOutcome,
	teardown func()) {
	// The same token for issue and renew, an hour of lifetime, so
	// no renewal comes near the arm, and every chunk the peer sends
	// carries the same TokenId.
	token := channelToken{
		channelID: 1,
		tokenID:   1,
		createdAt: time.Now(),
		lifetime:  3600000,
	}
	var mu sync.Mutex
	var numbers []uint32
	peer, teardown, why := startPeer(peerScript{
		issue: token,
		renew: token,
		answer: func(req ua.Request, reqID uint32) ua.Response {
			if r, ok := req.(*ua.ReadRequest); ok {
				return readResponse(r, reqID)
			}
			return nil
		},
		sawMSG: func(frame []byte) {
			if n, ok := chunkSequenceNumber(frame); ok {
				mu.Lock()
				numbers = append(numbers, n)
				mu.Unlock()
			}
		},
	})
	if why != "" {
		o.setupWhy = why
		return o, teardown
	}

	client, err := opcua.NewClient("opc.tcp://"+peer.addr(),
		opcua.SecurityPolicy(ua.SecurityPolicyURINone),
		opcua.SecurityMode(ua.MessageSecurityModeNone),
	)
	if err != nil {
		o.setupWhy = fmt.Sprintf("build the client: %v", err)
		return o, teardown
	}

	if why, fromGopcua := openChannel(client, peer, openBound); why != "" {
		o.setupWhy, o.setupFromGopcua = why, fromGopcua
		return o, teardown
	}

	o.groundArrived = readBodyArrived(client, answerBound)
	_ = failRequest(client)
	// The follow-up Read is sent for its chunk's number; its body is
	// not the score, so its arrival is deliberately not held.
	readBodyArrived(client, answerBound)

	closeCtx, closeCancel := context.WithTimeout(context.Background(),
		openBound)
	_ = client.Close(closeCtx)
	closeCancel()

	for _, r := range peer.record().Requests {
		if _, ok := r.Req.(*ua.ReadRequest); ok {
			o.readArrived++
		}
	}
	mu.Lock()
	o.numbers = numbers
	mu.Unlock()
	o.setupWhy, o.setupFromGopcua = peer.setupCheck()
	return o, teardown
}

func TestNeverWrittenRequestConsumesNoSequenceNumber(t *testing.T) {
	cancelled, teardown := runSenderArm(failWithCancelledContext)
	t.Cleanup(teardown)
	if cancelled.setupWhy != "" {
		if cancelled.setupFromGopcua {
			t.Errorf("gopcua's own behaviour made this run unscoreable: %s",
				cancelled.setupWhy)
			return
		}
		t.Fatalf("could not set the test up: %s", cancelled.setupWhy)
	}
	if cancelled.readArrived < 2 {
		t.Errorf("the cancelled-context arm's Reads never both reached " +
			"the peer, so the arm scored nothing: the harness's setup " +
			"check reports no failure on the peer's side, so the " +
			"client's own behaviour stopped them, and that is scored " +
			"as gopcua's failure, never declined")
		return
	}

	encode, teardown := runSenderArm(failWithUnencodableBody)
	t.Cleanup(teardown)
	if encode.setupWhy != "" {
		if encode.setupFromGopcua {
			t.Errorf("gopcua's own behaviour made this run unscoreable: %s",
				encode.setupWhy)
			return
		}
		t.Fatalf("could not set the test up: %s", encode.setupWhy)
	}
	if encode.readArrived < 2 {
		t.Errorf("the encode-failure arm's Reads never both reached the " +
			"peer, so the arm scored nothing: the harness's setup check " +
			"reports no failure on the peer's side, so the client's own " +
			"behaviour stopped them, and that is scored as gopcua's " +
			"failure, never declined")
		return
	}

	// Which arm skipped a number, and which numbers it skipped, is
	// part of the log.
	var skipped []string
	for _, arm := range []struct {
		name    string
		numbers []uint32
	}{
		{"the cancelled-context arm", cancelled.numbers},
		{"the encode-failure arm", encode.numbers},
	} {
		for i := 1; i < len(arm.numbers); i++ {
			if arm.numbers[i] != arm.numbers[i-1]+1 {
				skipped = append(skipped, fmt.Sprintf(
					"%s: the chunk carrying %d followed the chunk "+
						"carrying %d, skipping %d",
					arm.name, arm.numbers[i], arm.numbers[i-1],
					arm.numbers[i-1]+1))
			}
		}
	}

	switch {
	case len(skipped) > 0:
		t.Errorf("%s, and OPC 10000-6 §6.7.2.4 orders the sender to "+
			"increment by exactly one for each MessageChunk sent",
			strings.Join(skipped, "; "))
	case !cancelled.groundArrived:
		t.Fatalf("could not set the test up: the cancelled-context " +
			"arm's client did not hand the ground Read's answer to its " +
			"caller, so the number its chunk carried never grounded an " +
			"exchange that completes, and this run cannot be scored")
	case !encode.groundArrived:
		t.Fatalf("could not set the test up: the encode-failure arm's " +
			"client did not hand the ground Read's answer to its " +
			"caller, so the number its chunk carried never grounded an " +
			"exchange that completes, and this run cannot be scored")
	default:
		t.Logf("both arms wrote consecutive numbers: the cancelled-"+
			"context arm %v, the encode-failure arm %v",
			cancelled.numbers, encode.numbers)
	}
}
