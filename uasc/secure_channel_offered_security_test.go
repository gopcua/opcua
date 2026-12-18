// Copyright 2018-2026 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package uasc

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"io"
	"math"
	"net"
	"testing"
	"time"

	"github.com/gopcua/opcua/errors"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/gopcua/opcua/uapolicy"
	"github.com/stretchr/testify/require"
)

// TestServerChannelAcceptsOnlyOfferedSecurity_Part4_562 verifies that a
// server SecureChannel configured with the security pairs a server offers
// refuses an OpenSecureChannel that asks for anything else: a policy the
// server does not offer with Bad_SecurityPolicyRejected, a mode it does not
// offer with that policy with Bad_SecurityModeRejected, and a renewal that
// tries to change the security of an open channel.
//
// OPC 10000-4 v1.05 §5.6.2.3 Table 12:
//
//	"Bad_SecurityModeRejected The security mode does not meet the
//	 requirements set by the server."
//	"Bad_SecurityPolicyRejected The security policy does not meet the
//	 requirements set by the Server."
//
// and OPC 10000-4 §5.6.2.2: RENEW "creates a new SecurityToken for an
// existing SecureChannel", so a renewal keeps the security the channel was
// opened with.
func TestServerChannelAcceptsOnlyOfferedSecurity_Part4_562(t *testing.T) {
	// the pairs the server offers: Basic256Sha256, SignAndEncrypt only
	offered := map[string][]ua.MessageSecurityMode{
		ua.SecurityPolicyURIBasic256Sha256: {ua.MessageSecurityModeSignAndEncrypt},
	}

	cliCertDER, cliKey := genThumbprintTestCert(t, "gopcua offered security test client")
	srvCertDER, srvKey := genThumbprintTestCert(t, "gopcua offered security test server")

	serverTCP, clientTCP := newTestTCPConnPair(t)
	defer serverTCP.Close()
	defer clientTCP.Close()

	srvConn, err := uacp.NewConn(serverTCP, &uacp.Acknowledge{
		ReceiveBufSize: 65535,
		SendBufSize:    65535,
		MaxMessageSize: 2 * 1024 * 1024,
		MaxChunkCount:  512,
	})
	require.NoError(t, err)

	s, err := NewServerSecureChannel("opc.tcp://localhost", srvConn,
		&Config{
			SecurityPolicyURI:       ua.SecurityPolicyURINone,
			SecurityMode:            ua.MessageSecurityModeNone,
			LocalKey:                srvKey,
			Certificate:             srvCertDER,
			OfferedSecurityPolicies: offered,
		},
		make(chan error, 1), 1, 1, 1)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// A policy the server does not offer is refused before the channel
	// adopts it, so an OPN under SecurityPolicy Basic256, which the server
	// does not offer either, needs no cryptography to be rejected.
	// SecurityPolicy None is not a good fit for this leg: a None/None OPN
	// is always answered for discovery (see
	// TestServerChannelAnswersDiscoveryOPN_Part4_554).
	writeOPN(t, clientTCP, 1, 1, ua.SecurityTokenRequestTypeIssue,
		ua.SecurityPolicyURIBasic256, ua.MessageSecurityModeSignAndEncrypt, cliKey, cliCertDER, srvCertDER)
	_, err = s.readChunk()
	require.Error(t, err)
	require.True(t, errors.Is(err, ua.StatusBadSecurityPolicyRejected), "want Bad_SecurityPolicyRejected, got %v", err)

	// A mode the server does not offer with the policy is refused when the
	// OPN request is handled, after the OPN itself was decrypted under the
	// offered policy.
	writeOPN(t, clientTCP, 2, 2, ua.SecurityTokenRequestTypeIssue,
		ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeSign, cliKey, cliCertDER, srvCertDER)
	msg := s.Receive(ctx)
	require.Error(t, msg.Err)
	require.True(t, errors.Is(msg.Err, ua.StatusBadSecurityModeRejected), "want Bad_SecurityModeRejected, got %v", msg.Err)

	// A refused OPN is answered and the server then closes the
	// connection, so the offered pair opens a channel on a new one.
	s, clientTCP = newOfferedSecurityChannel(t, offered, srvKey, srvCertDER)

	// The offered pair opens the channel.
	writeOPN(t, clientTCP, 3, 3, ua.SecurityTokenRequestTypeIssue,
		ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeSignAndEncrypt, cliKey, cliCertDER, srvCertDER)
	msg = s.Receive(ctx)
	require.NoError(t, msg.Err)
	require.True(t, s.HasMessageSecurity())

	// A renewal cannot change the security of the open channel.
	writeOPN(t, clientTCP, 4, 4, ua.SecurityTokenRequestTypeRenew,
		ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeSign, cliKey, cliCertDER, srvCertDER)
	msg = s.Receive(ctx)
	require.Error(t, msg.Err)
	require.True(t, errors.Is(msg.Err, ua.StatusBadSecurityModeRejected), "want Bad_SecurityModeRejected, got %v", msg.Err)

	// A renewal that keeps the security of the open channel is served.
	writeOPN(t, clientTCP, 5, 5, ua.SecurityTokenRequestTypeRenew,
		ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeSignAndEncrypt, cliKey, cliCertDER, srvCertDER)
	msg = s.Receive(ctx)
	require.NoError(t, msg.Err)
}

// TestServerChannelAnswersDiscoveryOPN_Part4_554 verifies that a server
// SecureChannel answers a SecurityPolicy None / SecurityMode None
// OpenSecureChannel even when the server offers no None endpoint, because
// the discovery services shall not require message security (see
// server/service_handlers.go for the rule and its citation).
//
// SecurityPolicy None still pairs with no mode but None: anything else the
// client asks for under it is refused with Bad_SecurityModeRejected (OPC
// 10000-4 §5.6.2.3: "The security mode does not meet the requirements set
// by the server."). What the server then allows on the discovery channel is
// pinned in server/, by TestDiscoveryChannelOfASecureOnlyServer_Part4_554.
func TestServerChannelAnswersDiscoveryOPN_Part4_554(t *testing.T) {
	// the pairs the server offers: Basic256Sha256, SignAndEncrypt only —
	// None is not among them
	offered := map[string][]ua.MessageSecurityMode{
		ua.SecurityPolicyURIBasic256Sha256: {ua.MessageSecurityModeSignAndEncrypt},
	}

	srvCertDER, srvKey := genThumbprintTestCert(t, "gopcua discovery OPN test server")

	serverTCP, clientTCP := newTestTCPConnPair(t)
	defer serverTCP.Close()
	defer clientTCP.Close()

	srvConn, err := uacp.NewConn(serverTCP, &uacp.Acknowledge{
		ReceiveBufSize: 65535,
		SendBufSize:    65535,
		MaxMessageSize: 2 * 1024 * 1024,
		MaxChunkCount:  512,
	})
	require.NoError(t, err)

	s, err := NewServerSecureChannel("opc.tcp://localhost", srvConn,
		&Config{
			SecurityPolicyURI:       ua.SecurityPolicyURINone,
			SecurityMode:            ua.MessageSecurityModeNone,
			LocalKey:                srvKey,
			Certificate:             srvCertDER,
			OfferedSecurityPolicies: offered,
		},
		make(chan error, 1), 1, 1, 1)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// SecurityPolicy None with a mode other than None is refused.
	writeOPN(t, clientTCP, 1, 1, ua.SecurityTokenRequestTypeIssue,
		ua.SecurityPolicyURINone, ua.MessageSecurityModeSign, nil, nil, srvCertDER)
	msg := s.Receive(ctx)
	require.Error(t, msg.Err)
	require.True(t, errors.Is(msg.Err, ua.StatusBadSecurityModeRejected), "want Bad_SecurityModeRejected, got %v", msg.Err)

	// A refused OPN is answered and the server then closes the
	// connection, so the None/None OPN goes out on a new one.
	s, clientTCP = newOfferedSecurityChannel(t, offered, srvKey, srvCertDER)

	// The None/None OPN the discovery services run over is answered even
	// though the server offers no None endpoint.
	writeOPN(t, clientTCP, 2, 2, ua.SecurityTokenRequestTypeIssue,
		ua.SecurityPolicyURINone, ua.MessageSecurityModeNone, nil, nil, srvCertDER)
	msg = s.Receive(ctx)
	require.NoError(t, msg.Err)
	require.False(t, s.HasMessageSecurity())
}

// TestRejectedOPNLeavesAcceptedSecurityUnchanged verifies that an
// OpenSecureChannel the server refuses changes nothing about the security
// the channel reports: the accepted token keeps the pair it was opened
// with, never the pair of an OPN that is still being validated or was
// refused. The server's service dispatch reads HasMessageSecurity on
// another goroutine, so a request it handles while a later OPN is being
// refused must still see the accepted pair — on a discovery channel, a
// refused OPN must not turn the channel into one the dispatch considers
// secured.
func TestRejectedOPNLeavesAcceptedSecurityUnchanged(t *testing.T) {
	// the pairs the server offers: Basic256Sha256, SignAndEncrypt only —
	// None is not among them
	offered := map[string][]ua.MessageSecurityMode{
		ua.SecurityPolicyURIBasic256Sha256: {ua.MessageSecurityModeSignAndEncrypt},
	}

	cliCertDER, cliKey := genThumbprintTestCert(t, "gopcua rejected OPN test client")
	srvCertDER, srvKey := genThumbprintTestCert(t, "gopcua rejected OPN test server")

	serverTCP, clientTCP := newTestTCPConnPair(t)
	defer serverTCP.Close()
	defer clientTCP.Close()

	srvConn, err := uacp.NewConn(serverTCP, &uacp.Acknowledge{
		ReceiveBufSize: 65535,
		SendBufSize:    65535,
		MaxMessageSize: 2 * 1024 * 1024,
		MaxChunkCount:  512,
	})
	require.NoError(t, err)

	s, err := NewServerSecureChannel("opc.tcp://localhost", srvConn,
		&Config{
			SecurityPolicyURI:       ua.SecurityPolicyURINone,
			SecurityMode:            ua.MessageSecurityModeNone,
			LocalKey:                srvKey,
			Certificate:             srvCertDER,
			OfferedSecurityPolicies: offered,
		},
		make(chan error, 1), 1, 1, 1)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// An OPN whose policy the server refuses is refused before the
	// channel adopts it, and changes nothing about what the channel
	// reports.
	writeOPN(t, clientTCP, 1, 1, ua.SecurityTokenRequestTypeIssue,
		ua.SecurityPolicyURIBasic256, ua.MessageSecurityModeSignAndEncrypt, cliKey, cliCertDER, srvCertDER)
	_, err = s.readChunk()
	require.Error(t, err)
	require.True(t, errors.Is(err, ua.StatusBadSecurityPolicyRejected), "want Bad_SecurityPolicyRejected, got %v", err)
	requireAcceptedSecurity(t, s, ua.SecurityPolicyURINone, ua.MessageSecurityModeNone)

	// The None/None discovery OPN opens the channel.
	writeOPN(t, clientTCP, 2, 2, ua.SecurityTokenRequestTypeIssue,
		ua.SecurityPolicyURINone, ua.MessageSecurityModeNone, nil, nil, srvCertDER)
	msg := s.Receive(ctx)
	require.NoError(t, msg.Err)
	requireAcceptedSecurity(t, s, ua.SecurityPolicyURINone, ua.MessageSecurityModeNone)

	// An OPN whose mode the server refuses must not change what the
	// channel reports either: its policy is adopted to validate the OPN
	// itself, but the channel keeps answering with the security of the
	// token it accepted.
	writeOPN(t, clientTCP, 3, 3, ua.SecurityTokenRequestTypeIssue,
		ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeSign, cliKey, cliCertDER, srvCertDER)
	msg = s.Receive(ctx)
	require.Error(t, msg.Err)
	require.True(t, errors.Is(msg.Err, ua.StatusBadSecurityModeRejected), "want Bad_SecurityModeRejected, got %v", msg.Err)
	requireAcceptedSecurity(t, s, ua.SecurityPolicyURINone, ua.MessageSecurityModeNone)

	// A renewal that keeps the accepted security is served and leaves the
	// accepted pair unchanged.
	writeOPN(t, clientTCP, 4, 4, ua.SecurityTokenRequestTypeRenew,
		ua.SecurityPolicyURINone, ua.MessageSecurityModeNone, nil, nil, srvCertDER)
	msg = s.Receive(ctx)
	require.NoError(t, msg.Err)
	requireAcceptedSecurity(t, s, ua.SecurityPolicyURINone, ua.MessageSecurityModeNone)
}

// requireAcceptedSecurity asserts that the security of the token the
// server channel accepted — the pair HasMessageSecurity reads, under
// the mutex that guards it — is policy with mode, and that the predicate
// answers accordingly.
func requireAcceptedSecurity(t *testing.T, s *SecureChannel, policy string, mode ua.MessageSecurityMode) {
	t.Helper()
	s.openedMu.Lock()
	openedPolicy, openedMode := s.openedPolicy, s.openedMode
	s.openedMu.Unlock()
	require.Equal(t, policy, openedPolicy)
	require.Equal(t, mode, openedMode)
	require.Equal(t, policy != ua.SecurityPolicyURINone || mode != ua.MessageSecurityModeNone, s.HasMessageSecurity())
}

// TestHasMessageSecurity verifies the one exported view of the accepted
// token's security the server's service dispatch reads: it reports whether
// the channel's accepted security token was opened with message security —
// true when either the accepted policy or the accepted mode is not None —
// reading the accepted token, never the config an OpenSecureChannel still
// being validated has begun to change.
func TestHasMessageSecurity(t *testing.T) {
	for _, tt := range []struct {
		name        string
		policy      string
		mode        ua.MessageSecurityMode
		hasSecurity bool
	}{
		{"None/None", ua.SecurityPolicyURINone, ua.MessageSecurityModeNone, false},
		{"a secured policy", ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeSignAndEncrypt, true},
		{"a secured policy with mode None", ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeNone, true},
		{"policy None with a secured mode", ua.SecurityPolicyURINone, ua.MessageSecurityModeSign, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// The config the predicate must not read: a client channel's
			// config names the endpoint it dials, and on a server channel an
			// OPN still being validated has begun to change it.
			cfg := &Config{
				SecurityPolicyURI: ua.SecurityPolicyURIBasic256Sha256,
				SecurityMode:      ua.MessageSecurityModeSignAndEncrypt,
			}
			s := &SecureChannel{
				cfg:          cfg,
				openedPolicy: tt.policy,
				openedMode:   tt.mode,
			}
			require.Equal(t, tt.hasSecurity, s.HasMessageSecurity())
		})
	}
}

// writeOPN builds an OpenSecureChannel chunk asking for policy and mode the
// way a client emits it — signed and encrypted with the security policy's
// asymmetric algorithms, plain under SecurityPolicy None — and writes it to
// the wire.
func writeOPN(t *testing.T, w io.Writer, seq, reqID uint32, reqType ua.SecurityTokenRequestType, policy string, mode ua.MessageSecurityMode, cliKey *rsa.PrivateKey, cliCertDER, srvCertDER []byte) {
	t.Helper()

	srvCert, err := x509.ParseCertificate(srvCertDER)
	require.NoError(t, err)
	cliAlgo, err := uapolicy.Asymmetric(policy, cliKey, srvCert.PublicKey.(*rsa.PublicKey))
	require.NoError(t, err)

	m := &Message{
		MessageHeader: &MessageHeader{
			Header:                   NewHeader(MessageTypeOpenSecureChannel, ChunkTypeFinal, 0),
			AsymmetricSecurityHeader: NewAsymmetricSecurityHeader(policy, cliCertDER, uapolicy.Thumbprint(srvCertDER)),
			SequenceHeader:           NewSequenceHeader(seq, reqID),
		},
		TypeID: ua.NewFourByteExpandedNodeID(0, id.OpenSecureChannelRequest_Encoding_DefaultBinary),
		Service: &ua.OpenSecureChannelRequest{
			RequestHeader: &ua.RequestHeader{
				AuthenticationToken: ua.NewTwoByteNodeID(0),
				Timestamp:           time.Now(),
				AdditionalHeader:    ua.NewExtensionObject(nil),
			},
			RequestType:       reqType,
			SecurityMode:      mode,
			ClientNonce:       []byte{},
			RequestedLifetime: 3600000,
		},
	}
	chunks, err := m.EncodeChunks(math.MaxUint32)
	require.NoError(t, err)
	require.Len(t, chunks, 1)

	enc := &channelInstance{
		sc:   &SecureChannel{cfg: &Config{SecurityMode: mode, SecurityPolicyURI: policy}},
		algo: cliAlgo,
	}
	cipher, err := enc.signAndEncrypt(m, chunks[0])
	require.NoError(t, err)
	_, err = w.Write(cipher)
	require.NoError(t, err)
}

// newOfferedSecurityChannel opens a server SecureChannel that offers the
// given policies and modes on a fresh connection, and returns it with the
// client end of that connection. Both ends are closed when the test ends.
func newOfferedSecurityChannel(t *testing.T, offered map[string][]ua.MessageSecurityMode, srvKey *rsa.PrivateKey, srvCertDER []byte) (*SecureChannel, *net.TCPConn) {
	t.Helper()

	serverTCP, clientTCP := newTestTCPConnPair(t)
	t.Cleanup(func() {
		serverTCP.Close()
		clientTCP.Close()
	})

	srvConn, err := uacp.NewConn(serverTCP, &uacp.Acknowledge{
		ReceiveBufSize: 65535,
		SendBufSize:    65535,
		MaxMessageSize: 2 * 1024 * 1024,
		MaxChunkCount:  512,
	})
	require.NoError(t, err)

	s, err := NewServerSecureChannel("opc.tcp://localhost", srvConn,
		&Config{
			SecurityPolicyURI:       ua.SecurityPolicyURINone,
			SecurityMode:            ua.MessageSecurityModeNone,
			LocalKey:                srvKey,
			Certificate:             srvCertDER,
			OfferedSecurityPolicies: offered,
		},
		make(chan error, 1), 1, 1, 1)
	require.NoError(t, err)
	return s, clientTCP
}
