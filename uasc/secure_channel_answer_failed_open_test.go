package uasc

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/stretchr/testify/require"
)

// answerFailedOpenTestAck is the acknowledge both halves of a test pair
// agree on: buffer sizes large enough for an Error message and for the
// malformed chunk of the refusal subtest.
var answerFailedOpenTestAck = &uacp.Acknowledge{
	ReceiveBufSize: 0xffff,
	SendBufSize:    0xffff,
	MaxMessageSize: 2 * 1024 * 1024,
	MaxChunkCount:  512,
}

// TestAnswerFailedOpenSendsNoErrorWhereNoneBelongs scores the two
// failures of a server channel's open exchange that must end in the
// connection's close alone, without the transport's Error message:
// a peer's own Error message - readChunk passes it through, and
// answering an Error with a second Error reports nothing (OPC 10000-6
// §7.1.2.5) - and a failure after a Good OpenSecureChannelResponse has
// already gone out, which has no unanswered request left to report.
// The refusal it guards is the other subtest's: a request the channel
// cannot process still gets the Error message the §7.1.2.5 exchange
// exists for.
func TestAnswerFailedOpenSendsNoErrorWhereNoneBelongs(t *testing.T) {
	t.Run("a peer's Error message is closed, not answered", func(t *testing.T) {
		serverTCP, clientTCP := newTestTCPConnPair(t)
		defer serverTCP.Close()
		defer clientTCP.Close()

		peer, err := uacp.NewConn(serverTCP, answerFailedOpenTestAck)
		require.NoError(t, err, "error: create peer uacp conn")

		conn, err := uacp.NewConn(clientTCP, answerFailedOpenTestAck)
		require.NoError(t, err, "error: create uacp conn")

		s, err := NewServerSecureChannel("opc.tcp://localhost", conn, &Config{
			SecurityPolicyURI: ua.SecurityPolicyURINone,
			SecurityMode:      ua.MessageSecurityModeNone,
		}, make(chan error, 1), 1, 1, 1)
		require.NoError(t, err, "error: create server secure channel")

		peer.SendError(ua.StatusBadTimeout)

		msg := s.Receive(context.Background())
		var errf *uacp.Error
		require.True(t, errors.As(msg.Err, &errf),
			"the peer's Error message must flow to the caller, got %v", msg.Err)

		// The server closes without a byte of its own: an Error
		// message must not be answered with a second Error message.
		// The read deadline fails the test if nothing closed.
		require.NoError(t, serverTCP.SetReadDeadline(time.Now().Add(5*time.Second)))
		b, rerr := io.ReadAll(serverTCP)
		require.NoError(t, rerr, "error: read the server's answer")
		require.Empty(t, b,
			"the peer's Error message was answered with %q bytes, not the connection's close", b)
	})

	t.Run("a failure after a Good OpenSecureChannelResponse is closed, not answered", func(t *testing.T) {
		serverTCP, clientTCP := newTestTCPConnPair(t)
		defer serverTCP.Close()
		defer clientTCP.Close()

		conn, err := uacp.NewConn(clientTCP, answerFailedOpenTestAck)
		require.NoError(t, err, "error: create uacp conn")

		s, err := NewServerSecureChannel("opc.tcp://localhost", conn, &Config{
			SecurityPolicyURI: ua.SecurityPolicyURINone,
			SecurityMode:      ua.MessageSecurityModeNone,
		}, make(chan error, 1), 1, 1, 1)
		require.NoError(t, err, "error: create server secure channel")

		// The Good answer has already gone out, so the later failure
		// has nothing left to answer: no Error message, just the close.
		s.answerFailedOpen(ua.StatusBadTCPInternalError, true)

		require.NoError(t, serverTCP.SetReadDeadline(time.Now().Add(5*time.Second)))
		b, rerr := io.ReadAll(serverTCP)
		require.NoError(t, rerr, "error: read the server's answer")
		require.Empty(t, b,
			"a failure after a Good OpenSecureChannelResponse was answered with %q bytes, not the connection's close", b)
	})

	t.Run("a refused OpenSecureChannel is still answered with the Error message", func(t *testing.T) {
		serverTCP, clientTCP := newTestTCPConnPair(t)
		defer serverTCP.Close()
		defer clientTCP.Close()

		conn, err := uacp.NewConn(clientTCP, answerFailedOpenTestAck)
		require.NoError(t, err, "error: create uacp conn")

		s, err := NewServerSecureChannel("opc.tcp://localhost", conn, &Config{
			SecurityPolicyURI: ua.SecurityPolicyURINone,
			SecurityMode:      ua.MessageSecurityModeNone,
		}, make(chan error, 1), 1, 1, 1)
		require.NoError(t, err, "error: create server secure channel")

		// "MSGF" with a MessageSize of 8: the chunk ends right after
		// the uacp header, before the secure conversation header is
		// complete, and readChunk refuses it with StatusBadDecodingError
		// (see secure_channel_read_chunk_test.go).
		chunk := make([]byte, 8)
		chunk[0], chunk[1], chunk[2], chunk[3] = 'M', 'S', 'G', 'F'
		binary.LittleEndian.PutUint32(chunk[4:], uint32(len(chunk)))
		_, err = serverTCP.Write(chunk)
		require.NoError(t, err, "error: write malformed chunk")

		msg := s.Receive(context.Background())
		require.ErrorIs(t, msg.Err, ua.StatusBadDecodingError,
			"the malformed chunk must be refused, not accepted")

		// The refusal is answered the way the transport offers: an
		// Error message carrying the refusal's own Bad status, then
		// the connection's close.
		require.NoError(t, serverTCP.SetReadDeadline(time.Now().Add(5*time.Second)))
		b, rerr := io.ReadAll(serverTCP)
		require.NoError(t, rerr, "error: read the server's answer")
		require.GreaterOrEqual(t, len(b), 12,
			"the refused OpenSecureChannel got no Error message, only %q bytes", b)
		require.Equal(t, "ERRF", string(b[:4]),
			"the server's answer was %q, not the transport's Error message", b[:4])
		size := binary.LittleEndian.Uint32(b[4:8])
		errf := new(uacp.Error)
		_, err = errf.Decode(b[8:size])
		require.NoError(t, err, "error: decode the server's Error message")
		require.Equal(t, ua.StatusBadDecodingError, ua.StatusCode(errf.ErrorCode),
			"the Error message carried %s, not the refusal's own status", errf)
	})
}
