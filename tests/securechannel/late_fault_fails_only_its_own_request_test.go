//go:build conformance

// A ServiceFault answers the one request that drew it. When it arrives
// for a request the client has already given up on, it concerns no
// request the client still waits for, and every other request in
// flight keeps waiting for its own answer.
//
// The clause: OPC 10000-4 §7.34: "The ServiceFault parameter shall be
// returned instead of the Service response message when the
// serviceResult is a StatusCode with Severity Bad." The fault takes the
// place of one response, so it carries the request handle of that one
// request and says nothing about any other.
//
// Neighbouring rows: service_fault_leaves_the_channel_open_test.go
// scores that a fault keeps the channel; error_message_reaches_the_
// caller_test.go scores the transport Error message, which carries no
// request id and does concern every request in flight.
//
// The row runs against the scripted peer from harness.go, under
// SecurityPolicy None, with the real opcua.Client. It sends a Read
// marked abandoned with a short deadline; the script holds its answer
// past that deadline, so the client stops waiting and forgets the
// request. While the answer is held, the row sends a second Read,
// marked held, with a generous deadline. The script then answers the
// abandoned Read with a ServiceFault and the held Read normally, in
// that order, because the peer serves one connection's requests one
// after the other.
//
// The row asserts only what the held Read returned: its own answer, or
// the abandoned request's fault. It declines, and does not score, when
// the fixture fails its half: the peer's own failure, the initial
// connect failing, the abandoned Read being answered inside its
// deadline, or the held Read failing with anything but the injected
// fault.
//
// On main since https://github.com/gopcua/opcua/pull/903 the row
// fails: a message with an error whose request id matches no handler
// fails every request in flight (uasc/secure_channel.go, the !ok
// branch after popHandler calls failPending), which is right for the
// transport Error message and wrong for a late ServiceFault.
package securechannel

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

// lateFaultStatus is the status the late ServiceFault carries. It is
// Bad and loses no channel, and no client path mints it on its own, so
// a held Read that returns it got the abandoned request's fault.
var lateFaultStatus = ua.StatusBadTooManyOperations

// abandonedMark and heldMark are the MaxAge values that tell the row's
// two Reads apart from each other and from the library's own Reads,
// which go out with MaxAge zero.
const (
	abandonedMark = 1111.5
	heldMark      = 2222.5
)

// abandonDeadline is the abandoned Read's deadline; holdFor is how long
// the script holds its answer. The held Read goes out after the
// deadline and well before the hold ends, so it is in flight when the
// late fault arrives.
const (
	abandonDeadline = 300 * time.Millisecond
	holdFor         = 2 * time.Second
	heldDeadline    = 10 * time.Second
)

func TestLateFaultFailsOnlyItsOwnRequest(t *testing.T) {
	token := channelToken{
		channelID: 1,
		tokenID:   1,
		createdAt: time.Now(),
		lifetime:  uint32(time.Hour / time.Millisecond),
	}
	peer, teardown, why := startPeer(peerScript{
		issue: token,
		renew: token,
		answer: func(req ua.Request, reqID uint32) ua.Response {
			switch r := req.(type) {
			case *ua.CreateSessionRequest:
				return createSessionResponse(reqID)
			case *ua.ActivateSessionRequest:
				return &ua.ActivateSessionResponse{
					ResponseHeader:  responseHeader(reqID, ua.StatusOK),
					Results:         []ua.StatusCode{},
					DiagnosticInfos: []*ua.DiagnosticInfo{},
				}
			case *ua.CloseSessionRequest:
				return &ua.CloseSessionResponse{
					ResponseHeader: responseHeader(reqID, ua.StatusOK),
				}
			case *ua.ReadRequest:
				if r.MaxAge == abandonedMark {
					time.Sleep(holdFor)
					return &ua.ServiceFault{
						ResponseHeader: responseHeader(reqID, lateFaultStatus),
					}
				}
				return readResponse(r, reqID)
			}
			return nil
		},
	})
	t.Cleanup(teardown)
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	client, err := opcua.NewClient("opc.tcp://"+peer.addr(),
		opcua.SecurityPolicy(ua.SecurityPolicyURINone),
		opcua.SecurityMode(ua.MessageSecurityModeNone),
		opcua.AutoReconnect(false),
	)
	if err != nil {
		t.Fatalf("could not set the test up: build the client: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), heldDeadline)
		defer cancel()
		_ = client.Close(ctx)
	})

	connectCtx, connectCancel := context.WithTimeout(context.Background(), heldDeadline)
	err = client.Connect(connectCtx)
	connectCancel()
	if err != nil {
		t.Fatalf("could not set the test up: the initial connect failed: %v", err)
	}

	abandonedCtx, abandonedCancel := context.WithTimeout(context.Background(), abandonDeadline)
	_, abandonedErr := client.Read(abandonedCtx, markedReadWith(abandonedMark))
	abandonedCancel()
	if !errors.Is(abandonedErr, context.DeadlineExceeded) {
		t.Fatalf("could not set the test up: the abandoned Read returned %v, "+
			"not its deadline, so the client never gave up on it", abandonedErr)
	}

	heldCtx, heldCancel := context.WithTimeout(context.Background(), heldDeadline)
	_, heldErr := client.Read(heldCtx, markedReadWith(heldMark))
	heldCancel()

	if why, fromGopcua := peer.setupCheck(); why != "" {
		if fromGopcua {
			t.Errorf("gopcua's own behaviour made this run unscoreable: %s", why)
			return
		}
		t.Fatalf("could not set the test up: %s", why)
	}

	switch {
	case heldErr == nil:
		t.Logf("the late fault for the abandoned Read left the held Read " +
			"alone: it got its own answer")
	case isServiceFault(heldErr, lateFaultStatus) || errors.Is(heldErr, lateFaultStatus):
		t.Errorf("the held Read failed with %v, the fault the server sent for "+
			"the abandoned Read: a late fault for one request failed another "+
			"request in flight", heldErr)
	default:
		t.Fatalf("could not set the test up: the held Read failed with %v, "+
			"neither its own answer nor the late fault", heldErr)
	}
}

// markedReadWith is a Read of the namespace array stamped with the
// given MaxAge mark.
func markedReadWith(mark float64) *ua.ReadRequest {
	return &ua.ReadRequest{
		MaxAge: mark,
		NodesToRead: []*ua.ReadValueID{{
			NodeID:      ua.NewNumericNodeID(0, 2255),
			AttributeID: ua.AttributeIDValue,
		}},
	}
}
