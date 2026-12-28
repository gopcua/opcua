package uacp

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gopcua/opcua/internal/synblackhole"
	"github.com/gopcua/opcua/ua"
)

// Tests for the ReverseHello half of the server-side handshake
// (Conn.srvhandshake, case RHEF), written for the fix-time suite of
// GHSA-25vq-fgwr-4pmh (Linear ENG-9131, gopcua v0.9.6). The fix that suite is
// written against bounds the ReverseHello's reverse dial by the deadline the
// handshake was given; the two tests here are the controls that hold on both
// sides of that fix, and the test that scores the bound itself lives in
// handshake_reversehello_dial_linux_test.go, on the SYN-blackhole fixture
// the two packages share in internal/synblackhole:
//   - an invalid ReverseHello is refused with its transport Error message, and
//     the ServerURI it carries is never dialed. gopcua passes it, measured by
//     these tests, which is why they carry no knownBug constant.
//   - a ReverseHello whose ServerURI the kernel refuses at once (a loopback
//     port with nothing listening) fails the handshake at once, not at the
//     deadline. gopcua passes it, measured by this test; measured, the refused
//     loopback dial fails the handshake in well under a millisecond.
//
// What these tests deliberately do not assert: anything about a reverse dial
// that succeeds. gopcua's handling of ReverseHello is scheduled to change
// again after v0.9.6, to refusing the message outright, and these tests pin
// only what stays true across that change.
//
// The Error codes asserted for the invalid frames are the ones srvhandshake's
// own checks produce today - Bad_TCPInternalError for a body that does not
// decode, Bad_TCPEndpointURLInvalid for an EndpointURL that is not the
// listener's; OPC 10000-6 §7.1.2.5 says the Error message carries them,
// the code meanings are OPC 10000-6 §7.1.5 Table 79, and the canonical
// spellings there
// are Bad_TcpInternalError and Bad_TcpEndpointUrlInvalid - the repo's
// TCP-uppercase spellings are local. A change that refuses ReverseHello
// outright supersedes these codes: open62541 refuses an inbound ReverseHello
// with Bad_TcpMessageTypeInvalid (ua_transport_tcp.c processSecureChannelMessage
// default arm) - the target code when the outright refusal lands - and these
// tests rebase together with it.

// countingListener listens on loopback and counts the connections it receives,
// standing in for the host a ReverseHello points the server at. The tests that
// use it require the count to stay zero: the frames they send are invalid, so
// the server must not dial anywhere to answer them.
func countingListener(t *testing.T) (addr string, accepts func() int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	var count atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			count.Add(1)
			_ = c.Close()
		}
	}()
	return ln.Addr().String(), func() int { return int(count.Load()) }
}

// An invalid ReverseHello - a body that does not decode, an empty EndpointURL,
// an EndpointURL that is not the listener's - must be refused with its Error
// message (OPC 10000-6 §7.1.2.5: Bad_TCPInternalError for a message the
// receiver cannot process, Bad_TCPEndpointURLInvalid for an EndpointURL it
// does not recognize; the code meanings are OPC 10000-6 §7.1.5 Table 79,
// whose canonical spellings are Bad_TcpInternalError and Bad_TcpEndpointUrlInvalid
// - the repo's TCP-uppercase spellings are local) and must not send the
// server dialing the ServerURI the frame carries.
func TestListener_HandshakeRefusesAnInvalidReverseHelloWithoutDialing(t *testing.T) {
	cases := []struct {
		name     string
		frame    func(t *testing.T, serverURI string) []byte
		wantCode uint32
	}{
		{
			name: "body is not a ReverseHello: truncated ServerURI string",
			frame: func(t *testing.T, _ string) []byte {
				// a UA String that declares 0x20 bytes and carries one
				body := []byte{0x20, 0x00, 0x00, 0x00, 'a'}
				h := Header{MessageType: MessageTypeReverseHello, ChunkType: ChunkTypeFinal, MessageSize: uint32(hdrlen + len(body))}
				hb, err := h.Encode()
				require.NoError(t, err)
				return append(hb, body...)
			},
			wantCode: uint32(ua.StatusBadTCPInternalError),
		},
		{
			name:     "empty EndpointURL",
			frame:    func(t *testing.T, serverURI string) []byte { return synblackhole.ReverseHelloFrame(t, serverURI, "") },
			wantCode: uint32(ua.StatusBadTCPEndpointURLInvalid),
		},
		{
			name: "EndpointURL that is not the listener's",
			frame: func(t *testing.T, serverURI string) []byte {
				return synblackhole.ReverseHelloFrame(t, serverURI, "opc.tcp://127.0.0.1:1/other")
			},
			wantCode: uint32(ua.StatusBadTCPEndpointURLInvalid),
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			l, err := Listen(ctx, "opc.tcp://127.0.0.1:0", nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = l.Close() })

			// the host the frame points the server at: nothing may dial it
			serverURI, accepts := countingListener(t)

			raw, err := net.Dial("tcp", l.Addr().String())
			require.NoError(t, err)
			t.Cleanup(func() { _ = raw.Close() })
			_, err = raw.Write(tt.frame(t, serverURI))
			require.NoError(t, err)

			tc, err := l.AcceptTCP()
			require.NoError(t, err)

			hsDone := make(chan error, 1)
			go func() {
				_, err := l.Handshake(tc, 2*time.Second)
				hsDone <- err
			}()

			// the refusal comes back as an Error message
			require.NoError(t, raw.SetReadDeadline(time.Now().Add(5*time.Second)))
			b, err := readUACPRaw(raw)
			require.NoError(t, err, "an invalid ReverseHello must be answered with an Error message")
			require.Equal(t, MessageTypeError+string(ChunkTypeFinal), string(b[:4]), "the answer must be a final Error message")
			errf := new(Error)
			_, err = errf.Decode(b[hdrlen:])
			require.NoError(t, err)
			require.Equal(t, tt.wantCode, errf.ErrorCode, "the Error message must carry the status OPC 10000-6 §7.1.2.5 sets for this invalid ReverseHello (meanings per OPC 10000-6 §7.1.5 Table 79)")

			// and the handshake ends in that failure
			select {
			case err := <-hsDone:
				require.Error(t, err, "an invalid ReverseHello must fail the handshake")
			case <-time.After(5 * time.Second):
				t.Fatal("the handshake did not return after refusing the ReverseHello")
			}

			// nothing was dialed: poll the counter through a settle window so
			// a violation is caught the moment it lands
			deadline := time.Now().Add(250 * time.Millisecond)
			for {
				require.Zero(t, accepts(), "the server must not dial the ServerURI of a ReverseHello it refuses")
				if !time.Now().Before(deadline) {
					break
				}
				time.Sleep(25 * time.Millisecond)
			}

			// the refused handshake closes the connection, with nothing after
			// the Error message
			require.NoError(t, raw.SetReadDeadline(time.Now().Add(2*time.Second)))
			rest, err := io.ReadAll(raw)
			require.NoError(t, err)
			require.Empty(t, rest, "the refused handshake must close the connection with nothing after its Error message")
		})
	}
}

// A ReverseHello whose ServerURI the kernel refuses at once - a loopback port
// with nothing listening - must fail the handshake at once: the refusal is a
// connection error, not a wait, so it must not sit out the handshake's
// deadline.
func TestListener_HandshakeFailsAtOnceWhenTheReverseDialIsRefused(t *testing.T) {
	ctx := context.Background()
	l, err := Listen(ctx, "opc.tcp://127.0.0.1:0", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	// a loopback port with nothing listening on it
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	refusedAddr := ln.Addr().String()
	require.NoError(t, ln.Close())

	raw, err := net.Dial("tcp", l.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	_, err = raw.Write(synblackhole.ReverseHelloFrame(t, refusedAddr, l.Endpoint()))
	require.NoError(t, err)

	tc, err := l.AcceptTCP()
	require.NoError(t, err)

	const handshakeTimeout = 2 * time.Second
	hsDone := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := l.Handshake(tc, handshakeTimeout)
		hsDone <- err
	}()

	// the ReverseHello is accepted and the connection it arrived on is closed
	// for the reverse dial, with no Error message of its own
	require.NoError(t, raw.SetReadDeadline(time.Now().Add(2*time.Second)))
	closed, err := io.ReadAll(raw)
	require.NoError(t, err)
	require.Empty(t, closed, "the ReverseHello path must close the accepted connection without an Error message, got %x", closed)
	t.Logf("accepted connection closed for the reverse dial after %s", time.Since(start))

	select {
	case err := <-hsDone:
		require.Error(t, err, "a refused reverse dial must fail the handshake")
		var netErr net.Error
		require.ErrorAs(t, err, &netErr, "the refused reverse dial must fail the handshake with a network error")
		require.False(t, netErr.Timeout(), "a refused reverse dial must fail the handshake with the refusal, not by timing out")
		elapsed := time.Since(start)
		require.Less(t, elapsed, handshakeTimeout, "a refused reverse dial must fail the handshake before its deadline, not at it")
		t.Logf("handshake failed after %s: %v", elapsed, err)
	case <-time.After(handshakeTimeout + 3*time.Second):
		t.Fatalf("the handshake did not return within %s of a ReverseHello whose ServerURI is refused", handshakeTimeout+3*time.Second)
	}
}
