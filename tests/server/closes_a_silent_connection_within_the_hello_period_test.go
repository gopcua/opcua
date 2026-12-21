//go:build conformance

// A connection whose Hello never comes is closed after a period of
// time: the silent peer's socket does not stay open - and does not
// stay held - forever. The peer sees the server end the connection,
// so the stall costs a silent client its connection and nothing else.
//
// The clause, quoted from OPC 10000-6 v1.05 §7.1.3, fetched from
// reference.opcfoundation.org: "Applications accepting incoming
// connections shall close any TransportConnection after a period of
// time if it does not receive a Hello or ReverseHello Message. This
// period of time shall be configurable and have a default value
// which does not exceed two minutes." The first sentence is the
// behaviour, and the second gives the row its bound: the row runs
// against the server's default configuration, which is the
// configuration the two-minute cap binds, so a close that arrives
// within two minutes of the silence satisfies the clause and one
// that does not is red. The cap is the row's bound rather than the
// server's own choice of period on purpose - a server that closes
// after a shorter default passes, and only a server whose default
// exceeds the clause's cap, or never closes at all, fails. The
// clause's requirement that the period be configurable is not
// scored: the row runs against the default, and whether the default
// can be changed is a property no connection on the wire can carry.
// The defect this row exists to catch was that the close never came:
// the accept loop ran each handshake inline with no deadline, so a
// silent peer held its connection - and the whole accept loop - open
// for as long as it cared to stay.
//
// Neighbouring rows: hello_answered_while_another_client_stays_silent_test.go
// scores what the stall costs everyone else, where this row scores
// what it costs the silent peer itself;
// hello_answered_after_a_client_resets_before_its_hello_test.go scores
// the accept loop's survival of a handshake that failed outright,
// where this row scores its survival of one that never ends on its
// own; and ../transport/handshake_gives_up_at_its_context_deadline_test.go
// scores the client's own giving-up on a silent server - the same
// §7.1.3 exchange seen from the other end, which is why the client
// half needs no row here and this row needs none there.
//
// The row runs against the in-tree gopcua server of the shared
// fixture in harness.go, over a raw TCP socket held open without a
// Hello, because no in-tree client can
// produce the silence: gopcua's client sends its Hello the moment it
// connects. The peer's own read - the row's instrument - is raw
// socket I/O in this file, outside both of gopcua's halves.
// See harness.go.
//
// The row asserts that the silent connection's read reaches the
// server's close within helloPeriod, the clause's cap; anything the
// server put on the wire first is consumed and not scored, since an
// Error Message before the close would satisfy the clause too, and a
// reset is scored as the same close, FIN and RST both being the
// server ending the socket. What is red is a connection the clause's
// period has passed and the server is still holding. The row
// deliberately asserts nothing about which period the server chose
// below the cap, and nothing about the accept loop's fate - the two
// rows named above score that, each for its own stimulus.
//
// No reference stack's source has been read for this behaviour; what
// one would mean here - open62541's or UA-.NETStandard's default for
// closing a connection whose Hello never comes - is in README.md.
//
// gopcua passes it since https://github.com/gopcua/opcua/pull/928, which
// gives the server's handshake a 10s deadline. Before it the handshake
// had none, and the silent connection outlived the whole 2m0s period.

package server

import (
	"errors"
	"io"
	"net"
	"syscall"
	"testing"
	"time"
)

// helloPeriod is the bound OPC 10000-6 §7.1.3 puts on the default
// configuration: "This period of time shall be configurable and have
// a default value which does not exceed two minutes." The row runs
// against the default, so the clause's cap is the row's bound.
const helloPeriod = 2 * time.Minute

func TestClosesASilentConnectionWithinTheHelloPeriod(t *testing.T) {
	h, teardown, why := startServerAndClient()
	defer teardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	peer, err := net.Dial("tcp", hostPort(h.endpoint))
	if err != nil {
		t.Fatalf("could not set the test up: dial the silent peer: %v", err)
	}
	defer peer.Close()

	if err := peer.SetReadDeadline(time.Now().Add(helloPeriod)); err != nil {
		t.Fatalf("could not set the test up: set the read deadline: %v", err)
	}

	buf := make([]byte, 4096)
	for {
		_, err := peer.Read(buf)
		if err == nil {
			continue // bytes the server sent before closing; not scored
		}
		if err == io.EOF || errors.Is(err, syscall.ECONNRESET) {
			t.Log("the server closed the silent connection within the clause's period")
			return
		}
		t.Errorf("the server was still holding the silent connection open after "+
			"the clause's period of %v: the peer's read ended with %v, not the server's close",
			helloPeriod, err)
		return
	}
}
