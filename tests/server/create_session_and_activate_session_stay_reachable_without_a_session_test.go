//go:build conformance

// A client that holds no session can still create one and activate it:
// the session gate exempts CreateSession and ActivateSession, or no
// client could ever reach the activated session the gate exists to
// protect.
//
// The clauses: OPC 10000-4 §5.7.3.1 - "This Service request shall be
// issued by the Client before it issues any Service request other than
// CloseSession after CreateSession." - makes the sequence
// CreateSession then ActivateSession the path every client must be able
// to walk, and OPC 10000-4 §5.7.2.1 - "The Session created with this
// Service shall not be used until the Client calls the ActivateSession
// Service and proves possession of its ApplicationInstanceCertificate
// and any user identity token that it provided." - is the demand the
// sequence satisfies. A gate that faulted either request leaves
// §5.7.3.1's sequence nowhere to start or nowhere to finish, so both
// stay reachable for a client that has no session at all. No conformance unit covers this.
//
// Neighbouring rows:
// read_with_an_unknown_token_answers_bad_session_id_invalid_test.go and
// read_on_a_never_activated_session_answers_bad_session_not_activated_
// test.go score the services the gate must refuse;
// close_session_closes_a_never_activated_session_and_faults_an_unknown_
// token_test.go holds the third member of §5.7.3.1's exemption list.
//
// The row runs against the in-tree gopcua server of the shared fixture
// in harness.go, over the row's own sessionless client brought up by
// dialSessionless, and drives the whole session path on that one
// channel: createSession mints the session with the null token, the
// ActivateSession names it through the row's own request with the empty
// ClientSignature and UserTokenSignature SecurityPolicy None accepts
// (uasc/secure_channel_crypto.go VerifySessionSignature is a no-op under
// None, the shape the client itself sends over such a channel,
// client.go:1020), and the Read names the token the activation left
// live. See harness.go.
//
// The row asserts that the CreateSession of a sessionless client
// answers Good, that the ActivateSession naming the session it minted
// answers Good, and that a Read on the activated session's token is
// served - the session flow working through a properly activated
// session, which is the control every gated row's demands stand on. It
// deliberately does not score the user identity token the ActivateSession
// carries: the server's handler does not read it, and the clause it
// would ground this in is not one this row quotes. gopcua passes it,
// measured by this row, which is why the row carries no knownBug
// constant.
//
// No reference stack has been read for this behaviour; what one would
// mean here - another server's create-then-activate on a sessionless
// channel - is in README.md.

package server

import (
	"testing"

	"github.com/gopcua/opcua/ua"
)

func TestCreateSessionAndActivateSessionStayReachableWithoutASession(t *testing.T) {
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

	// CreateSession: the null token, no session.
	created, why := createSession(c, h.endpoint)
	if why != "" {
		t.Errorf("the CreateSession of a client without a session was not answered "+
			"Good: %s - a gate that faults it leaves OPC 10000-4 §5.7.3.1's sequence "+
			"nowhere to start", why)
		return
	}
	token := created.AuthenticationToken
	if token == nil {
		t.Errorf("the CreateSessionResponse carried no AuthenticationToken, so there " +
			"is no session to activate")
		return
	}

	// ActivateSession: the session CreateSession just minted. The empty
	// ClientSignature and UserTokenSignature are the ones SecurityPolicy
	// None accepts (uasc/secure_channel_crypto.go VerifySessionSignature
	// is a no-op under None, the shape the client itself sends over such
	// a channel, client.go:1020); the pointers are non-nil because a nil
	// SignatureData encodes as no bytes at all, where the server decodes
	// the struct in full.
	status, _, why := serviceAnswer(c, &ua.ActivateSessionRequest{
		ClientSignature:    &ua.SignatureData{},
		UserTokenSignature: &ua.SignatureData{},
	}, token)
	switch {
	case why != "":
		t.Errorf("the ActivateSession naming the session CreateSession just minted "+
			"got no answer the client could see: %s", why)
		return
	case status != ua.StatusOK:
		t.Errorf("the ActivateSession naming the session CreateSession just minted "+
			"was answered with %v, not Good - a gate that faults it leaves OPC 10000-4 "+
			"§5.7.3.1's sequence nowhere to finish", status)
		return
	}

	// The session is usable: the flow a properly activated session earns.
	status, body, why := serviceAnswer(c, tagReadRequest(h.ns.ID()), token)
	if why != "" {
		t.Errorf("a Read on the newly activated session got no answer the client "+
			"could see: %s", why)
		return
	}
	resp, ok := body.(*ua.ReadResponse)
	switch {
	case status != ua.StatusOK:
		t.Errorf("a Read on the newly activated session was answered with %v, "+
			"not Good", status)
	case !ok:
		t.Errorf("a Read on the newly activated session was answered with %T, "+
			"not a ReadResponse", body)
	case len(resp.Results) != 1 || resp.Results[0].Status != ua.StatusOK ||
		resp.Results[0].Value == nil || resp.Results[0].Value.Value() != int32(0):
		t.Errorf("a Read on the newly activated session did not return the tag's "+
			"value: %+v", resp.Results)
	default:
		t.Log("the sessionless client created a session, activated it, and read " +
			"the tag through it")
	}
}
