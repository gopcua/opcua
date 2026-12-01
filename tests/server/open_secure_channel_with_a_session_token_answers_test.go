//go:build conformance

// An OpenSecureChannel request whose RequestHeader carries a session's
// AuthenticationToken - a non-null NodeId, where the null token is what
// a sessionless client sends - is answered with an
// OpenSecureChannelResponse, not dropped in silence.
//
// The clauses: OPC 10000-6 §6.7.4, OpenSecureChannel, on the request
// header's AuthenticationToken: it should be null - "should", not
// "shall" - and the Server does not use it for anything in this
// service; OPC 10000-4 §7.33, RequestHeader, says the same for the
// header the service carries it in. Both readings are taken from the
// citation of the Part 6 and Part 4 tables and are not checkable in
// this tree; the first author with the text in front of them should
// confirm or correct them, the way README.md asks for its OPC 10000-3
// §5.6.2 8.58 citation. The stimulus is measured behaviour, not
// speculation: an open62541 v1.4 client that loses its TCP connection
// and reconnects with its session still live sends the OpenSecureChannel
// of the new connection with the session's token in its request header.
// gopcua's server answered that OPN with nothing at all - it treated
// the non-null token as a fatal error and abandoned the connection
// without a byte in either direction - so the client sat in its OPN
// state until its own timeout, and the session it was trying to carry
// over was lost with it.
//
// Neighbouring rows: refused_open_secure_channel_is_answered_test.go is
// the other half of the same change - an OPN the server must refuse
// still gets an answer, where this row scores an OPN the server has no
// reason to refuse; client_keeps_working_across_token_renewals_test.go
// scores the pair through the life and death of security tokens once
// the channel is open, where this row scores the opening of the channel
// itself; delete_monitored_items_on_a_deleted_subscription_answers_test.go
// drives the service layer over a real session, where this row drives
// the transport before any session can exist.
//
// The row runs against the in-tree gopcua server of the shared fixture
// in harness.go, over the row's own raw UACP connection brought up by
// dialOPNPeer - because no in-tree client can send what this row
// scores: gopcua's own client puts a null AuthenticationToken in every
// OPN it sends (newRequestMessage in uasc/secure_channel_instance.go
// mints it). The fixture's own client
// is connected on its own connection and is not the peer for this row.
// See harness.go.
//
// The row asserts that the server answers within respond with an OPN
// chunk whose message type is read straight off the wire, and that the
// OpenSecureChannelResponse it carries reports Good; and that the
// security token in that answer is one a client could use. It
// deliberately scores no bytes beyond the frame's message type: the
// response body is decoded with gopcua's own codec, so the check scores
// delivery and not bytes, like the write-half rows; no row anywhere
// holds the literal bytes of an OpenSecureChannelResponse it could
// name. It asserts nothing about the session the token came from - the
// row's token is the shape a session's would have, not a token the
// server issued, because what the clause tolerates is any non-null
// NodeId.
//
// No reference stack's source has been read for this behaviour; the
// open62541 v1.4 client's reconnect is the measurement the row's
// stimulus came from, and no server's handling of a token-bearing OPN
// was read.

package server

import (
	"testing"

	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uasc"
)

func TestOpenSecureChannelWithASessionTokenAnswers(t *testing.T) {
	h, teardown, why := startServerAndClient()
	defer teardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	// The token is the shape this server itself mints for a session
	// (server/session_broker.go:47): a numeric NodeId. What the clause
	// tolerates is any non-null NodeId; the id is a stand-in for the
	// live session's token the open62541 client carries.
	req := openSecureChannelRequest(ua.NewNumericNodeID(0, 42))

	c, cTeardown, why := dialOPNPeer(h.endpoint)
	defer cTeardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}
	if why, fromGopcua := sendOPN(c, ua.SecurityPolicyURINone, req); why != "" {
		if fromGopcua {
			t.Errorf("gopcua's own behaviour made this run unscoreable: %s", why)
			return
		}
		t.Fatalf("could not set the test up: %s", why)
	}

	frame, _, err := awaitOPNAnswer(c)
	if err != nil {
		t.Errorf("an OpenSecureChannel carrying a session's AuthenticationToken "+
			"got no answer the client could see: %v", err)
		return
	}
	if got := string(frame[:3]); got != "OPN" {
		t.Errorf("the server answered %q, not an OpenSecureChannel chunk", got)
		return
	}

	m := new(uasc.Message)
	if _, err := m.Decode(frame); err != nil {
		t.Errorf("the server's OPN chunk did not decode: %v", err)
		return
	}
	resp, ok := m.Service.(*ua.OpenSecureChannelResponse)
	if !ok {
		t.Errorf("the server's OPN chunk carried %T, not an OpenSecureChannelResponse",
			m.Service)
		return
	}
	if resp.ResponseHeader == nil || resp.ResponseHeader.ServiceResult != ua.StatusOK {
		t.Errorf("the OpenSecureChannel carrying a session's AuthenticationToken "+
			"was refused: %+v", resp.ResponseHeader)
		return
	}
	if resp.SecurityToken == nil || resp.SecurityToken.TokenID == 0 {
		t.Errorf("the OpenSecureChannelResponse carried no security token a client could use: %+v",
			resp.SecurityToken)
		return
	}
}
