//go:build conformance

// An Error message the server sends to refuse the channel reaches the
// application that dialled: the request in flight does not wait out its
// timeout or surface as the end of the stream, it returns the status the
// server sent.
//
// The clauses: OPC 10000-6 §7.1.5:
// "When a protocol level error occurs that cannot be recovered, the Server
// shall send an Error Message to the Client and closes the TransportConnection
// gracefully. When the Client receives an Error Message it reports the error
// to the application and closes the TransportConnection gracefully."
// and §7.1.2.5 for the Error message's own fields, whose Error field is "The
// numeric code for the error. Possible values are listed in Table 79."
// Bad_SecurityChecksFailed is Table 79's "The Message was rejected because it
// could not be verified."
// https://reference.opcfoundation.org/Core/Part6/v105/docs/7.1.5
//
// No conformance unit covers this: Part 7's units are service units, and
// this is a Part 6 transport obligation (not verified beyond that reading).
//
// The behaviour is a client obligation the UACP layer cannot discharge alone:
// an Error message is not a MessageChunk, it carries no sequence header and
// no request id, so the error arrives at the channel with none to match the
// request waiting for it, and reporting it to the application means handing
// it to that request - which is what the row scores, on the caller of Dial.
//
// Neighbouring rows: service_fault_leaves_the_channel_open_test.go scores a
// well-formed ServiceFault the channel must survive, where this row scores
// the transport Error that ends it; expired_security_token_is_rejected_
// test.go and received_sequence_number_is_verified_test.go score chunks
// the channel must reject once open, where this row scores a channel the
// server refused to open. The rows in ../reconnect score the client after a
// live channel went away, where here no session and no monitor ever start -
// Dial starts neither - so the row scores exactly what the dialling
// application sees and nothing behind it.
//
// The row runs against the scripted peer from harness.go, its script's
// answerOPNWith set to Bad_SecurityChecksFailed: the peer answers the
// client's OpenSecureChannelRequest with an Error message carrying that
// status and closes the transport, both per §7.1.5. The client is the real
// opcua.Client, driven through Dial and no further, bounded by the harness's
// own bound. See harness.go.
//
// The row asserts that Dial returns an error carrying Bad_SecurityChecksFailed
// - the status the server sent, however the error is wrapped - and nothing
// about the error's form, the same scoring isServiceFault gives a ServiceFault
// row. The known-bug arm is keyed on a presence a fixed client does not
// show: Dial returning the end of the stream, io.EOF, which is what an
// unfixed client returns once the dropped Error is followed by the peer's
// close. Any other error that does not carry the status is red whether or
// not the constant stands, so a regression to a timeout or to a different
// error is not logged as this bug. It declines when the peer's half fails
// or when no OpenSecureChannelRequest reached the peer, because then the
// refusal was never sent. What it deliberately does not assert: that the
// client closes the transport, the clause's second half, because the peer
// already closed its side and nothing observable is left on this fixture;
// and anything about reconnects, of which a failing dial starts none.
//
// Reference stack read: open62541's client hands the ERR's status to the
// application - processERRResponse (src/client/ua_client_connect.c) decodes
// the TcpErrorMessage and calls setConnectStatus with its error, which
// closes the channel, and __UA_Client_connect returns client->connectStatus
// to the caller of UA_Client_connect. A client built that way passes this
// row.

package securechannel

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

func TestErrorMessageReachesTheCaller(t *testing.T) {
	// knownBug records that gopcua does not do this yet; the text is logged
	// in place of a failure. README.md says when to delete it.
	const knownBug = "an Error message the server sends to refuse the channel carries no request id, so the channel drops it and the dialling caller sees the end of the stream instead of the status the server sent"

	peer, teardown, why := startPeer(peerScript{
		answerOPNWith: uint32(ua.StatusBadSecurityChecksFailed),
	})
	t.Cleanup(teardown)
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	client, err := opcua.NewClient("opc.tcp://"+peer.addr(),
		opcua.SecurityPolicy(ua.SecurityPolicyURINone),
		opcua.SecurityMode(ua.MessageSecurityModeNone),
	)
	if err != nil {
		t.Fatalf("could not set the test up: build the client: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), bound)
		defer cancel()
		_ = client.Close(ctx)
	})

	dialCtx, cancel := context.WithTimeout(context.Background(), bound)
	dialErr := client.Dial(dialCtx)
	cancel()

	if why, fromGopcua := peer.setupCheck(); why != "" {
		if fromGopcua {
			t.Errorf("gopcua's own behaviour made this run unscoreable: %s", why)
			return
		}
		t.Fatalf("could not set the test up: %s", why)
	}
	if len(peer.record().OPNs) == 0 {
		t.Fatalf("could not set the test up: no OpenSecureChannelRequest " +
			"reached the peer, so the refusal was never sent")
	}

	switch {
	case dialErr == nil:
		t.Errorf("the server refused the channel with Bad_SecurityChecksFailed " +
			"and Dial returned no error")
	case errors.Is(dialErr, ua.StatusBadSecurityChecksFailed) && knownBug != "":
		t.Errorf("this now passes (Dial returned the status the server sent: %v) - "+
			"delete the knownBug constant, every arm that reads it, and anything only those arms used, in the commit that fixed it", dialErr)
	case errors.Is(dialErr, ua.StatusBadSecurityChecksFailed):
		t.Logf("Dial returned the status the server sent it: %v", dialErr)
	case errors.Is(dialErr, io.EOF) && knownBug != "":
		t.Logf("known bug: %s (Dial returned %v)", knownBug, dialErr)
	default:
		t.Errorf("the server refused the channel with Bad_SecurityChecksFailed, and "+
			"Dial returned %v, which does not carry it", dialErr)
	}
}
