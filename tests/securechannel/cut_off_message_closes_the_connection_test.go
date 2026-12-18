//go:build conformance

// A client that has put part of a request on the wire and then cannot
// finish it ends the connection it cut the message on. The peer's read
// of a MessageChunk is framed by the chunk's own size header, so after
// a chunk cut short the peer waits for the rest of that chunk and
// reads whatever comes next - the next request's bytes included - as
// exactly that, and no message the client sends on the connection can
// be framed again. The connection's end is the only thing that still
// reaches the peer, and this row scores it from the peer's reads.
//
// The clauses, quoted from OPC 10000-6 v1.05 on
// reference.opcfoundation.org. §6.7.3 "MessageChunks and error
// handling": "MessageChunks belonging to the same Message shall be
// sent sequentially. If an error occurs creating a MessageChunk then
// the sender shall send a final MessageChunk to the receiver that
// tells the receiver that an error occurred and that it should discard
// the previous chunks. The sender indicates that the MessageChunk
// contains an error by setting the IsFinal flag to 'A' (for Abort)."
// The abort chunk is the mechanism for a failure while a chunk is
// being created - encoding, signing - when the sender can still write
// a well-formed chunk after the failure. A chunk cut off in the middle
// of its write has already broken the framing an abort chunk would
// need: its MessageSize stands on the wire, and every later byte - an
// abort chunk's, a CloseSecureChannel's - is read as the rest of that
// chunk. §7.1.5 "Error handling": "When a protocol level error occurs
// that cannot be recovered, the Server shall send an Error Message to
// the Client and closes the TransportConnection gracefully. ... If a
// Client encounters a fatal error, it shall report the error to the
// application and send a CloseSecureChannel Message." The report the
// clause names happens on every tree: the request returns the send's
// error. The CloseSecureChannel it also names cannot reach the peer as
// a message, for the same reason the abort chunk cannot, once the cut
// has happened; what is left for the peer to see is the end of the
// TransportConnection, and that is what the row scores.
//
// Neighbouring rows: service_fault_leaves_the_channel_open_test.go
// scores the channel surviving an answer that arrives on it whole,
// where this row scores the channel not surviving a message that did
// not; received_sequence_number_is_verified_test.go and
// expired_security_token_is_rejected_test.go score the channel's
// answer to a chunk that fails a check its receiver can make, where
// the chunk this row scores failed its sender before the receiver
// could read any of it; and the same family from the server's side is
// malformed_chunk_closes_the_connection_test.go in ../server, which
// scores a chunk the receiver cannot decode ending the connection,
// where this row scores the sender ending it itself.
//
// The row runs against a scripted peer this row owns, on the shared
// core in tests/internal/scriptedpeer, because the package's shared
// peer answers every request the client sends and this behaviour needs
// one that answers the opening exchange and then stops reading. The
// peer answers the HEL/ACK and the OPN exactly the way the shared peer
// does - the harness's peerAck, noneCodec and channelToken - and then
// reads nothing further, so the request the row sends, a Write of a
// sixteen megabyte ByteString in sixty-four kilobyte chunks, cannot
// finish: the peer's silence fills the client's own send buffer -
// a few megabytes at the most the kernel grants, on every machine
// measured - long before sixteen, and the write deadline each chunk
// gets from the RequestTimeout the row sets expires with the rest of
// the message still unsent and whole chunks of it on the wire. The
// client under test is the real opcua.Client under
// SecurityPolicy None, with AutoReconnect off, so no reconnect of the
// client's own can add a second connection the row might mistake for
// the first. The reads that score are the peer's own, off the raw
// connection after the framed opening exchange - uacp reads whole
// frames, and the frame this row scores is cut, so the row reads the
// chunks' headers and sizes itself and never through a decoder.
// See harness.go.
//
// The row asserts that the request returned an error, and then, from
// the peer's reads alone, that the client ended the connection - an
// EOF or a reset, in the middle of a chunk whose declared size never
// arrived or after whole chunks whose final chunk never did - and it
// is red when the peer's read outlives the row's wait on a connection
// the client cut a message on and kept, a stream no message can be
// framed on again. It deliberately asserts nothing about which error
// the request returned - the send fails on an unfixed tree too, and
// the close is what the fix adds - nothing about the chunk's body,
// which no decoder scores, nothing about the reconnect the client's
// monitor drives afterwards, which is ../reconnect's, and nothing
// about the server's own response sends, which no write deadline
// bounds on any tree measured, so no row can hold the server half of
// this behaviour against the in-tree server yet. It declines, and does
// not score, when the stimulus never happened: the request returning no
// error, its message completing on the wire - a final chunk, or an
// abort chunk from a failure that left the framing intact - or none of
// it reaching the wire at all. A frame the row cannot read - a header
// that is not a message chunk's, a size that is not one - can only be
// the client's own bytes, and the row scores that as gopcua's failure
// with t.Errorf, never declines it.
//
// Measured 2026-12-15, with go test -tags=conformance -count=1 -run
// TestCutOffMessageClosesTheConnection ./tests/securechannel/ in a
// golang:1.27.5 container. Green in 0.45s on the tree of
// https://github.com/gopcua/opcua/pull/980 (57641da, "uasc: close the
// connection after a message was cut off on the wire"), where the
// peer's drain ends in under a millisecond behind the connection the
// client closed. Red in 3.44s on main (d84217b), where the same run -
// the request's write failing at its 400 ms deadline with 39 whole
// chunks and a cut one on the wire, identically on both trees - ends
// with the connection still open 3s later, which is the difference
// the row exists to score.
//
// No reference stack has been read for this behaviour; what one would
// mean here - another client's handling of a send its own transport
// cut short, whether it closes the connection or completes the
// message some other way - is open62541's or UA-.NETStandard's to
// answer.

package securechannel

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/tests/internal/scriptedpeer"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uasc"
)

// sendDeadline is the client's RequestTimeout, which is also each
// chunk's write deadline: against a peer that reads nothing the write
// of the request's chunks outlasts it, and the expiry with bytes of
// the message on the wire is the cut this row scores.
const sendDeadline = 400 * time.Millisecond

// closeWait bounds each of the peer's reads while it collects the cut
// message. Every frame already on the wire reads at once, so only the
// read that waits for bytes that never come - or for the connection's
// end - can take the whole of it, and it takes it on a client that
// kept the connection.
const closeWait = 3 * time.Second

// cutPayload is the ByteString the row's Write carries: many chunks at
// the sixty-four kilobyte buffers the peer acknowledges - far more
// than the send buffer the kernel will grant the client's connection,
// so the write blocks against a peer that reads nothing, on every
// machine measured.
const cutPayload = 16 << 20

func TestCutOffMessageClosesTheConnection(t *testing.T) {
	token := channelToken{
		channelID: 1,
		tokenID:   1,
		createdAt: time.Now(),
		lifetime:  uint32(time.Hour / time.Millisecond),
	}
	peer, teardown, why := startCutOffPeer(token)
	t.Cleanup(teardown)
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	client, err := opcua.NewClient("opc.tcp://"+peer.addr(),
		opcua.SecurityPolicy(ua.SecurityPolicyURINone),
		opcua.SecurityMode(ua.MessageSecurityModeNone),
		opcua.AutoReconnect(false),
		opcua.RequestTimeout(sendDeadline),
	)
	if err != nil {
		t.Fatalf("could not set the test up: build the client: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), bound)
		defer cancel()
		_ = client.Close(ctx)
	})

	dialCtx, dialCancel := context.WithTimeout(context.Background(), bound)
	dialErr := client.Dial(dialCtx)
	dialCancel()
	if dialErr != nil {
		if why, fromGopcua := peer.setupCheck(); why != "" {
			if fromGopcua {
				t.Errorf("gopcua's own behaviour made this run unscoreable: %s", why)
				return
			}
			t.Fatalf("could not set the test up: %s", why)
		}
		t.Fatalf("could not set the test up: the channel never opened: %v", dialErr)
	}

	// The request whose send the row cuts. Its own per-chunk deadline -
	// the RequestTimeout above - is what fails the write while chunks
	// of the message are on the wire, so the row waits for the call to
	// return before it reads a single further byte.
	sent := make(chan error, 1)
	go func() {
		_, err := client.Write(context.Background(), cutOffWrite())
		sent <- err
	}()
	var sendErr error
	select {
	case sendErr = <-sent:
	case <-time.After(bound):
		t.Errorf("gopcua's own behaviour made this run unscoreable: "+
			"the Write never returned within %v", bound)
		return
	}
	if sendErr == nil {
		t.Fatalf("could not set the test up: the request was never cut off: "+
			"the Write returned no error against a peer that answers nothing")
	}

	res := drainCutOffStream(peer.connection(), closeWait)
	switch {
	case res.why != "" && res.fromGopcua:
		t.Errorf("gopcua's own behaviour made this run unscoreable: %s", res.why)
		return
	case res.why != "":
		t.Fatalf("could not set the test up: %s", res.why)
		return
	case res.completed:
		t.Fatalf("could not set the test up: the request was never cut off: "+
			"its message completed on the wire")
		return
	case res.chunks == 0 && !res.partial:
		t.Fatalf("could not set the test up: none of the request reached the "+
			"wire: the Write returned %v", sendErr)
		return
	case res.ended:
		return // the client ended the connection the cut message was on
	default:
		t.Errorf("the client left the connection open after a message it cut "+
			"off on the wire: the peer read %s and the connection was still "+
			"open %v later, a stream the client had already broken the framing of",
			describeCut(res), closeWait)
	}
}

// cutOffWrite is the Write the row sends: one value, a ByteString large
// enough that its request cannot fit the connection's buffers.
func cutOffWrite() *ua.WriteRequest {
	return &ua.WriteRequest{
		NodesToWrite: []*ua.WriteValue{{
			NodeID:      ua.NewNumericNodeID(1, 1),
			AttributeID: ua.AttributeIDValue,
			Value: &ua.DataValue{
				EncodingMask: ua.DataValueValue,
				Value:        ua.MustVariant(make([]byte, cutPayload)),
			},
		}},
	}
}

// cutOffPeer is the scripted peer this row owns: one accepted
// connection on the shared core in tests/internal/scriptedpeer, the
// HEL/ACK opening and the OPN answer every other row's exchange gets,
// and then no further reads, so the request the row sends can never
// finish writing. Its helpers return plain values; the row words the
// reasons.
type cutOffPeer struct {
	core *scriptedpeer.Core

	mu      sync.Mutex
	conn    *net.TCPConn
	fixture string // the peer's own failure, a decline
	client  string // bytes only the client's own can explain
}

// startCutOffPeer listens on the loopback interface and serves one
// connection. It returns the peer, a teardown for the listener and
// the connection, and the reason the run cannot be scored when the
// peer could not start. The row's test function, not the peer,
// registers the teardown with t.Cleanup.
func startCutOffPeer(token channelToken) (*cutOffPeer, func(), string) {
	l, err := scriptedpeer.Listen("127.0.0.1")
	if err != nil {
		return nil, func() {}, fmt.Sprintf("listen on the loopback interface: %v", err)
	}
	p := &cutOffPeer{core: scriptedpeer.New(l)}
	go p.serve(token)
	return p, p.core.Teardown, ""
}

// serve accepts the one connection and plays the opening exchange the
// shared peer plays: the HelloAck the shared core builds, the OPN
// answered with the token the row chose through the shared codec.
// Then the exchange this row scores begins, and the peer reads
// nothing more until the row's drain does.
func (p *cutOffPeer) serve(token channelToken) {
	c := p.core.Accept()
	if c == nil {
		return // the listener was closed in teardown
	}
	conn := c.(*net.TCPConn)
	p.mu.Lock()
	p.conn = conn
	p.mu.Unlock()

	uc, err := scriptedpeer.HelloAck(conn, peerAck)
	if err != nil {
		p.noteOpening(err)
		return
	}
	_ = uc.SetReadDeadline(time.Now().Add(bound))
	frame, err := uc.Receive()
	if err != nil {
		p.noteOpeningRead(err)
		return
	}
	if string(frame[:3]) != uasc.MessageTypeOpenSecureChannel {
		p.noteClientBytes(fmt.Errorf("a %q frame arrived, where the opening "+
			"exchange expected an OPN", string(frame[:4])))
		return
	}
	req, reqID, err := noneCodec{}.decodeRequest(frame)
	if err != nil {
		p.noteClientBytes(fmt.Errorf("decode the OPN chunk: %w", err))
		return
	}
	opn, ok := req.(*ua.OpenSecureChannelRequest)
	if !ok {
		p.noteClientBytes(fmt.Errorf("the OPN chunk carried %T, not an "+
			"OpenSecureChannelRequest", req))
		return
	}
	resp, err := noneCodec{}.encodeOPN(token, opn, 1, reqID)
	if err != nil {
		p.noteFixture(fmt.Errorf("encode the OpenSecureChannelResponse: %w", err))
		return
	}
	if _, err := uc.Write(resp); err != nil {
		p.noteFixture(fmt.Errorf("write the OpenSecureChannelResponse: %w", err))
		return
	}
}

// addr is the host:port the peer listens on.
func (p *cutOffPeer) addr() string { return p.core.Addr() }

// connection is the accepted connection the row's drain reads, or nil
// when the peer never accepted one.
func (p *cutOffPeer) connection() *net.TCPConn {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.conn
}

// setupCheck is the peer's half of the check the package's rows share:
// it returns "" while the peer's own exchange ran clean, or the reason
// the run cannot be scored and which side caused it - the peer's own
// failure, a decline, or bytes only the client's own can explain,
// which the row scores as gopcua's behaviour.
func (p *cutOffPeer) setupCheck() (why string, fromGopcua bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fixture != "" {
		return p.fixture, false
	}
	if p.client != "" {
		return p.client, true
	}
	return "", false
}

// noteOpening splits the failure of the opening exchange the way the
// shared core's HelloAck contract does: the peer's own failure is a
// decline, a frame that is not the client's Hello is the client's own
// bytes, and an exchange that merely ended - the client going away -
// is a decline too, because no stimulus ever reached the wire.
func (p *cutOffPeer) noteOpening(err error) {
	var off *scriptedpeer.OffScriptError
	switch {
	case errors.Is(err, scriptedpeer.ErrPeerSide):
		p.noteFixture(err)
	case errors.As(err, &off):
		p.noteClientBytes(off)
	default:
		p.noteFixture(fmt.Errorf("the opening exchange ended before it "+
			"completed: %w", err))
	}
}

// noteOpeningRead splits a failed read of the OPN: a connection that
// merely ended, and a read bound that passed with no OPN, never
// delivered the stimulus, so both are declines; anything else can
// only be the client's own bytes.
func (p *cutOffPeer) noteOpeningRead(err error) {
	if scriptedpeer.ConnectionEnded(err) || errors.Is(err, os.ErrDeadlineExceeded) {
		p.noteFixture(fmt.Errorf("the OPN never arrived: %w", err))
		return
	}
	p.noteClientBytes(err)
}

// noteFixture records the peer's own failure - the reason the run
// cannot be scored and the fixture caused it. Only the first is kept.
func (p *cutOffPeer) noteFixture(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fixture == "" {
		p.fixture = err.Error()
	}
}

// noteClientBytes records a failure only the client's own bytes can
// explain, which the row scores as gopcua's behaviour. Only the first
// is kept.
func (p *cutOffPeer) noteClientBytes(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client == "" {
		p.client = err.Error()
	}
}

// drainResult is what the peer saw of the cut message once the row
// asked it to read again: how many whole chunks arrived, whether the
// chunk after them was cut short, whether the client ended the
// connection, whether the message completed on the wire after all -
// and, when the run cannot be scored, the reason and which side
// caused it.
type drainResult struct {
	chunks     int  // whole message chunks read
	partial    bool // a chunk whose declared size never arrived
	ended      bool // the client ended the connection: an EOF or a reset
	completed  bool // the message completed on the wire: a final or abort chunk
	why        string
	fromGopcua bool
}

// drainCutOffStream reads the connection the client cut a message on,
// frame by frame off the raw connection, until the stream ends, a
// frame completes the message, or a read outlives wait on a connection
// still open. uacp reads whole frames and the frame this row scores is
// cut, so the headers and sizes are read here and never through a
// decoder. It returns plain values; the row words the outcomes.
func drainCutOffStream(c *net.TCPConn, wait time.Duration) drainResult {
	var res drainResult
	if c == nil {
		res.why = "the peer never accepted a connection"
		return res
	}
	for {
		_ = c.SetReadDeadline(time.Now().Add(wait))
		var hdr [8]byte
		if _, err := io.ReadFull(c, hdr[:]); err != nil {
			return noteStreamEnd(err, res)
		}
		if string(hdr[:3]) != uasc.MessageTypeMessage {
			res.why = fmt.Sprintf("a %q frame arrived, where the request's "+
				"next chunk was expected", string(hdr[:4]))
			res.fromGopcua = true
			return res
		}
		if hdr[3] == 'F' || hdr[3] == 'A' {
			// The message completed on the wire - finished, or aborted
			// by a sender whose failure left the framing intact. There
			// is no cut to score.
			res.completed = true
			return res
		}
		size := binary.LittleEndian.Uint32(hdr[4:8])
		if size < 8 || size > peerAck.ReceiveBufSize {
			res.why = fmt.Sprintf("a %q chunk declared %d bytes, which is not "+
				"a size the acknowledged buffers can frame", string(hdr[:4]), size)
			res.fromGopcua = true
			return res
		}
		body := make([]byte, size-8)
		if _, err := io.ReadFull(c, body); err != nil {
			res.partial = true
			return noteStreamEnd(err, res)
		}
		res.chunks++
	}
}

// noteStreamEnd classifies the end of one of the drain's reads: an EOF
// or a reset is the client ending the connection; a deadline that
// passed is the connection still open; anything else can only be the
// client's own bytes.
func noteStreamEnd(err error, res drainResult) drainResult {
	switch {
	case scriptedpeer.ConnectionEnded(err):
		res.ended = true
	case errors.Is(err, os.ErrDeadlineExceeded):
		// the wait passed; the row reads this as the connection still open
	default:
		res.why = fmt.Sprintf("the peer's read of the cut message ended "+
			"with %v, which neither an ended connection nor a passed wait explains", err)
		res.fromGopcua = true
	}
	return res
}

// describeCut words what the peer read of the cut message, for the
// failure that says the connection was still open.
func describeCut(res drainResult) string {
	switch {
	case res.chunks > 0 && res.partial:
		return fmt.Sprintf("%d whole chunks and then a chunk cut short whose "+
			"declared size never arrived", res.chunks)
	case res.chunks > 0:
		return fmt.Sprintf("%d whole chunks and no final chunk", res.chunks)
	default:
		return "the cut chunk's first bytes and then no more of it"
	}
}
