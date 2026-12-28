//go:build conformance

// CloseSession is the one service a never-activated session may use,
// and the only answer it owes a token that names no session is
// Bad_SessionIdInvalid: the close is served for the session it names on
// the channel that created it, and refused for a token that names
// nothing.
//
// The clauses: OPC 10000-4 §5.7.3.1 - "This Service request shall be
// issued by the Client before it issues any Service request other than
// CloseSession after CreateSession." - exempts CloseSession from the
// ActivateSession gate every other service waits behind; and OPC 10000-4
// §5.7.4.1 - "When the CloseSession Service is called before the Session
// is successfully activated, the Server shall reject the request if the
// SecureChannel is not the same as the one associated with the
// CreateSession request." - rejects the pre-activation close only when
// the channel differs, so on the channel that created the session the
// close is served. For the token that names no session, OPC 10000-4
// §7.38.2 Table 178 names the answer:
//
//	"Bad_SessionIdInvalid The Session id is not valid."
//
// No conformance unit covers this.
//
// Neighbouring rows:
// read_with_an_unknown_token_answers_bad_session_id_invalid_test.go
// scores the Bad_SessionIdInvalid the close of an unknown token is owed
// for the services that are not exempt;
// create_session_and_activate_session_stay_reachable_without_a_session_
// test.go holds the session path the close abandons.
//
// The row runs against the in-tree gopcua server of the shared fixture
// in harness.go, over the row's own sessionless client brought up by
// dialSessionless. The never-activated session is minted on that
// client's channel by neverActivatedToken, and both closes naming it
// go over the same channel, the one §5.7.4.1's rejection is keyed on.
// The second close names the token the first one closed, so it is a
// token the server itself issued and no longer holds: the row does not
// have to take the first close's word that it worked, because the
// second close's demanded fault is the proof the session is gone.
// See harness.go.
//
// The row asserts three answers: the CloseSession of the
// never-activated session on the channel that created it is served
// with Good; the CloseSession with a token the server never issued is
// answered with Bad_SessionIdInvalid; and the CloseSession naming the
// session the first close closed - a token the server issued and no
// longer holds - is answered with Bad_SessionIdInvalid too. It
// deliberately does not assert the rejection §5.7.4.1 describes for a
// close that arrives on a different channel than the create: the status
// that rejection answers with is not named in the clauses this row
// quotes, and the fix's gate does not carry it. TODO(oss-baseline)
// closed: the status a cross-channel pre-activation close is answered
// with is known - UA-.NETStandard answers BadSecureChannelIdInvalid
// (Session.cs:356), open62541 rewrites the close to Bad_SessionIdInvalid
// (ua_services.c:373-380) - and the behaviour stays a decline: it is
// v0.10.0 lane, so no row.
//
// No reference stack has been read for this behaviour; what one would
// mean here - another server's close of a created, never-activated
// session - is in README.md.

package server

import (
	"fmt"
	"strings"
	"testing"

	"github.com/gopcua/opcua/ua"
)

func TestCloseSessionClosesANeverActivatedSessionAndFaultsAnUnknownToken(t *testing.T) {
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

	// §5.7.4.1: the close before activation, on the channel that created
	// the session, is served.
	closed, _, why := serviceAnswer(c,
		&ua.CloseSessionRequest{DeleteSubscriptions: true}, neverActivated)
	if why != "" {
		t.Errorf("the CloseSession of a never-activated session got no answer the "+
			"client could see: %s", why)
		return
	}

	// The tokens that name no session the server holds: one it never
	// issued, and the one the close above just removed.
	var faults int
	var wrong []string
	for _, close := range []struct {
		tokenName string
		token     *ua.NodeID
	}{
		{"a token the server never issued", unknownToken},
		{"the token of the session the row just closed", neverActivated},
	} {
		status, _, cwhy := serviceAnswer(c,
			&ua.CloseSessionRequest{DeleteSubscriptions: true}, close.token)
		switch {
		case cwhy != "":
			t.Errorf("the CloseSession with %s got no answer the client could see: %s",
				close.tokenName, cwhy)
			return
		case status == ua.StatusBadSessionIDInvalid:
			faults++
		default:
			wrong = append(wrong, fmt.Sprintf("the CloseSession with %s was answered "+
				"with %v", close.tokenName, status))
		}
	}

	switch {
	case closed != ua.StatusOK:
		t.Errorf("the CloseSession of a never-activated session on the channel that "+
			"created it was answered with %v, not Good", closed)
	case faults < 2:
		t.Errorf("the session gate answered the CloseSession wrongly: %s",
			strings.Join(wrong, "; "))
	default:
		t.Log("the never-activated session's close was served, and both tokens that " +
			"named no session were answered with Bad_SessionIdInvalid")
	}
}
