// Copyright 2018-2026 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package uasc

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/stretchr/testify/require"
)

// A send whose context is already done must not draw a SequenceNumber and
// must not leave a response handler behind. OPC 10000-6 §6.7.2.4 counts a
// SequenceNumber per chunk sent.
func TestCancelledContextDoesNotConsumeSequenceNumber(t *testing.T) {
	const (
		startSeq = uint32(41)
		reqID    = uint32(7)
	)

	cases := []struct {
		name string
		ctx  func(t *testing.T) context.Context
		want error
	}{
		{
			name: "canceled",
			ctx: func(t *testing.T) context.Context {
				t.Helper()
				ctx, cancel := context.WithCancel(context.Background())
				t.Cleanup(cancel)
				cancel()
				return ctx
			},
			want: context.Canceled,
		},
		{
			name: "deadline exceeded",
			ctx: func(t *testing.T) context.Context {
				t.Helper()
				ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
				t.Cleanup(cancel)
				return ctx
			},
			want: context.DeadlineExceeded,
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			s, instance, peer := newSendTestChannel(t, startSeq)

			err := s.sendRequestWithTimeout(tt.ctx(t), &ua.ReadRequest{}, reqID, instance, nil, time.Second, func(ua.Response) error {
				return nil
			})
			require.ErrorIs(t, err, tt.want)

			if got := s.sendSequenceNumber; got != startSeq {
				t.Errorf("SequenceNumber = %d, want %d: a request that sends nothing must not draw one", got, startSeq)
			}
			if s.hasHandler(reqID) {
				t.Errorf("handler for request id %d was left registered", reqID)
			}

			// The next chunk on the wire is the successor of the number we
			// started from. A number taken and never sent shows up as a gap.
			_, err = s.sendAsyncWithTimeout(context.Background(), &ua.ReadRequest{}, reqID+1, instance, nil, false, time.Second)
			require.NoError(t, err)
			require.Equal(t, startSeq+1, readChunkSequenceNumber(t, peer))
		})
	}
}

// Encoding the body fails after newRequestMessage has drawn a
// SequenceNumber and before any chunk is written. The counter stays put,
// and the next chunk on the wire carries the next number.
func TestEncodeErrorDoesNotConsumeSequenceNumber(t *testing.T) {
	const (
		startSeq = uint32(41)
		reqID    = uint32(7)
	)

	s, instance, peer := newSendTestChannel(t, startSeq)

	_, err := s.sendAsyncWithTimeout(context.Background(), unencodableWriteRequest(), reqID, instance, nil, true, time.Second)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unsupported type: int")

	if got := s.sendSequenceNumber; got != startSeq {
		t.Errorf("SequenceNumber = %d, want %d: an encode error sends nothing and must not draw one", got, startSeq)
	}
	if s.hasHandler(reqID) {
		t.Errorf("handler for request id %d was left registered", reqID)
	}

	_, err = s.sendAsyncWithTimeout(context.Background(), &ua.ReadRequest{}, reqID+1, instance, nil, false, time.Second)
	require.NoError(t, err)
	require.Equal(t, startSeq+1, readChunkSequenceNumber(t, peer))
}

// An error after the response handler is registered has to remove it.
// The handler is only popped once the caller is waiting for the response,
// so a failed send must drop its own entry.
func TestSendErrorRemovesResponseHandler(t *testing.T) {
	const startSeq = uint32(1)
	s, instance, _ := newSendTestChannel(t, startSeq)
	require.NoError(t, s.c.Close())

	const reqID = uint32(9)
	_, err := s.sendAsyncWithTimeout(context.Background(), &ua.ReadRequest{}, reqID, instance, nil, true, time.Second)
	require.Error(t, err)
	require.False(t, s.hasHandler(reqID), "handler for request id %d was left registered", reqID)
	require.Equal(t, startSeq, s.sendSequenceNumber, "a write that sends no byte must not consume a SequenceNumber")
}

// plainInt is not an OPC UA built-in. Wrapped in an ExtensionObject it
// fails encoding with "unsupported type: int".
type plainInt struct {
	N int
}

func unencodableWriteRequest() *ua.WriteRequest {
	eo := &ua.ExtensionObject{
		TypeID:       ua.NewTwoByteExpandedNodeID(0),
		EncodingMask: ua.ExtensionObjectBinary,
		Value:        &plainInt{N: 1},
	}
	dv := &ua.DataValue{Value: ua.MustVariant(eo)}
	dv.UpdateMask()
	return &ua.WriteRequest{
		NodesToWrite: []*ua.WriteValue{{
			NodeID:      ua.NewNumericNodeID(0, 2253),
			AttributeID: ua.AttributeIDValue,
			Value:       dv,
		}},
	}
}

func newSendTestChannel(t *testing.T, seq uint32) (*SecureChannel, *channelInstance, *net.TCPConn) {
	t.Helper()

	serverTCP, clientTCP := newTestTCPConnPair(t)
	t.Cleanup(func() { _ = serverTCP.Close() })
	t.Cleanup(func() { _ = clientTCP.Close() })

	conn, err := uacp.NewConn(serverTCP, &uacp.Acknowledge{
		ReceiveBufSize: 64 * 1024,
		SendBufSize:    64 * 1024,
		MaxMessageSize: 2 * 1024 * 1024,
		MaxChunkCount:  64,
	})
	require.NoError(t, err)

	s := &SecureChannel{
		c: conn,
		cfg: &Config{
			SecurityPolicyURI: ua.SecurityPolicyURINone,
			SecurityMode:      ua.MessageSecurityModeNone,
			RequestTimeout:    time.Second,
		},
		handlers:           make(map[uint32]chan *MessageBody),
		instances:          make(map[uint32][]*channelInstance),
		sendSequenceNumber: seq,
	}
	instance := newChannelInstance(s)
	instance.state = channelActive
	instance.secureChannelID = 1
	instance.securityTokenID = 1
	instance.maxBodySize = 64 * 1024
	s.instances[1] = []*channelInstance{instance}
	s.activeInstance = instance
	return s, instance, clientTCP
}

func readChunkSequenceNumber(t *testing.T, conn net.Conn) uint32 {
	t.Helper()

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
	hdr := make([]byte, 8)
	_, err := io.ReadFull(conn, hdr)
	require.NoError(t, err)

	size := binary.LittleEndian.Uint32(hdr[4:8])
	require.GreaterOrEqual(t, size, uint32(24))
	rest := make([]byte, int(size)-8)
	_, err = io.ReadFull(conn, rest)
	require.NoError(t, err)

	// 4 bytes of secure channel id and 4 of token id precede the
	// SequenceNumber (OPC 10000-6 §6.7.2).
	return binary.LittleEndian.Uint32(rest[8:12])
}
