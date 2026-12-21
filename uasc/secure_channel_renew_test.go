// Copyright 2018-2020 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package uasc

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/gopcua/opcua/id"
	uatest "github.com/gopcua/opcua/tests/python"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/gopcua/opcua/uapolicy"
	"github.com/stretchr/testify/require"
)

const (
	// renewTestChannelID and renewTestTokenID are the channel and token
	// ids a channel broker hands the server channel, in the shape of
	// server/channel_broker.go's per-connection seeds.
	renewTestChannelID = uint32(1000)
	renewTestTokenID   = uint32(2000)

	// renewTestLongLifetime is a token lifetime long enough that no
	// expiration timer the handler schedules fires during a test.
	renewTestLongLifetime = uint32(time.Hour / time.Millisecond)

	// renewTestShortLifetime is the lifetime the grace-window test
	// issues its first token with: the grace window that lifetime buys
	// - 25 % on top of it, 1000 ms here (OPC 10000-4 §5.6.2.1) - is wide
	// enough to assert a message under the expired token well inside it,
	// while the token's instance is still dropped within the test's
	// bound once the window closes.
	renewTestShortLifetime = uint32(4000)
)

// newServerRenewTestChannel builds a server-kind SecureChannel over a real
// TCP pair, the way TestSendResponseWithContextWritesAllChunks does, so the
// OPN responses the handler writes reach a socket the test reads them from.
// It returns the channel and the client end of the pair.
func newServerRenewTestChannel(t *testing.T, cfg *Config) (*SecureChannel, *net.TCPConn) {
	t.Helper()

	serverTCP, clientTCP := newTestTCPConnPair(t)
	t.Cleanup(func() { _ = serverTCP.Close() })
	t.Cleanup(func() { _ = clientTCP.Close() })

	uacpConn, err := uacp.NewConn(serverTCP, &uacp.Acknowledge{
		ReceiveBufSize: 64 * 1024,
		SendBufSize:    64 * 1024,
		MaxMessageSize: 2 * 1024 * 1024,
		MaxChunkCount:  512,
	})
	require.NoError(t, err)

	errch := make(chan error, 1)
	s, err := NewServerSecureChannel("", uacpConn, cfg, errch, renewTestChannelID, 999, renewTestTokenID)
	require.NoError(t, err)

	// Stop the expiration timers the handler schedules once the run is
	// over; without this they outlive the test by the tokens' lifetimes.
	t.Cleanup(func() { close(s.closing) })

	return s, clientTCP
}

// decodeOpenResponse reads the OPN response chunk the handler wrote to the
// pair's client end and decodes it the way the client's readChunk does:
// MessageChunk.Decode, verify and decrypt - with verify, the client-side
// instance holding the peer's crypto, or nil when the policy is None and
// the chunk is plaintext - then the sequence header and the service. It
// returns the response, or "" and the reason the chunk did not decode.
func decodeOpenResponse(t *testing.T, clientTCP *net.TCPConn, verify *channelInstance) (*ua.OpenSecureChannelResponse, error) {
	t.Helper()

	result := readChunksUntilFinal(clientTCP)
	if result.err != nil {
		return nil, errors.New("read the OPN response: " + result.err.Error())
	}
	if len(result.chunks) != 1 {
		return nil, errors.New("the OPN response came as more than one chunk")
	}
	chunk := result.chunks[0]

	m := new(MessageChunk)
	if _, err := m.Decode(chunk); err != nil {
		return nil, errors.New("decode the OPN response headers: " + err.Error())
	}

	data := m.Data
	if verify != nil {
		var err error
		data, err = verify.verifyAndDecrypt(m, chunk)
		if err != nil {
			return nil, errors.New("verify the OPN response: " + err.Error())
		}
	}

	seq := new(SequenceHeader)
	n, err := seq.Decode(data)
	if err != nil {
		return nil, errors.New("decode the response's sequence header: " + err.Error())
	}
	_, svc, err := ua.DecodeService(data[n:])
	if err != nil {
		return nil, errors.New("decode the response's service: " + err.Error())
	}
	resp, ok := svc.(*ua.OpenSecureChannelResponse)
	if !ok {
		return nil, errors.New("the OPN response decoded as something else")
	}
	return resp, nil
}

// openSecureChannel drives handleOpenSecureChannelRequest, the function the
// dispatcher reaches off every OPN chunk, and returns the decoded response.
func openSecureChannel(t *testing.T, s *SecureChannel, clientTCP *net.TCPConn, verify *channelInstance, requestType ua.SecurityTokenRequestType, clientNonce []byte, lifetime uint32) (*ua.OpenSecureChannelResponse, error) {
	t.Helper()

	req := &ua.OpenSecureChannelRequest{
		RequestHeader: &ua.RequestHeader{
			AuthenticationToken: ua.NewTwoByteNodeID(0),
			Timestamp:           time.Now(),
			RequestHandle:       1,
		},
		ClientProtocolVersion: 0,
		RequestType:           requestType,
		SecurityMode:          s.cfg.SecurityMode,
		ClientNonce:           clientNonce,
		RequestedLifetime:     lifetime,
	}
	if err := s.handleOpenSecureChannelRequest(1, req); err != nil {
		return nil, errors.New("the server refused the OPN request: " + err.Error())
	}
	return decodeOpenResponse(t, clientTCP, verify)
}

// TestServerRenewIssuesNewSecurityToken_Part4_5622 pins the server half of
// the token renewal: OPC 10000-4 §5.6.2.2 - "RENEW: This value indicates the
// Client wants to renew an existing SecurityToken. The Server shall return
// a new SecurityToken" - together with OPC 10000-6 §6.7.2.3, whose
// ChannelSecurityToken.TokenID is "a unique identifier for the SecureChannel
// SecurityToken used to secure the Message". A RENEW therefore answers with
// a TokenId no other token of the channel carries, keeps the channel's own
// SecureChannelId, and leaves the previous token a distinct instance with its
// own keys, since the previous token is owed its grace window (OPC 10000-6
// §6.7.4).
func TestServerRenewIssuesNewSecurityToken_Part4_5622(t *testing.T) {
	cfg := &Config{
		SecurityPolicyURI: ua.SecurityPolicyURINone,
		SecurityMode:      ua.MessageSecurityModeNone,
	}
	s, clientTCP := newServerRenewTestChannel(t, cfg)

	open := func(requestType ua.SecurityTokenRequestType) *ua.OpenSecureChannelResponse {
		resp, err := openSecureChannel(t, s, clientTCP, nil, requestType, nil, renewTestLongLifetime)
		require.NoError(t, err, "the OPN exchange failed")
		return resp
	}

	resp0 := open(ua.SecurityTokenRequestTypeIssue)
	require.Equal(t, renewTestTokenID, resp0.SecurityToken.TokenID, "the ISSUE response carries the token id the channel was seeded with")
	require.Equal(t, renewTestChannelID, resp0.SecurityToken.ChannelID, "the ISSUE response carries the channel id the channel was seeded with")

	seen := map[uint32]bool{resp0.SecurityToken.TokenID: true}
	instances := []*channelInstance{}
	for i := 0; i < 2; i++ {
		resp := open(ua.SecurityTokenRequestTypeRenew)
		require.Equal(t, renewTestChannelID, resp.SecurityToken.ChannelID, "a renewed token keeps the channel's SecureChannelId (OPC 10000-4 §5.6.2.2)")
		require.False(t, seen[resp.SecurityToken.TokenID], "renewal %d reused TokenId %d; RENEW shall return a new SecurityToken with a TokenId no other token of the channel carries", i+1, resp.SecurityToken.TokenID)
		seen[resp.SecurityToken.TokenID] = true

		active, err := s.getActiveChannelInstance()
		require.NoError(t, err)
		for _, old := range instances {
			require.NotSame(t, old, active, "a renewed token is a new channel instance, so the previous token keeps its own keys for its grace window")
		}
		instances = append(instances, active)
	}

	// The renewed instances and the opening one all stay resolvable in
	// the channel's bucket until their own expiration drops them: a
	// message secured with any live token must find its keys.
	got := s.getInstancesBySecureChannelID(renewTestChannelID)
	require.Len(t, got, 3, "the channel's bucket holds one instance per live token")
	byPointer := map[*channelInstance]bool{}
	for _, inst := range got {
		require.False(t, byPointer[inst], "the same instance was added to the bucket twice")
		byPointer[inst] = true
	}
}

// TestServerRenewKeepsPreviousTokenForGraceWindow_Part6_674 pins the grace
// window OPC 10000-6 §6.7.4 gives the previous token: "the Server shall
// continue to accept Messages secured with the old SecurityToken until that
// SecurityToken expires", with the 25 % of the token lifetime the stack
// grants an expired token on top (OPC 10000-4 §5.6.2.1, the same window the
// client's scheduleExpiration keeps). It runs under Basic256Sha256 in mode
// Sign, where a message under the old token verifies only against the old
// instance's keys, so keeping those keys is what the row scores. It also
// scores the bucket staying bounded: once the old token's window is over,
// its instance is dropped and a message under it is rejected while the
// renewed token's messages still verify.
func TestServerRenewKeepsPreviousTokenForGraceWindow_Part6_674(t *testing.T) {
	const uri = ua.SecurityPolicyURIBasic256Sha256

	serverKey, serverCertDER, clientKey, clientCertDER := renewTestCertPair(t)

	cfg := &Config{
		SecurityPolicyURI: ua.SecurityPolicyURIBasic256Sha256,
		SecurityMode:      ua.MessageSecurityModeSign,
		Certificate:       serverCertDER,
		LocalKey:          serverKey,
		RemoteCertificate: clientCertDER,
	}
	s, clientTCP := newServerRenewTestChannel(t, cfg)

	serverPub := &serverKey.PublicKey
	clientAsym, err := uapolicy.Asymmetric(uri, clientKey, serverPub)
	require.NoError(t, err)
	// The client-side instance the OPN responses are decrypted with.
	clientVerify := &channelInstance{
		sc:   &SecureChannel{cfg: &Config{SecurityPolicyURI: uri, SecurityMode: ua.MessageSecurityModeSign}},
		algo: clientAsym,
	}

	clientCfg := &Config{SecurityPolicyURI: uri, SecurityMode: ua.MessageSecurityModeSign}
	symmetric := func(clientNonce, serverNonce []byte) *uapolicy.EncryptionAlgorithm {
		algo, err := uapolicy.Symmetric(uri, clientNonce, serverNonce)
		require.NoError(t, err)
		return algo
	}

	newNonce := func() []byte {
		nonce := make([]byte, clientAsym.NonceLength())
		_, err := io.ReadFull(rand.Reader, nonce)
		require.NoError(t, err)
		return nonce
	}

	// tokenMessage builds a MSG chunk secured with the given token's keys
	// and named with its TokenId, the way a client that holds that token
	// signs its messages (mode Sign: a signature, no encryption).
	tokenMessage := func(tokenID uint32, algo *uapolicy.EncryptionAlgorithm) []byte {
		m := &Message{
			MessageHeader: &MessageHeader{
				Header:                  NewHeader(MessageTypeMessage, ChunkTypeFinal, renewTestChannelID),
				SymmetricSecurityHeader: NewSymmetricSecurityHeader(tokenID),
				SequenceHeader:          NewSequenceHeader(2, 1),
			},
			TypeID:  ua.NewFourByteExpandedNodeID(0, id.GetEndpointsRequest_Encoding_DefaultBinary),
			Service: &ua.GetEndpointsRequest{RequestHeader: &ua.RequestHeader{AuthenticationToken: ua.NewTwoByteNodeID(0), Timestamp: time.Now(), RequestHandle: 1}},
		}
		chunks, err := m.EncodeChunks(64 * 1024)
		require.NoError(t, err)
		require.Len(t, chunks, 1)
		sender := &channelInstance{sc: &SecureChannel{cfg: clientCfg}, algo: algo}
		b, err := sender.signAndEncrypt(m, chunks[0])
		require.NoError(t, err)
		return b
	}

	// verifies feeds a chunk through the channel's own instance lookup,
	// the path every received MSG chunk takes.
	verifies := func(chunk []byte) bool {
		m := new(MessageChunk)
		_, err := m.Decode(chunk)
		require.NoError(t, err)
		_, err = s.verifyAndDecrypt(m, chunk, nil)
		return err == nil
	}

	// The first token is issued with a lifetime whose grace window -
	// the 25 % of the token lifetime an expired token is granted on
	// top (OPC 10000-4 §5.6.2.1) - closes within the test's bound.
	lifetime := time.Duration(renewTestShortLifetime) * time.Millisecond
	grace := lifetime / 4

	nonce0 := newNonce()
	resp0, err := openSecureChannel(t, s, clientTCP, clientVerify, ua.SecurityTokenRequestTypeIssue, nonce0, renewTestShortLifetime)
	require.NoError(t, err, "the ISSUE exchange failed")
	token0 := symmetric(nonce0, resp0.ServerNonce)

	// The window is anchored on the token's own CreatedAt (OPC 10000-6
	// §6.7.2.3), the instant the server stamped it - not on a time.Now()
	// taken around the exchange, which the exchange itself can outlast -
	// and the expiration timer the handler arms off the same instant
	// drops the token at CreatedAt + 125 % of its lifetime.
	createdAt := resp0.SecurityToken.CreatedAt

	nonce1 := newNonce()
	resp1, err := openSecureChannel(t, s, clientTCP, clientVerify, ua.SecurityTokenRequestTypeRenew, nonce1, renewTestLongLifetime)
	require.NoError(t, err, "the RENEW exchange failed")
	require.NotEqual(t, resp0.SecurityToken.TokenID, resp1.SecurityToken.TokenID, "the RENEW response carried a new TokenId (OPC 10000-4 §5.6.2.2)")
	token1 := symmetric(nonce1, resp1.ServerNonce)

	msg0 := tokenMessage(resp0.SecurityToken.TokenID, token0)
	msg1 := tokenMessage(resp1.SecurityToken.TokenID, token1)

	// While both tokens are live, a message under either verifies.
	require.True(t, verifies(msg0), "a message secured with the previous token was rejected while it was live")
	require.True(t, verifies(msg1), "a message secured with the renewed token was rejected")

	// Inside the old token's grace window - after its lifetime has
	// passed but within the 25 % granted on top - a message under it
	// still verifies, and so does one under the renewed token. The
	// check sits in the middle of the window: with a lifetime of 4 s
	// the window is 1000 ms wide, so the middle is clear of both edges
	// by 500 ms, past the token's lifetime and clear of the window's
	// end alike.
	time.Sleep(time.Until(createdAt.Add(lifetime + grace/2)))
	require.True(t, verifies(msg0), "a message secured with the previous token was rejected inside its grace window (OPC 10000-6 §6.7.4)")
	require.True(t, verifies(msg1), "a message secured with the renewed token was rejected")

	// Once the old token's grace window is over - checked at a point
	// well past its end, clear of the edges - its instance is dropped:
	// the bucket holds the renewed token only, and a message under the
	// old token no longer verifies.
	time.Sleep(time.Until(createdAt.Add(lifetime + grace + grace/2)))
	require.Eventually(t, func() bool {
		return len(s.getInstancesBySecureChannelID(renewTestChannelID)) == 1
	}, 5*time.Second, 20*time.Millisecond, "the previous token's instance was not dropped after its grace window, so the bucket grows without bound")

	require.False(t, verifies(msg0), "a message secured with a token past its grace window still verifies")
	require.True(t, verifies(msg1), "a message secured with the renewed token stopped verifying after the old token expired")
}

// TestClientRenewsTokenOnlyAfter75PercentOfLifetime_Part4_5521 pins the
// client half of the token renewal: OPC 10000-4 §5.6.2.1 - "Clients should
// request a new SecurityToken after 75 % of its lifetime has elapsed" -
// and the renewal timer must keep that instant whole, fraction included.
// A whole-second deadline rounds every lifetime below ~1.33 s down to zero,
// so the client renews at once; every renewed token comes back just as
// short-lived, so it renews again on the spot - a renewal storm. The test
// drives handleOpenSecureChannelResponse, the function the dispatcher
// reaches off the OPN response, on a client-kind channel over a real TCP
// pair, then watches the wire: nothing but a renewal makes the client send
// an OPN, so none may appear before 75 % of a ~1 s token's lifetime has
// passed, and the one that appears after it must be a RENEW.
func TestClientRenewsTokenOnlyAfter75PercentOfLifetime_Part4_5521(t *testing.T) {
	const (
		channelID = uint32(100)
		tokenID   = uint32(200)

		// renewTestClientLifetime is ~1 s: short enough to sit below the
		// ~1.33 s threshold a whole-second renewal deadline rounds down
		// to zero, long enough that its 75 % deadline keeps the wire
		// quiet through most of the token's lifetime.
		renewTestClientLifetime = 1000 * time.Millisecond
	)

	serverTCP, clientTCP := newTestTCPConnPair(t)
	t.Cleanup(func() { _ = serverTCP.Close() })
	t.Cleanup(func() { _ = clientTCP.Close() })

	uacpConn, err := uacp.NewConn(clientTCP, &uacp.Acknowledge{
		ReceiveBufSize: 64 * 1024,
		SendBufSize:    64 * 1024,
		MaxMessageSize: 2 * 1024 * 1024,
		MaxChunkCount:  512,
	})
	require.NoError(t, err)

	s, err := NewSecureChannel("opc.tcp://localhost", uacpConn, &Config{
		SecurityPolicyURI: ua.SecurityPolicyURINone,
		SecurityMode:      ua.MessageSecurityModeNone,
		// The requested lifetime sits above the revised one, so
		// handleOpenSecureChannelResponse does not clamp the revised
		// lifetime down, and the request timeout lets the renewal this
		// test leaves in flight give up soon after the run is over.
		Lifetime:       renewTestLongLifetime,
		RequestTimeout: 500 * time.Millisecond,
	}, make(chan error, 1))
	require.NoError(t, err)

	// Stop the renewal and expiration timers once the run is over.
	t.Cleanup(func() { close(s.closing) })

	// The token a server hands the client for an OPN with a ~1 s
	// lifetime: handleOpenSecureChannelResponse arms the renewal timer
	// off its revisedLifetime, and the timer can only be armed after
	// issuedAt, so no renewal may legitimately show up before issuedAt
	// + 75 % of the lifetime.
	issuedAt := time.Now()
	instance := newChannelInstance(s)
	s.openingInstance.Store(instance)
	issued := &ua.OpenSecureChannelResponse{
		ResponseHeader: &ua.ResponseHeader{
			Timestamp:          issuedAt,
			RequestHandle:      1,
			ServiceDiagnostics: &ua.DiagnosticInfo{},
			StringTable:        []string{},
			AdditionalHeader:   ua.NewExtensionObject(nil),
		},
		ServerProtocolVersion: 0,
		SecurityToken: &ua.ChannelSecurityToken{
			ChannelID:       channelID,
			TokenID:         tokenID,
			CreatedAt:       issuedAt,
			RevisedLifetime: uint32(renewTestClientLifetime / time.Millisecond),
		},
		ServerNonce: nil,
	}
	require.NoError(t, s.handleOpenSecureChannelResponse(issued, ua.SecurityTokenRequestTypeIssue, nil, instance), "handling the OPN response failed")
	// open() clears the OPN vehicle once the exchange completes; a
	// RENEW's open() refuses to run with it still set. The renewal
	// goroutine reads it under openingMu, so clear it under that lock.
	s.openingMu.Lock()
	s.openingInstance.Store(nil)
	s.openingMu.Unlock()

	// Nothing but a renewal makes the client write to the wire, so the
	// wire staying quiet this far into the token's lifetime - 60 % of
	// it, short of the 75 % deadline - scores the wait. The check sits
	// well short of the deadline so that a scheduling stall on a loaded
	// machine cannot let a correct renewal land inside the quiet
	// window. A whole-second deadline sends the RENEW here at once.
	require.NoError(t, serverTCP.SetReadDeadline(time.Now().Add(6*renewTestClientLifetime/10)))
	_, err = serverTCP.Read(make([]byte, 1))
	require.Error(t, err, "the client sent something before 75 % of the token's lifetime had passed (OPC 10000-4 §5.6.2.1)")
	var netErr net.Error
	require.ErrorAs(t, err, &netErr, "reading past the deadline must report a network error")
	require.True(t, netErr.Timeout(), "the wire went quiet for the wrong reason: %v", err)

	// Past the 75 % deadline the client asks for a new token: an OPN
	// RENEW arrives, and no earlier than the deadline.
	result := readChunksUntilFinal(serverTCP)
	require.NoError(t, result.err, "the client's RENEW did not arrive")
	require.Len(t, result.chunks, 1, "the RENEW came as more than one chunk")

	m := new(MessageChunk)
	_, err = m.Decode(result.chunks[0])
	require.NoError(t, err, "decode the RENEW's chunk headers")
	require.Equal(t, MessageTypeOpenSecureChannel, m.MessageType, "the client sent %s, want OPN", m.MessageType)

	seq := new(SequenceHeader)
	n, err := seq.Decode(m.Data)
	require.NoError(t, err, "decode the RENEW's sequence header")
	_, svc, err := ua.DecodeService(m.Data[n:])
	require.NoError(t, err, "decode the RENEW's service")
	req, ok := svc.(*ua.OpenSecureChannelRequest)
	require.True(t, ok, "the OPN decoded as %T, want an OpenSecureChannel request", svc)
	require.Equal(t, ua.SecurityTokenRequestTypeRenew, req.RequestType, "the client asked for %v, want a token RENEW (OPC 10000-4 §5.6.2.1)", req.RequestType)
	require.GreaterOrEqual(t, time.Since(issuedAt), 3*renewTestClientLifetime/4, "the client renewed before 75 % of the token's lifetime had passed (OPC 10000-4 §5.6.2.1)")
}

// renewTestCertPair mints the server's and the client's in-memory key and
// certificate pair for the Basic256Sha256 arm: a self-signed RSA-2048
// certificate each, nothing on disk, the same shape the conformance suite's
// server package mints with.
func renewTestCertPair(t *testing.T) (serverKey *rsa.PrivateKey, serverCert []byte, clientKey *rsa.PrivateKey, clientCert []byte) {
	t.Helper()

	mint := func() (*rsa.PrivateKey, []byte) {
		certPEM, keyPEM, err := uatest.GenerateCert("localhost", 2048, 24*time.Hour)
		require.NoError(t, err)

		keyBlock, _ := pem.Decode(keyPEM)
		key, err := x509.ParsePKCS1PrivateKey(keyBlock.Bytes)
		require.NoError(t, err)

		certBlock, _ := pem.Decode(certPEM)
		return key, certBlock.Bytes
	}

	serverKey, serverCert = mint()
	clientKey, clientCert = mint()
	return serverKey, serverCert, clientKey, clientCert
}
