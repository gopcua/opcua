package uasc

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/stretchr/testify/require"
)

// bigReadRequest returns a request whose encoding spans several chunks of
// the 65535 byte buffers newPartialChunkChannel negotiates.
func bigReadRequest() *ua.ReadRequest {
	req := &ua.ReadRequest{}
	for i := 0; i < 8000; i++ {
		req.NodesToRead = append(req.NodesToRead, &ua.ReadValueID{
			NodeID:      ua.NewNumericNodeID(2, uint32(i)),
			AttributeID: ua.AttributeIDValue,
		})
	}
	return req
}

// assertNothingSent checks that the peer of the channel received no byte.
func assertNothingSent(t *testing.T, peer *partialChunkPeer) {
	t.Helper()
	c, ok := peer.conn.(net.Conn)
	require.True(t, ok)
	require.NoError(t, c.SetReadDeadline(time.Now().Add(100*time.Millisecond)))
	n, err := c.Read(make([]byte, 1))
	require.Zero(t, n, "an oversized request must not reach the wire")
	require.Error(t, err)
}

// OPC 10000-6 §7.1.2.4: a request above the MaxMessageSize or MaxChunkCount
// the server announced is not sent, the client reports Bad_RequestTooLarge.
func TestSendRequestAboveServerLimitsIsRejected_Part6_7124(t *testing.T) {
	tests := []struct {
		name string
		ack  uacp.Acknowledge
	}{
		{"MaxMessageSize", uacp.Acknowledge{ReceiveBufSize: 65535, SendBufSize: 65535, MaxMessageSize: 100000, MaxChunkCount: 512}},
		{"MaxChunkCount", uacp.Acknowledge{ReceiveBufSize: 65535, SendBufSize: 65535, MaxMessageSize: 4 * 1024 * 1024, MaxChunkCount: 2}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ack := tt.ack
			s, peer := newPartialChunkChannel(t, client, &ack)
			defer peer.Close()
			s.activeInstance.maxBodySize = 65535 - msgChunkPrefixLen

			seq := s.sendSequenceNumber
			_, err := s.sendAsyncWithTimeout(context.Background(), bigReadRequest(), 1, s.activeInstance, nil, false, time.Second)
			require.Equal(t, ua.StatusBadRequestTooLarge, err)
			require.Equal(t, seq, s.sendSequenceNumber, "a refused request must not use a SequenceNumber")
			assertNothingSent(t, peer)
		})
	}
}

// A request within the limits is still sent.
func TestSendRequestWithinServerLimits(t *testing.T) {
	s, peer := newPartialChunkChannel(t, client, &uacp.Acknowledge{
		ReceiveBufSize: 65535, SendBufSize: 65535, MaxMessageSize: 4 * 1024 * 1024, MaxChunkCount: 512,
	})
	defer peer.Close()
	s.activeInstance.maxBodySize = 65535 - msgChunkPrefixLen

	_, err := s.sendAsyncWithTimeout(context.Background(), bigReadRequest(), 1, s.activeInstance, nil, false, time.Second)
	require.NoError(t, err)
}
