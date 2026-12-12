package uasc

import (
	"fmt"
	"testing"
	"time"

	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/stretchr/testify/require"
)

// TestRenewRefusesAChangedChannelID_Part4_562 verifies that a client
// renews the token of the SecureChannel it has, not whatever channel the
// answer names: OPC 10000-4 §5.6.2: "The RequestType is an enumeration
// with the following values: ISSUE_ Creates a new SecureChannel. RENEW_
// Creates a new SecurityToken for an existing SecureChannel." A renewal
// response therefore carries the open channel's id, and one that carries
// another id is refused with an error that wraps
// Bad_SecureChannelIdInvalid, the status for a SecureChannelId that is
// not the channel's. Accepted instead, such an answer would file the
// renewed instance under a bucket no arriving chunk is ever looked up
// in, and the channel would run on its old token until that token
// expired and every chunk after it failed the lookup, with no message
// pointing at the server.
func TestRenewRefusesAChangedChannelID_Part4_562(t *testing.T) {
	t.Run("renewal answered with the same channel id succeeds", func(t *testing.T) {
		s, peer := newRenewalTestChannel(t)

		answered := peer.answerRenewalAsync(t, 1, 3)
		require.NoError(t, s.renew(s.activeInstance), "a renewal answered with the channel's own id must succeed")
		require.NoError(t, <-answered, "the peer must have answered the renewal")

		require.Equal(t, uint32(1), s.activeInstance.secureChannelID, "the active instance keeps the channel's id")
		require.Equal(t, uint32(3), s.activeInstance.securityTokenID, "the active instance carries the renewed token id")
		require.Len(t, s.instances[1], 2, "the renewed instance joins the channel's bucket")
	})

	t.Run("renewal answered with another channel id is refused", func(t *testing.T) {
		s, peer := newRenewalTestChannel(t)

		answered := peer.answerRenewalAsync(t, 2, 3)
		err := s.renew(s.activeInstance)
		require.ErrorIs(t, err, ua.StatusBadSecureChannelIDInvalid, "a renewal that answers with another channel's id must be refused")
		require.Contains(t, err.Error(), "SecureChannelID=1", "the error must name the channel that was renewed")
		require.Contains(t, err.Error(), "ChannelID=2", "the error must name the id the answer carried")

		// The refused answer must leave the channel as it was: still on
		// the old token, with nothing filed under the id the answer named.
		require.Equal(t, uint32(2), s.activeInstance.securityTokenID, "the active instance keeps the old token")
		require.Len(t, s.instances[1], 1, "the channel's bucket keeps only the old instance")
		require.Empty(t, s.instances[2], "nothing is filed under the id the answer carried")
		require.NoError(t, <-answered, "the peer must have answered the renewal")
	})
}

// newRenewalTestChannel returns a client SecureChannel with one active
// token on channel 1, and a peer that answers the client's OpenSecureChannel
// requests. Each test builds a fresh channel, so the request ids and the
// sequence numbers start where the construction leaves them.
func newRenewalTestChannel(t *testing.T) (*SecureChannel, *renewalPeer) {
	t.Helper()

	serverTCP, clientTCP := newTestTCPConnPair(t)
	t.Cleanup(func() { _ = serverTCP.Close() })
	t.Cleanup(func() { _ = clientTCP.Close() })

	uacpConn, err := uacp.NewConn(serverTCP, &uacp.Acknowledge{
		ReceiveBufSize: 65535,
		SendBufSize:    65535,
		MaxMessageSize: 2 * 1024 * 1024,
		MaxChunkCount:  512,
	})
	require.NoError(t, err)

	s, err := newSecureChannel("opc.tcp://renewal-test", uacpConn, &Config{
		SecurityPolicyURI: ua.SecurityPolicyURINone,
		SecurityMode:      ua.MessageSecurityModeNone,
		RequestTimeout:    10 * time.Second,
		// an hour of life, so no timer-driven renewal or expiration runs
		// alongside the one the test drives itself
		Lifetime: 3600000,
	}, client, make(chan error, 1), 0, 0, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	instance := newChannelInstance(s)
	instance.state = channelActive
	instance.secureChannelID = 1
	instance.securityTokenID = 2
	s.instances[1] = []*channelInstance{instance}
	s.activeInstance = instance

	peerConn, err := uacp.NewConn(clientTCP, &uacp.Acknowledge{
		ReceiveBufSize: 65535,
		SendBufSize:    65535,
		MaxMessageSize: 2 * 1024 * 1024,
		MaxChunkCount:  512,
	})
	require.NoError(t, err)

	return s, &renewalPeer{conn: peerConn}
}

// renewalPeer plays the server's half of one renewal: it reads the
// client's OpenSecureChannel request and answers it with the token the
// test picked.
type renewalPeer struct {
	conn *uacp.Conn
}

// answerRenewalAsync starts a goroutine that reads one
// OpenSecureChannelRequest and answers it with an
// OpenSecureChannelResponse whose security token carries the given
// channel id and token id, under SecurityPolicy None. It returns the
// channel the answer's outcome arrives on, so the renewal the answer
// belongs to can run while the peer waits for it; the caller reads the
// outcome after the renewal returns.
func (p *renewalPeer) answerRenewalAsync(t *testing.T, channelID, tokenID uint32) <-chan error {
	t.Helper()

	answered := make(chan error, 1)
	go func() {
		answered <- p.answerRenewal(channelID, tokenID)
	}()
	return answered
}

// answerRenewal is the body of the exchange: it returns the reason the
// answer was not given, or nil when it was.
func (p *renewalPeer) answerRenewal(channelID, tokenID uint32) error {
	b, err := p.conn.Receive()
	if err != nil {
		return fmt.Errorf("the client's OpenSecureChannel request did not arrive: %w", err)
	}

	var req Message
	if _, err := req.Decode(b); err != nil {
		return fmt.Errorf("decode the client's OpenSecureChannel request: %w", err)
	}
	opn, ok := req.Service.(*ua.OpenSecureChannelRequest)
	if !ok {
		return fmt.Errorf("the client's OPN carried %T, not an OpenSecureChannelRequest", req.Service)
	}
	if got := opn.RequestType; got != ua.SecurityTokenRequestTypeRenew {
		return fmt.Errorf("the client asked to %v the token, not renew it", got)
	}

	resp := &ua.OpenSecureChannelResponse{
		ResponseHeader: &ua.ResponseHeader{
			Timestamp:          time.Now(),
			RequestHandle:      req.SequenceHeader.RequestID,
			ServiceDiagnostics: &ua.DiagnosticInfo{},
			StringTable:        []string{},
			AdditionalHeader:   ua.NewExtensionObject(nil),
			ServiceResult:      ua.StatusOK,
		},
		ServerProtocolVersion: 0,
		SecurityToken: &ua.ChannelSecurityToken{
			ChannelID:       channelID,
			TokenID:         tokenID,
			CreatedAt:       time.Now(),
			RevisedLifetime: 3600000,
		},
	}
	m := &Message{
		MessageHeader: &MessageHeader{
			Header:                   NewHeader(MessageTypeOpenSecureChannel, ChunkTypeFinal, channelID),
			AsymmetricSecurityHeader: NewAsymmetricSecurityHeader(ua.SecurityPolicyURINone, nil, nil),
			SequenceHeader:           NewSequenceHeader(1, req.SequenceHeader.RequestID),
		},
		TypeID:  ua.NewFourByteExpandedNodeID(0, id.OpenSecureChannelResponse_Encoding_DefaultBinary),
		Service: resp,
	}
	f, err := m.Encode()
	if err != nil {
		return fmt.Errorf("encode the OpenSecureChannelResponse: %w", err)
	}
	if _, err := p.conn.Write(f); err != nil {
		return fmt.Errorf("the answer did not reach the client: %w", err)
	}
	return nil
}
