// Copyright 2018-2020 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package uasc

import (
	"net"
	"testing"
	"time"

	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/stretchr/testify/require"
)

// newServerLifetimeTestChannel builds a server-kind SecureChannel over a
// real TCP pair, the same shape as newServerRenewTestChannel, with one
// difference in the teardown: the cleanup closes the channel through
// Close() rather than through close(s.closing). A channel whose own
// expiration closes it cannot be closed again through the raw closing
// channel without a double-close panic, and Close() is idempotent.
func newServerLifetimeTestChannel(t *testing.T, cfg *Config) (*SecureChannel, *net.TCPConn) {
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

	t.Cleanup(func() { _ = s.Close() })

	return s, clientTCP
}

// lifetimeTestTokenChunk builds a plaintext MSG chunk named with the given
// token id, the way a client that holds that token addresses its messages
// under SecurityPolicy None.
func lifetimeTestTokenChunk(t *testing.T, tokenID uint32) []byte {
	t.Helper()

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
	return chunks[0]
}

// TestServerRevisesTooShortRequestedLifetime_Part4_5622 pins the server's
// duty to revise RequestedLifetime (OPC 10000-4 §5.6.2.2) instead of
// echoing it: the token handed back lives as long as its RevisedLifetime
// says, so a request of 0 ms echoed verbatim expires the token the moment
// it is issued and leaves the channel refusing every message under it -
// "unable to find instance" on every later chunk. The server answers with
// the shortest lifetime it serves, and a channel that asked for it keeps
// working: a message under the token still resolves its instance a
// moment after the token was issued.
func TestServerRevisesTooShortRequestedLifetime_Part4_5622(t *testing.T) {
	cfg := &Config{
		SecurityPolicyURI: ua.SecurityPolicyURINone,
		SecurityMode:      ua.MessageSecurityModeNone,
	}
	s, clientTCP := newServerLifetimeTestChannel(t, cfg)

	resp0, err := openSecureChannel(t, s, clientTCP, nil, ua.SecurityTokenRequestTypeIssue, nil, 0)
	require.NoError(t, err, "the ISSUE exchange failed")
	require.Equal(t, minSecurityTokenLifetimeMs, resp0.SecurityToken.RevisedLifetime,
		"a RequestedLifetime of 0 ms was not revised up to the shortest lifetime the server serves (OPC 10000-4 §5.6.2.2)")

	resp1, err := openSecureChannel(t, s, clientTCP, nil, ua.SecurityTokenRequestTypeRenew, nil, 0)
	require.NoError(t, err, "the RENEW exchange failed")
	require.Equal(t, minSecurityTokenLifetimeMs, resp1.SecurityToken.RevisedLifetime,
		"a RENEW's RequestedLifetime of 0 ms was not revised up to the shortest lifetime the server serves (OPC 10000-4 §5.6.2.2)")

	// The token is issued at the minimum the server serves, so it lives
	// long past the moment this check runs at: a message under it must
	// still resolve its instance, where the echoed 0 ms token was already
	// expired and dropped. The same hold is scored for both tokens: the
	// issued one and the renewed one.
	time.Sleep(150 * time.Millisecond)
	for _, token := range []uint32{resp0.SecurityToken.TokenID, resp1.SecurityToken.TokenID} {
		chunk := lifetimeTestTokenChunk(t, token)
		m := new(MessageChunk)
		_, err = m.Decode(chunk)
		require.NoError(t, err)
		_, err = s.verifyAndDecrypt(m, chunk, nil)
		require.NoError(t, err, "a message secured with the token was rejected a moment after it was issued")
	}
}

// TestServerClosesChannelWhenActiveTokenExpires_Part4_5521 pins what the
// server owes when a token expires without being renewed (OPC 10000-4
// §5.5.2.1): the Server shall close the SecureChannel, which §5.5.5 has it
// do by sending a CloseSecureChannel message - not keep the channel open
// answering requests with the expired token while refusing the messages
// secured with it. The token here is issued at the shortest lifetime the
// server serves and is never renewed, so it is the last token the channel
// has when it expires: its expiration must close the channel.
func TestServerClosesChannelWhenActiveTokenExpires_Part4_5521(t *testing.T) {
	cfg := &Config{
		SecurityPolicyURI: ua.SecurityPolicyURINone,
		SecurityMode:      ua.MessageSecurityModeNone,
		// The close path writes its CloseSecureChannel request under
		// this deadline; the default server config leaves it at zero,
		// and a zero write deadline refuses the write outright.
		RequestTimeout: 2 * time.Second,
	}
	s, clientTCP := newServerLifetimeTestChannel(t, cfg)

	resp, err := openSecureChannel(t, s, clientTCP, nil, ua.SecurityTokenRequestTypeIssue, nil, minSecurityTokenLifetimeMs)
	require.NoError(t, err, "the ISSUE exchange failed")
	require.Equal(t, minSecurityTokenLifetimeMs, resp.SecurityToken.RevisedLifetime,
		"the lifetime was revised although it sits in the range the server serves")

	// The token's lifetime plus its grace window (25 % of the lifetime,
	// OPC 10000-4 §5.6.2.1) is the latest the server accepts it, anchored
	// on the token's own CreatedAt (OPC 10000-6 §6.7.2.3).
	createdAt := resp.SecurityToken.CreatedAt
	lifetime := time.Duration(minSecurityTokenLifetimeMs) * time.Millisecond
	time.Sleep(time.Until(createdAt.Add(lifetime * 5 / 4)))

	// Past that the channel is closed (OPC 10000-4 §5.5.2.1): the server
	// tore it down rather than keeping an active token it no longer
	// accepts messages for.
	require.Eventually(t, func() bool {
		select {
		case <-s.closing:
			return true
		default:
			return false
		}
	}, 5*time.Second, 20*time.Millisecond, "the channel was not closed after its active token expired unrenewed (OPC 10000-4 §5.5.2.1)")

	// The close is the spec's §5.5.5 one: a CloseSecureChannel message,
	// named with the channel and the last token it had, reaches the wire.
	result := readChunksUntilFinal(clientTCP)
	require.NoError(t, result.err, "no CloseSecureChannel message arrived after the active token expired (OPC 10000-4 §5.5.5)")
	require.Len(t, result.chunks, 1, "the CloseSecureChannel message came as more than one chunk")

	m := new(MessageChunk)
	_, err = m.Decode(result.chunks[0])
	require.NoError(t, err)
	require.Equal(t, MessageTypeCloseSecureChannel, m.MessageType, "the server sent %s, want CLO", m.MessageType)
	require.Equal(t, renewTestChannelID, m.SecureChannelID, "the CLO named a channel other than the one whose token expired")
	require.Equal(t, resp.SecurityToken.TokenID, m.SymmetricSecurityHeader.TokenID, "the CLO was secured with a token other than the channel's last one")

	// The expired instance is gone from the channel's bucket, so no
	// message under it is accepted anymore.
	require.Empty(t, s.getInstancesBySecureChannelID(renewTestChannelID), "the expired token's instance stayed in the channel's bucket")
}
