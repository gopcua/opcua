//go:build conformance

// A chunk the server cannot decode ends the connection: the server drops
// the secure channel and closes the TCP connection, and the client that
// sent the chunk sees the socket reach EOF instead of waiting on a
// connection nobody will ever answer on.
//
// The clauses, quoted from OPC 10000-6 v1.05 on
// reference.opcfoundation.org. §7.1.5 "Error handling": "When a
// protocol level error occurs that cannot be recovered, the Server
// shall send an Error Message to the Client and closes the
// TransportConnection gracefully." §6.7.7 "Verifying Message
// Security": "If an error occurs during Message verification the
// receiver shall close the communication channel. If the receiver is
// the Server, it shall also send a transport error Message before
// closing the channel." Neither clause leaves a server free to keep
// the connection open after an Error or a chunk it cannot decode - the
// spec requires the close - and a server that leaves the socket open
// anyway keeps a client waiting forever on a transport that will
// never speak again: the same half-open channel the unit test
// server/channel_broker_test.go scores from the server's side, seen
// here from the client's.
//
// Neighbouring rows: read_while_writing_is_race_free_test.go,
// setvalue_on_a_subscribed_tag_returns_test.go and
// setattribute_on_a_subscribed_tag_returns_test.go score the
// server's own call graph while the channel is healthy, and
// client_keeps_working_across_token_renewals_test.go scores the
// pair's liveness across token renewals. This row scores what the
// server does when a client breaks the stream itself - a case no
// gopcua client can produce, which is why the stimulus is a raw TCP
// client and not the fixture's one.
//
// The row runs against the in-tree gopcua server - the shared fixture
// in harness.go, whose own connected client stays up and unused,
// because the stimulus must come from a client that misbehaves in a way
// gopcua's client never does. The raw client writes its Hello and its
// malformed chunk by hand, byte for byte in this file, so the row rests
// on bytes from outside gopcua's codecs and not on a round trip through
// them. See harness.go.
//
// The row asserts that after the malformed chunk the raw client's read
// reaches EOF within respond - the FIN of a connection the server
// closed. Anything the server put on the wire before closing is
// consumed and not scored, and a reset is scored as the same close,
// FIN and RST both being the server ending the socket; what is red is
// a read that outlives respond on a connection still open. It
// deliberately asserts nothing about the server's channel bookkeeping -
// unreachable from this package; that half is
// server/channel_broker_test.go. A failure of the handshake stage - no
// port, no ACK - never delivered the stimulus, so it is not a score:
// the row reports it and stops.
//
// gopcua passes this row as it stands: measured 2026-12-01 with go
// test -tags=conformance -count=3 -timeout 300s -run
// TestMalformedChunkClosesTheConnection ./tests/server/ (no -race on
// this machine; it has no C toolchain for the detector), which passed
// all three runs in 0.45s because the broker closes the connection
// when its receive loop ends; and measured again with the fix
// reverted - commit 9ef1f9a, "server: close a secure channel when
// its connection ends or fails" - where the same run failed
// 3/3, every arm ending in "the server left the connection open after
// a chunk it could not decode: the client's read ended with read tcp
// 127.0.0.1:...->127.0.0.1:...: i/o timeout, not the server's close,
// within 5s", which is the regression this row exists to catch.
//
// No reference stack has been read for this behaviour; what one would
// mean here - another server's handling of an undecodable chunk - is in
// README.md.

package server

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"syscall"
	"testing"
	"time"
)

func TestMalformedChunkClosesTheConnection(t *testing.T) {
	h, teardown, why := startServerAndClient()
	defer teardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	raw, why := rawClientPastHandshake(h.endpoint)
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}
	defer raw.Close()

	// The stimulus: a final MSG chunk whose whole message is nine bytes -
	// the eight-byte UACP header plus one payload byte - so it is
	// shorter than the twelve-byte secure conversation header OPC
	// 10000-6 §6.7.2 gives every chunk, and the server's decode of it
	// fails. The bytes are written out here rather than encoded.
	chunk := []byte{
		'M', 'S', 'G', 'F',
		9, 0, 0, 0,
		'X',
	}
	if _, err := raw.Write(chunk); err != nil {
		t.Fatalf("could not set the test up: send malformed chunk: %v", err)
	}

	// The verdict: the server ends the connection, so the read ends
	// within respond. On a server that keeps the socket open the read
	// outlives the deadline, and that is the failure the row exists for.
	_ = raw.SetReadDeadline(time.Now().Add(respond))
	buf := make([]byte, 4096)
	for {
		_, err := raw.Read(buf)
		if err == nil {
			continue // bytes the server sent before closing; not scored
		}
		if err == io.EOF || errors.Is(err, syscall.ECONNRESET) {
			return
		}
		t.Errorf("the server left the connection open after a chunk it could not decode: "+
			"the client's read ended with %v, not the server's close, within %v",
			err, respond)
		return
	}
}

// rawClientPastHandshake dials the server's endpoint, speaks the UACP
// Hello by hand, and waits for the Acknowledge, so the connection is up
// and the server's secure channel loop is reading before the caller
// sends its stimulus. It returns the connection and "" - or the reason
// the stimulus was never delivered, which is a setup failure and not a
// score.
func rawClientPastHandshake(endpoint string) (net.Conn, string) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Sprintf("parse endpoint %s: %v", endpoint, err)
	}
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		return nil, fmt.Sprintf("dial %s: %v", u.Host, err)
	}

	// A Hello per OPC 10000-6 §7.1.2.3: protocol version, the buffer
	// sizes for both directions, the message limits, and the endpoint
	// URL as a length-prefixed string. The values are the sizes gopcua's
	// own client asks for, written out rather than encoded.
	body := binary.LittleEndian.AppendUint32(nil, 0)      // ProtocolVersion
	body = binary.LittleEndian.AppendUint32(body, 0xffff) // ReceiveBufSize
	body = binary.LittleEndian.AppendUint32(body, 0xffff) // SendBufSize
	body = binary.LittleEndian.AppendUint32(body, 0)      // MaxMessageSize
	body = binary.LittleEndian.AppendUint32(body, 0)      // MaxChunkCount
	body = binary.LittleEndian.AppendUint32(body, uint32(len(endpoint)))
	body = append(body, endpoint...)

	hello := binary.LittleEndian.AppendUint32([]byte("HELF"), uint32(len(body)+8))
	hello = append(hello, body...)

	_ = conn.SetDeadline(time.Now().Add(respond))
	if _, err := conn.Write(hello); err != nil {
		_ = conn.Close()
		return nil, fmt.Sprintf("send Hello: %v", err)
	}

	// The Acknowledge proves the server's transport is up and its secure
	// channel loop is about to read what the row sends next.
	hdr := make([]byte, 8)
	if _, err := io.ReadFull(conn, hdr); err != nil {
		_ = conn.Close()
		return nil, fmt.Sprintf("read Acknowledge header: %v", err)
	}
	if string(hdr[:4]) != "ACKF" {
		_ = conn.Close()
		return nil, fmt.Sprintf("wanted ACKF, got %q", hdr[:4])
	}
	ack := make([]byte, binary.LittleEndian.Uint32(hdr[4:])-8)
	if _, err := io.ReadFull(conn, ack); err != nil {
		_ = conn.Close()
		return nil, fmt.Sprintf("read Acknowledge body: %v", err)
	}

	_ = conn.SetDeadline(time.Time{})
	return conn, ""
}
