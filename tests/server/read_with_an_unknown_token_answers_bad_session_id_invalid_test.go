//go:build conformance

// A service request whose AuthenticationToken names no session the
// server issued is answered with Bad_SessionIdInvalid, not with the
// service's own answer: the token is the one thing that names the
// session a session-gated request is for.
//
// The clauses: OPC 10000-4 §5.7.2.1 - "The Session created with this
// Service shall not be used until the Client calls the ActivateSession
// Service and proves possession of its ApplicationInstanceCertificate
// and any user identity token that it provided." - and OPC 10000-4
// §5.7.3.1 - "This Service request shall be issued by the Client before
// it issues any Service request other than CloseSession after
// CreateSession." - together make ActivateSession the gate every other
// service waits behind, on a session the server minted or none at all.
// For a token no CreateSession ever returned, OPC 10000-4 §7.38.2
// Table 178 names the answer:
//
//	"Bad_SessionIdInvalid The Session id is not valid."
//
// A Read whose token the server never minted names no valid session id,
// so Bad_SessionIdInvalid is what the server owes it. No conformance unit covers this.
//
// Neighbouring rows:
// read_on_a_never_activated_session_answers_bad_session_not_activated_test.go
// is the other half of the same gate - a token the server did issue,
// for a session no ActivateSession ever activated, owed
// Bad_SessionNotActivated rather than Bad_SessionIdInvalid;
// browse_write_and_browse_next_are_gated_like_read_test.go drives three
// more services through the same two demands, because a gate that lives
// in the dispatcher covers them all or it is not the gate the clauses
// describe; close_session_closes_a_never_activated_session_and_faults_
// an_unknown_token_test.go holds the one service §5.7.3.1 exempts.
//
// The row runs against the in-tree gopcua server of the shared fixture
// in harness.go, over the row's own sessionless client brought up by
// dialSessionless - a client that has opened the secure channel and
// created no session, the shape the advisory GHSA-f4c2-pgq2-g885's
// reporters drove, because the fixture's own client holds an activated
// session and the token under test is the request's, not the channel's:
// serviceAnswer picks the AuthenticationToken no client method lets the
// caller choose. See harness.go.
//
// The row asserts that the Read with the unknown token is answered
// within respond and that the answer's ServiceResult is
// Bad_SessionIdInvalid. It deliberately does not assert what the answer
// carries besides the fault, nor what the server does about the channel
// afterwards: the clauses demand the answer, not a close. Today's
// misbehaviour - the read served, the stored value in the answer - is
// what the known bug line logs, not the verdict.
//
// No reference stack has been read for this behaviour; what one would
// mean here - another server's dispatcher refusing a token it never
// minted, with this status - is in README.md. The reporters' measurement
// of gopcua is the defect's evidence, and this row keeps it measured on
// every run.

package server

import (
	"testing"

	"github.com/gopcua/opcua/ua"
)

func TestReadWithAnUnknownTokenAnswersBadSessionIDInvalid(t *testing.T) {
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

	status, _, why := serviceAnswer(c, tagReadRequest(h.ns.ID()), unknownToken)
	if why != "" {
		t.Errorf("a Read with an unknown token got no answer the client could see: %s", why)
		return
	}

	switch {
	case status != ua.StatusBadSessionIDInvalid:
		t.Errorf("a Read with an unknown token was answered with %v, "+
			"not Bad_SessionIdInvalid", status)
	default:
		t.Log("the Read with an unknown token was answered with Bad_SessionIdInvalid")
	}
}
