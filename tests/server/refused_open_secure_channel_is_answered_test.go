//go:build conformance

// An OpenSecureChannel the server must refuse is answered with the
// transport's Error message and the connection's close, within a bound
// the client can see - never with silence.
//
// The clauses: OPC 10000-6 §7.1.2.5, Error message, is the transport's
// way of reporting a request it cannot process, and the sender closes
// the connection after sending it; OPC 10000-6 §6.7, secure channel
// services, is where the OpenSecureChannel this row refuses lives. A
// server that cannot accept an OPN has no secure channel to answer on -
// the refusal happens before the channel's security exists, which is
// what makes the transport's Error message, followed by the close, the
// right answer for a failed OPN rather than a ServiceFault the channel
// would have to exist to carry. The readings of §7.1.2.5's wording are
// taken from the citation of the Part 6 tables and are not checkable in
// this tree; the first author with the text in front of them should
// confirm or correct them, the way README.md asks for its OPC 10000-3
// §5.6.2 8.58 citation. The defect this row scores was measured: the
// server answered a refused OPN with nothing at all - no ServiceFault,
// no Error message, no close - and the connection stayed open, so a
// client sat in its OPN state forever.
//
// Neighbouring rows: open_secure_channel_with_a_session_token_answers_test.go
// is the other half of the same change - an OPN the server has no
// reason to refuse is answered, where this row scores one it must
// refuse; client_keeps_working_across_token_renewals_test.go scores the
// pair once the channel is open, where this row scores the channel
// that never opens; the client-side obligations of the Error message
// this row sends are held in ../reconnect, whose scripted server plays
// a refused OPN back to the client - retry_delay_after_failed_open_test.go
// - so this row and that one pin the two halves of the same exchange.
//
// The row runs against the in-tree gopcua server of the shared fixture
// in harness.go, over the row's own raw UACP connection brought up by
// dialOPNPeer - because no in-tree client can offer what this row
// scores: gopcua's own client offers a policy the endpoint it chose
// advertises, where this row offers Basic256Sha256 to a server that has
// enabled only SecurityPolicy None and presents no certificate, so the
// server must refuse the channel. The fixture's own client is connected
// on its own connection and is not the peer for this row. See harness.go.
//
// The row asserts that within respond the server answers with the
// transport's Error message carrying a Bad status, and that the
// connection's close follows within respond of the answer; it accepts a
// bare close as an answer too, and a ServiceFault carried in an OPN
// chunk, either of which a client can see, but scores silence - no
// frame, no Error message, no close - as the failure it is. The
// refusal is the row's stimulus and not its verdict: the row asserts
// nothing about which status the Error message carries beyond that it
// is Bad, because the point is that the client learns the refusal at
// all. It deliberately scores no bytes beyond the frame's message type.
//
// No reference stack's source has been read for this behaviour; what
// one would mean here - another server's answer to a refused OPN - is
// in README.md.

package server

import (
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uasc"
)

func TestRefusedOpenSecureChannelIsAnswered(t *testing.T) {
	h, teardown, why := startServerAndClient()
	defer teardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	// The offer names Basic256Sha256, a policy the fixture server has
	// not enabled, and presents no certificate: the server must refuse
	// the channel this OPN asks for.
	req := openSecureChannelRequest(nil)

	c, cTeardown, why := dialOPNPeer(h.endpoint)
	defer cTeardown()
	if why != "" {
		t.Errorf("gopcua's own behaviour made this run unscoreable: %s", why)
		return
	}
	if why := sendOPN(c, ua.SecurityPolicyURIBasic256Sha256, req); why != "" {
		t.Errorf("gopcua's own behaviour made this run unscoreable: %s", why)
		return
	}

	frame, errf, err := awaitOPNAnswer(c)
	switch {
	case errf != nil:
		if ua.StatusCode(errf.ErrorCode) == ua.StatusOK {
			t.Errorf("the server's Error message carried Good, not a Bad status: %s", errf)
			return
		}
		t.Logf("the refused OpenSecureChannel was answered with the transport's Error message: %s", errf)

	case frame != nil:
		// A frame the transport had no reason to send on a channel that
		// never opened can only be the server's answer to the refused
		// OPN. Whatever service body it carries, a refusal is Bad.
		if reason := carriesABadStatus(frame); reason != "" {
			t.Errorf("the refused OpenSecureChannel was answered with a frame that is not a refusal: %s", reason)
			return
		}
		t.Logf("the refused OpenSecureChannel was answered with an %q chunk", string(frame[:3]))

	case errors.Is(err, io.EOF):
		t.Logf("the refused OpenSecureChannel was answered with the connection's close")

	default:
		t.Errorf("the refused OpenSecureChannel got no answer the client could see: %v", err)
		return
	}

	// The Error message is followed by the connection's close, so no
	// client is left holding a connection the server has abandoned. The
	// bare-close arm above already has its answer; this read only
	// applies when a frame arrived first.
	if errf != nil || frame != nil {
		_, _, err := awaitOPNAnswer(c)
		if !errors.Is(err, io.EOF) {
			t.Errorf("the connection did not close within respond of the answer: %v", err)
		}
	}
}

// carriesABadStatus decodes one frame the server sent as its answer to
// a refused OpenSecureChannel and returns "" when the service body it
// carries reports a Bad status - a refusal, whatever costume it arrived
// in - or the reason it does not.
func carriesABadStatus(frame []byte) string {
	m := new(uasc.Message)
	if _, err := m.Decode(frame); err != nil {
		return fmt.Sprintf("it did not decode: %v", err)
	}
	resp, ok := m.Service.(ua.Response)
	if !ok {
		return fmt.Sprintf("it carried %T, not a service response", m.Service)
	}
	if resp.Header() == nil {
		return "it carried no response header"
	}
	if resp.Header().ServiceResult == ua.StatusOK {
		return fmt.Sprintf("it carried %T reporting Good", m.Service)
	}
	return ""
}
