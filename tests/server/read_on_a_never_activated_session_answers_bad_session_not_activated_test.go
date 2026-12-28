//go:build conformance

// A service request that names a session the server created but no
// ActivateSession ever activated is answered with
// Bad_SessionNotActivated: the session exists, and the clause that
// forbids using it is the one that names the fault.
//
// The clauses: OPC 10000-4 §5.7.2.1 - "The Session created with this
// Service shall not be used until the Client calls the ActivateSession
// Service and proves possession of its ApplicationInstanceCertificate
// and any user identity token that it provided." - and OPC 10000-4
// §7.38.2 Table 178:
//
//	"Bad_SessionNotActivated The Session cannot be used because
//	 ActivateSession has not been called."
//
// The token names a real session - the server minted it through its own
// CreateSession on this channel - so the session id is valid; what is
// missing is the activation, and Table 178's Bad_SessionNotActivated is
// the status that says exactly that. No conformance unit covers this.
//
// Neighbouring rows:
// read_with_an_unknown_token_answers_bad_session_id_invalid_test.go is
// the other half of the same gate - a token no CreateSession ever
// returned, owed Bad_SessionIdInvalid;
// browse_write_and_browse_next_are_gated_like_read_test.go drives the
// same two demands through three more services;
// create_session_and_activate_session_stay_reachable_without_a_session_
// test.go scores the path this row's session never took: the
// ActivateSession that would have made it usable.
//
// The row runs against the in-tree gopcua server of the shared fixture
// in harness.go, over the row's own sessionless client brought up by
// dialSessionless; the never-activated session is minted on that
// client's channel through the real CreateSession by
// neverActivatedToken, and nothing else is sent before the Read that
// names it, so "never activated" is a fact constructed on the wire, not
// hoped for. See harness.go.
//
// The row asserts two answers: the first Read naming the
// never-activated session is answered within respond with
// Bad_SessionNotActivated, and the closure §5.7.3.1 demands for the
// client that uses the session anyway - "Failure to do so shall cause
// the Server to close the Session." - is scored by a second Read on
// the same token, which the closed session no longer names, so it is
// owed Bad_SessionIdInvalid. A fault without the closure is an
// incomplete fix, and the arm that scores it is a hard error, never a
// known-bug line.
//
// The reference stacks read: open62541 closes the session alongside
// the Bad_SessionNotActivated answer (ua_services.c:311-325), and so
// does UA-.NETStandard (SessionManager.cs:574-577), so the closure the
// second Read demands is what both of them already do.

package server

import (
	"testing"

	"github.com/gopcua/opcua/ua"
)

func TestReadOnANeverActivatedSessionAnswersBadSessionNotActivated(t *testing.T) {
	h, teardown, why := startServerAndClient()
	defer teardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	c, cTeardown, why := dialSessionless(h.endpoint)
	defer cTeardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	neverActivated, why := neverActivatedToken(c, h.endpoint)
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	first, _, why := serviceAnswer(c, tagReadRequest(h.ns.ID()), neverActivated)
	if why != "" {
		t.Errorf("a Read naming a never-activated session got no answer the client "+
			"could see: %s", why)
		return
	}

	// §5.7.3.1's closure, scored once the fault is paid: a second Read
	// on the same token, which the closed session no longer names. The
	// second Read is sent only when the first answer was the fault, so
	// the arms below are keyed on the first answer.
	second := ua.StatusOK
	if first == ua.StatusBadSessionNotActivated {
		second, _, why = serviceAnswer(c, tagReadRequest(h.ns.ID()), neverActivated)
		if why != "" {
			t.Errorf("the second Read on the closed never-activated session got no answer "+
				"the client could see: %s", why)
			return
		}
	}

	switch {
	case first == ua.StatusBadSessionNotActivated && second != ua.StatusBadSessionIDInvalid:
		t.Errorf("the Read naming a never-activated session was answered with "+
			"Bad_SessionNotActivated but the session was not closed: a second Read on "+
			"the same token was answered with %v, not Bad_SessionIdInvalid - the fault "+
			"without the closure is an incomplete fix", second)
	case first != ua.StatusBadSessionNotActivated:
		t.Errorf("a Read naming a never-activated session was answered with %v, "+
			"not Bad_SessionNotActivated", first)
	default:
		t.Log("the Read naming a never-activated session was answered with " +
			"Bad_SessionNotActivated, and the closed session's token no longer " +
			"named a session")
	}
}
