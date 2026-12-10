//go:build conformance

// A client that connects and never sends its Hello must not stop the
// server answering the next client's Hello. The server-side handshake of
// the silent connection blocks until that client speaks; what the row
// scores is that the blocking handshake is not the accept loop's, so a
// later client's Hello is answered while the first stays silent.
//
// The clause: OPC 10000-6 §7.1.3 - on a Hello, "The Server shall respond
// with an Acknowledge Message which completes the buffer negotiation"
// (checked 2026-11-27 against
// https://reference.opcfoundation.org/specs/OPC-10000-6/7.1.3; the
// Acknowledge's own fields are §7.1.2.4). The same clause has a server close a
// connection that sends no Hello "after a period of time", configurable
// and by default not over two minutes, so the silent client does not
// keep its connection for ever; but it violates nothing while it waits,
// and the server's obligation to answer is owed to the client that comes
// after it. The nearest conformance unit would be a Part 7 server
// transport unit; not verified, none is named here.
//
// Neighbouring rows: hello_answered_after_a_client_resets_before_its_hello_test.go
// scores the same obligation against the other way the accept loop stops
// serving later clients - a handshake whose client reset. The two rows
// are one behaviour in two stimuli; the accept loop's liveness is what
// both score, and a fix must turn both green.
//
// The row runs against the in-tree gopcua server brought up by the
// shared fixture in harness.go; the stimulus is a raw TCP connection the
// row holds open without ever sending a Hello - a silence no gopcua
// code ever produced - and the scored outcome is a fresh gopcua
// client's GetEndpoints completing within respond. See harness.go.
//
// The row asserts the outcome and not the mechanism: it does not ask
// for a handshake timeout, only that the later client's Hello is
// answered while the silent connection stays open. A server that ends
// the silent connection on a timeout of its own also passes; the
// clause's timeout is minutes long and is not this row's to score.
//
// The known-bug arm keys on an absence - the later client gets no
// answer - because a blocked handshake leaves nothing to key on; a fresh
// client's GetEndpoints answered before the stimulus is what shows the
// server was answering, and the row declines if it was not.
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

func TestHelloAnsweredWhileAnotherClientStaysSilent(t *testing.T) {
	// knownBug records that gopcua does not do this yet; the text is logged
	// in place of a failure. ../README.md says when to delete it.
	const knownBug = "the server runs the UACP handshake inside its accept loop with no deadline, so a client that never sends its Hello stops every later client from connecting (https://github.com/gopcua/opcua/pull/928)"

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

	// The stimulus: one client that connects and never sends its Hello.
	c, err := net.Dial("tcp", hostPort(h.endpoint))
	if err != nil {
		t.Fatalf("could not set the test up: dial for the silent stimulus: %v", err)
	}
	defer func() { _ = c.Close() }()

	// Let the server accept the silent connection, so the scored client
	// exercises the accept loop behind it rather than the backlog in
	// front of it. A wedged server is slow to answer; the fresh client
	// gets the whole respond bound and the row scores the return, not the
	// block.
	if err := c.SetReadDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatalf("could not set the test up: %v", err)
	}
	var probe [1]byte
	_, _ = c.Read(probe[:]) // returns on the deadline; the server sent nothing

	answered := getEndpointsAnswered(h.endpoint, respond)

	switch {
	case !answered && knownBug != "":
		t.Logf("known bug: %s", knownBug)
	case answered && knownBug != "":
		t.Errorf("this now passes (a later client's Hello was answered while " +
			"another stayed silent) - delete the knownBug constant, every arm " +
			"that reads it, and anything only those arms used, in the commit that " +
			"fixed it")
	case answered:
		t.Log("a later client's Hello was answered while another client stayed silent")
	default:
		t.Errorf("a client that connected and never sent its Hello stopped the " +
			"server answering a later client's Hello")
	}
}
