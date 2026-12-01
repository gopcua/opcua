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
	// - 25 % on top of it, 500 ms here (OPC 10000-4 §5.5.2.1) - is wide
	// enough to assert a message under the expired token inside it,
	// while the token's instance is still dropped within the test's
	// bound once the window closes.
	renewTestShortLifetime = uint32(2000)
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
// grants an expired token on top (OPC 10000-4 §5.5.2.1, the same window the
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
	// top (OPC 10000-4 §5.5.2.1) - closes within the test's bound.
	lifetime := time.Duration(renewTestShortLifetime) * time.Millisecond
	grace := lifetime / 4

	issuedAt := time.Now()
	nonce0 := newNonce()
	resp0, err := openSecureChannel(t, s, clientTCP, clientVerify, ua.SecurityTokenRequestTypeIssue, nonce0, renewTestShortLifetime)
	require.NoError(t, err, "the ISSUE exchange failed")
	token0 := symmetric(nonce0, resp0.ServerNonce)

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
	// check sits in the middle of the window: past the token's
	// lifetime, clear of the window's end.
	time.Sleep(time.Until(issuedAt.Add(lifetime + grace/2)))
	require.True(t, verifies(msg0), "a message secured with the previous token was rejected inside its grace window (OPC 10000-6 §6.7.4)")
	require.True(t, verifies(msg1), "a message secured with the renewed token was rejected")

	// Once the old token's grace window is over, its instance is
	// dropped: the bucket holds the renewed token only, and a message
	// under the old token no longer verifies.
	require.Eventually(t, func() bool {
		return len(s.getInstancesBySecureChannelID(renewTestChannelID)) == 1
	}, 5*time.Second, 20*time.Millisecond, "the previous token's instance was not dropped after its grace window, so the bucket grows without bound")

	require.False(t, verifies(msg0), "a message secured with a token past its grace window still verifies")
	require.True(t, verifies(msg1), "a message secured with the renewed token stopped verifying after the old token expired")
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
