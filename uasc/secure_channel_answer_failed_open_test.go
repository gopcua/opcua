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

// TestAnswerFailedOpenSendsNoErrorWhereNoneBelongs scores the
// failure of a server channel's open exchange that must end in the
// connection's close alone, without the transport's Error message:
// a peer's own Error message - readChunk passes it through, and
// answering an Error with a second Error reports nothing (OPC 10000-6
// §7.1.2.5).
// The refusal it guards is the other subtest's: a request the channel
// cannot process still gets the Error message the §7.1.2.5 exchange
// exists for.
func TestAnswerFailedOpenSendsNoErrorWhereNoneBelongs(t *testing.T) {
	t.Run("a peer's Error message is closed, not answered", func(t *testing.T) {
		serverTCP, clientTCP := newTestTCPConnPair(t)
		defer serverTCP.Close()
		defer clientTCP.Close()

		peer, err := uacp.NewConn(serverTCP, answerFailedOpenTestAck)
		require.NoError(t, err, "create peer uacp conn")

		conn, err := uacp.NewConn(clientTCP, answerFailedOpenTestAck)
		require.NoError(t, err, "create uacp conn")

		s, err := NewServerSecureChannel("opc.tcp://localhost", conn, &Config{
			SecurityPolicyURI: ua.SecurityPolicyURINone,
			SecurityMode:      ua.MessageSecurityModeNone,
		}, make(chan error, 1), 1, 1, 1)
		require.NoError(t, err, "create server secure channel")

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
		require.NoError(t, rerr, "read the server's answer")
		require.Empty(t, b,
			"the peer's Error message was answered with %q bytes, not the connection's close", b)
	})

	t.Run("a request the channel cannot process is still answered with the Error message", func(t *testing.T) {
		serverTCP, clientTCP := newTestTCPConnPair(t)
		defer serverTCP.Close()
		defer clientTCP.Close()

		conn, err := uacp.NewConn(clientTCP, answerFailedOpenTestAck)
		require.NoError(t, err, "create uacp conn")

		s, err := NewServerSecureChannel("opc.tcp://localhost", conn, &Config{
			SecurityPolicyURI: ua.SecurityPolicyURINone,
			SecurityMode:      ua.MessageSecurityModeNone,
		}, make(chan error, 1), 1, 1, 1)
		require.NoError(t, err, "create server secure channel")

		// "MSGF" with a MessageSize of 8: the chunk ends right after
		// the uacp header, before the secure conversation header is
		// complete, and readChunk refuses it with StatusBadDecodingError
		// (see secure_channel_read_chunk_test.go).
		chunk := make([]byte, 8)
		chunk[0], chunk[1], chunk[2], chunk[3] = 'M', 'S', 'G', 'F'
		binary.LittleEndian.PutUint32(chunk[4:], uint32(len(chunk)))
		_, err = serverTCP.Write(chunk)
		require.NoError(t, err, "write malformed chunk")

		msg := s.Receive(context.Background())
		require.ErrorIs(t, msg.Err, ua.StatusBadDecodingError,
			"the malformed chunk must be refused, not accepted")

		// The refusal is answered the way the transport offers: an
		// Error message carrying the refusal's own Bad status, then
		// the connection's close.
		require.NoError(t, serverTCP.SetReadDeadline(time.Now().Add(5*time.Second)))
		b, rerr := io.ReadAll(serverTCP)
		require.NoError(t, rerr, "read the server's answer")
		require.GreaterOrEqual(t, len(b), 12,
			"the refused OpenSecureChannel got no Error message, only %q bytes", b)
		require.Equal(t, "ERRF", string(b[:4]),
			"the server's answer was %q, not the transport's Error message", b[:4])
		size := binary.LittleEndian.Uint32(b[4:8])
		errf := new(uacp.Error)
		_, err = errf.Decode(b[8:size])
		require.NoError(t, err, "decode the server's Error message")
		require.Equal(t, ua.StatusBadDecodingError, ua.StatusCode(errf.ErrorCode),
			"the Error message carried %s, not the refusal's own status", errf)
	})
}

// TestAnswerFailedOpenAnswersAnOPNWhoseBodyDoesNotDecode scores the
// refusal that slips past readChunk: an OPN chunk whose headers are all
// valid - the transport has nothing to refuse it for - but whose service
// body is truncated and fails ua.DecodeService. Before the fix Receive
// dropped it with nothing sent and the connection left open, and the
// client hung as if it had never been refused at all, where the malformed
// chunk of the other test's subtest at least failed in readChunk and got
// its answer there.
func TestAnswerFailedOpenAnswersAnOPNWhoseBodyDoesNotDecode(t *testing.T) {
	serverTCP, clientTCP := newTestTCPConnPair(t)
	defer serverTCP.Close()
	defer clientTCP.Close()

	conn, err := uacp.NewConn(clientTCP, answerFailedOpenTestAck)
	require.NoError(t, err, "create uacp conn")

	s, err := NewServerSecureChannel("opc.tcp://localhost", conn, &Config{
		SecurityPolicyURI: ua.SecurityPolicyURINone,
		SecurityMode:      ua.MessageSecurityModeNone,
	}, make(chan error, 1), 1, 1, 1)
	require.NoError(t, err, "create server secure channel")

	// One final OPN chunk under SecurityPolicy None, with the service
	// body's tail cut off: every header stays intact, so readChunk has
	// nothing to refuse it for, and the MessageSize is rewritten to the
	// truncated length, or the peer waits for the bytes the cut removed.
	// ua.DecodeService then fails on the truncated body.
	req := &ua.OpenSecureChannelRequest{
		RequestHeader: &ua.RequestHeader{
			Timestamp:        time.Now(),
			RequestHandle:    1,
			AdditionalHeader: ua.NewExtensionObject(nil),
		},
		ClientProtocolVersion: 0,
		RequestType:           ua.SecurityTokenRequestTypeIssue,
		SecurityMode:          ua.MessageSecurityModeNone,
		RequestedLifetime:     3600000,
	}
	m := &Message{
		MessageHeader: &MessageHeader{
			Header:                   NewHeader(MessageTypeOpenSecureChannel, ChunkTypeFinal, 0),
			AsymmetricSecurityHeader: NewAsymmetricSecurityHeader(ua.SecurityPolicyURINone, nil, nil),
			SequenceHeader:           NewSequenceHeader(1, 1),
		},
		TypeID:  ua.NewFourByteExpandedNodeID(0, ua.ServiceTypeID(req)),
		Service: req,
	}
	chunk, err := m.Encode()
	require.NoError(t, err, "encode the OPN chunk")
	chunk = chunk[:len(chunk)-12]
	binary.LittleEndian.PutUint32(chunk[4:8], uint32(len(chunk)))
	_, err = serverTCP.Write(chunk)
	require.NoError(t, err, "write the truncated OPN chunk")

	msg := s.Receive(context.Background())
	require.Error(t, msg.Err,
		"an OPN whose body does not decode must be refused, not accepted")

	// The refusal is answered the way the transport offers: an Error
	// message carrying a Bad status, then the connection's close. The
	// read deadline fails the test if neither arrived.
	require.NoError(t, serverTCP.SetReadDeadline(time.Now().Add(5*time.Second)))
	b, rerr := io.ReadAll(serverTCP)
	require.NoError(t, rerr, "read the server's answer")
	require.GreaterOrEqual(t, len(b), 12,
		"the refused OpenSecureChannel got no Error message, only %q bytes", b)
	require.Equal(t, "ERRF", string(b[:4]),
		"the server's answer was %q, not the transport's Error message", b[:4])
	size := binary.LittleEndian.Uint32(b[4:8])
	errf := new(uacp.Error)
	_, err = errf.Decode(b[8:size])
	require.NoError(t, err, "decode the server's Error message")
	require.NotEqual(t, ua.StatusOK, ua.StatusCode(errf.ErrorCode),
		"the Error message carried %s, not a Bad status", errf)
}
