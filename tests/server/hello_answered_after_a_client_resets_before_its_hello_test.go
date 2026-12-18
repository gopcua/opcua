//go:build conformance

// A client that gives up mid-connect - it connects and resets before its
// Hello arrives - must not stop the server answering the next client's
// Hello. The reset surfaces in the server's accept loop as a read error on
// that one connection; what the row scores is that the loop treats it as
// an error of that connection and keeps accepting, so a later client's
// Hello is answered.
//
// The clause: OPC 10000-6 §7.1.3 - on a Hello, "The Server shall respond
// with an Acknowledge Message which completes the buffer negotiation"
// (checked 2026-11-27 against
// https://reference.opcfoundation.org/specs/OPC-10000-6/7.1.3; the
// Acknowledge's own fields are §7.1.2.4). The client that resets violates no clause on the
// way - Part 6 lets a TCP connection go away at any time - which is
// exactly why the server's own obligation is owed to the client that
// comes after it. The nearest conformance unit would be a Part 7 server
// transport unit; not verified, none is named here.
//
// Neighbouring rows: hello_answered_while_another_client_stays_silent_test.go
// scores the same obligation against the other way the accept loop stops
// serving later clients - a handshake that never gets its Hello. The two
// rows are one behaviour in two stimuli; the accept loop's liveness is
// what both score, and a fix must turn both green.
//
// The row runs against the in-tree gopcua server brought up by the
// shared fixture in harness.go; the stimulus is a raw TCP connection the
// row closes with SO_LINGER 0 - a reset no gopcua code ever shaped - and
// the scored outcome is a fresh gopcua client's GetEndpoints completing
// within respond: a fresh TCP connection, a fresh UACP handshake and
// the service round trip. See harness.go.
//
// The row asserts the outcome - the later client's Hello is answered -
// and not the mechanism: it does not ask how the loop classifies the
// error, only that the answer arrives. The reset stimulus is constructed
// rather than hoped for: SO_LINGER 0 on close is a reset the kernel
// sends on the row's own socket.
//
// The known-bug arm keys on an absence - the later client gets no
// answer - because a returned accept loop leaves nothing to key on; a
// fresh client's GetEndpoints answered before the stimulus is what shows
// the server was answering, and the row declines if it was not.
//
// Reference stack read: open62541 (src/server/ua_transport_tcp.c) runs
// each TCP connection as its own callback on the server's event loop: a
// connection that closes removes only its own SecureChannel, the server
// socket's closing is told apart from it, and a connection that sends no
// Hello is shut down by a 10 s pre-handshake timeout - so a later
// client's Hello is answered in both of this pair's stimuli; it passes
// this row.

package server

import (
	"net"
	"testing"
	"time"
)

func TestHelloAnsweredAfterAClientResetsBeforeItsOwn(t *testing.T) {
	// knownBug records that gopcua does not do this yet; the text is logged
	// in place of a failure. ../README.md says when to delete it.
	const knownBug = "the accept loop takes the read error of a client that reset before its Hello for a closed listener and returns, so no later client's Hello is answered (https://github.com/gopcua/opcua/pull/928)"

	h, teardown, why := startServerAndClient()
	defer teardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	// The chance to notice: a fresh client is answered before the
	// stimulus, so a later silence is the stimulus's doing.
	if !getEndpointsAnswered(h.endpoint, respond) {
		t.Fatalf("could not set the test up: a fresh client's GetEndpoints was " +
			"not answered before the stimulus")
	}

	// The stimulus: one client that connects and resets before its Hello.
	c, err := net.Dial("tcp", hostPort(h.endpoint))
	if err != nil {
		t.Fatalf("could not set the test up: dial for the reset stimulus: %v", err)
	}
	if err := c.(*net.TCPConn).SetLinger(0); err != nil {
		t.Fatalf("could not set the test up: arming the reset: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("could not set the test up: sending the reset: %v", err)
	}

	// Give the reset a moment to arrive before the scored client dials.
	// The fresh client then gets the whole respond bound, and the row
	// scores the return, not the block.
	time.Sleep(50 * time.Millisecond)
	answered := getEndpointsAnswered(h.endpoint, respond)

	switch {
	case !answered && knownBug != "":
		t.Logf("known bug: %s", knownBug)
	case answered && knownBug != "":
		t.Errorf("this now passes (a later client's Hello was answered after a " +
			"client reset before its own) - delete the knownBug constant, every arm " +
			"that reads it, and anything only those arms used, in the commit that " +
			"fixed it")
	case answered:
		t.Log("a later client's Hello was answered after a client reset before its own")
	default:
		t.Errorf("a client that connected and reset before its Hello was sent stopped " +
			"the server answering a later client's Hello")
	}
}
