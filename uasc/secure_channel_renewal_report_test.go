// Copyright 2018-2020 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package uasc

import (
	"testing"
	"time"

	"github.com/gopcua/opcua/errors"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/gopcua/opcua/uapolicy"
	"github.com/stretchr/testify/require"
)

// renewalTestTimeout bounds every wait in the tests below: it is far longer
// than a renewal timer plus a request timeout, so a test that reaches it
// has watched the renewal fail without the channel reporting it.
const renewalTestTimeout = 5 * time.Second

// renewalTestRequestTimeout bounds the renewal request itself; the fake
// servers below answer it, or starve it, well within this window.
const renewalTestRequestTimeout = 500 * time.Millisecond

// newRenewalTestChannel returns a client secure channel in the state a
// successful OpenSecureChannel exchange leaves it in — one active channel
// instance whose token lives for the given lifetime — together with that
// instance and the fake server's end of the underlying TCP pair. The
// channel runs the real renewal timer against the pair: the renewal is a
// real OpenSecureChannel request the fake server receives and answers.
func newRenewalTestChannel(t *testing.T, errch chan error, lifetime time.Duration) (*SecureChannel, *channelInstance, *uacp.Conn) {
	t.Helper()

	serverTCP, clientTCP := newTestTCPConnPair(t)
	t.Cleanup(func() {
		serverTCP.Close()
		clientTCP.Close()
	})

	ack := &uacp.Acknowledge{
		ReceiveBufSize: 64 * 1024,
		SendBufSize:    64 * 1024,
		MaxMessageSize: 2 * 1024 * 1024,
		MaxChunkCount:  512,
	}
	conn, err := uacp.NewConn(clientTCP, ack)
	require.NoError(t, err)

	cfg := &Config{
		SecurityPolicyURI: ua.SecurityPolicyURINone,
		SecurityMode:      ua.MessageSecurityModeNone,
		RequestTimeout:    renewalTestRequestTimeout,
	}
	sc, err := NewSecureChannel("", conn, cfg, errch)
	require.NoError(t, err)

	instance := newChannelInstance(sc)
	// the symmetric algorithm the None policy grants, as
	// handleOpenSecureChannelResponse would have set it
	algo, err := uapolicy.Symmetric(ua.SecurityPolicyURINone, nil, nil)
	require.NoError(t, err)
	instance.algo = algo
	instance.state = channelActive
	instance.secureChannelID = 1
	instance.securityTokenID = 1
	instance.revisedLifetime = lifetime
	instance.SetMaximumBodySize(int(conn.SendBufSize()))
	sc.activeInstance = instance
	sc.instances[1] = []*channelInstance{instance}

	srvConn, err := uacp.NewConn(serverTCP, ack)
	require.NoError(t, err)

	return sc, instance, srvConn
}

// TestScheduleRenewalReportsFailedRenewal verifies that a token renewal
// the server refuses reaches the owner of the channel through the error
// channel it passed to NewSecureChannel. A client renews its token at 75%
// of the token's lifetime precisely so that the new token is in place
// before the old one expires (OPC 10000-6 §6.7.4, OPC 10000-4 §5.6.2); a
// renewal that fails leaves the channel running on a token that will
// expire, and whose chunks the server will then refuse, so the owner must
// learn of the failure at once instead of when the token runs out. The
// ServiceFault below carries a service error rather than a channel error,
// so the dispatcher does not forward it on its own: the renewal's own
// return path is the only way the refusal can reach the owner.
func TestScheduleRenewalReportsFailedRenewal(t *testing.T) {
	errch := make(chan error, 1)
	sc, instance, srvConn := newRenewalTestChannel(t, errch, 400*time.Millisecond)

	// the fake server: answer the renewal's OpenSecureChannel request with
	// a ServiceFault, the response a server sends for a request it does
	// not process
	serverErr := make(chan error, 1)
	go func() {
		srvConn.SetReadDeadline(time.Now().Add(renewalTestTimeout))
		b, err := srvConn.Receive()
		if err != nil {
			serverErr <- err
			return
		}
		if got := string(b[:3]); got != MessageTypeOpenSecureChannel {
			serverErr <- errors.Errorf("fake server: want %s request, got %q", MessageTypeOpenSecureChannel, got)
			return
		}

		// An OPN chunk's request id sits behind the asymmetric security
		// header, whose length varies with the security policy, so decode
		// the chunk instead of reading at a fixed offset.
		chunk := new(MessageChunk)
		if _, err := chunk.Decode(b); err != nil {
			serverErr <- err
			return
		}
		seqHdr := new(SequenceHeader)
		if _, err := seqHdr.Decode(chunk.Data); err != nil {
			serverErr <- err
			return
		}

		fault := &ua.ServiceFault{
			ResponseHeader: &ua.ResponseHeader{
				Timestamp:          time.Now(),
				RequestHandle:      seqHdr.RequestID,
				ServiceResult:      ua.StatusBadInternalError,
				ServiceDiagnostics: &ua.DiagnosticInfo{},
				StringTable:        []string{},
				AdditionalHeader:   ua.NewExtensionObject(nil),
			},
		}
		m := &Message{
			MessageHeader: &MessageHeader{
				Header:                  NewHeader(MessageTypeMessage, ChunkTypeFinal, chunk.Header.SecureChannelID),
				SymmetricSecurityHeader: NewSymmetricSecurityHeader(1),
				SequenceHeader:          NewSequenceHeader(1, seqHdr.RequestID),
			},
			TypeID:  ua.NewFourByteExpandedNodeID(0, id.ServiceFault_Encoding_DefaultBinary),
			Service: fault,
		}
		encoded, err := m.Encode()
		if err != nil {
			serverErr <- err
			return
		}
		srvConn.SetWriteDeadline(time.Now().Add(renewalTestTimeout))
		if _, err := srvConn.Write(encoded); err != nil {
			serverErr <- err
			return
		}
		serverErr <- nil
	}()

	// the renewal timer fires within the sub-second token lifetime
	go sc.scheduleRenewal(instance)

	select {
	case err := <-errch:
		require.ErrorIs(t, err, ua.StatusBadInternalError, "the reported error is the server's refusal of the renewal")
	case <-time.After(renewalTestTimeout):
		select {
		case err := <-serverErr:
			if err != nil {
				t.Fatalf("fake server failed: %v", err)
			}
		default:
		}
		require.Fail(t, "the refused renewal was not reported on the channel's error channel")
	}
}

// TestScheduleRenewalSilentWhenChannelClosesBeforeRenewal verifies that a
// channel whose owner closes it before the renewal timer fires reports
// nothing for the renewal: the closing takes the renewal with it, and a
// late report would make the owner's monitor reconnect a channel that is
// being taken down.
func TestScheduleRenewalSilentWhenChannelClosesBeforeRenewal(t *testing.T) {
	errch := make(chan error, 1)
	// a token long-lived enough that the renewal timer is still pending
	// when the channel closes
	const lifetime = 2 * time.Second
	sc, instance, _ := newRenewalTestChannel(t, errch, lifetime)

	// the channel is closing before the renewal timer fires
	close(sc.closing)

	go sc.scheduleRenewal(instance)

	// wait past the point a renewal the closing checks let through would
	// have been reported: the timer fires at 75 % of the lifetime, and
	// the request then fails after its own deadline
	select {
	case err := <-errch:
		require.Failf(t, "renewal reported for a closing channel", "the channel reported %v", err)
	case <-time.After(3*lifetime/4 + renewalTestRequestTimeout + timeoutLeniency + 500*time.Millisecond):
	}
}

// TestScheduleRenewalSilentWhenChannelClosesDuringRenewal verifies the
// other way a closing channel can meet its renewal: the renewal request is
// already on the wire, no answer is coming, and the channel starts
// closing while the renewal waits for one. The renewal then fails while
// the channel is closing, and that failure must not be reported.
func TestScheduleRenewalSilentWhenChannelClosesDuringRenewal(t *testing.T) {
	errch := make(chan error, 1)
	sc, instance, srvConn := newRenewalTestChannel(t, errch, 200*time.Millisecond)

	// the fake server takes the renewal request and never answers it
	opnReceived := make(chan error, 1)
	go func() {
		srvConn.SetReadDeadline(time.Now().Add(renewalTestTimeout))
		b, err := srvConn.Receive()
		if err != nil {
			opnReceived <- err
			return
		}
		if got := string(b[:3]); got != MessageTypeOpenSecureChannel {
			opnReceived <- errors.Errorf("fake server: want %s request, got %q", MessageTypeOpenSecureChannel, got)
			return
		}
		opnReceived <- nil
	}()

	// the renewal timer fires within the sub-second token lifetime
	go sc.scheduleRenewal(instance)
	require.NoError(t, <-opnReceived, "the fake server received the renewal request")

	// the renewal is in flight: it was sent, and no answer is coming
	close(sc.closing)

	// the renewal fails when its request times out; nothing may be
	// reported for a failure observed while the channel is closing. The
	// wait spans twice the request's own deadline, so a report the closing
	// check let through cannot land after the test stopped listening.
	select {
	case err := <-errch:
		require.Failf(t, "renewal reported for a closing channel", "the channel reported %v", err)
	case <-time.After(2 * (renewalTestRequestTimeout + timeoutLeniency)):
	}
}
