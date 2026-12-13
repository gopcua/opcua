package opcua

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/gopcua/opcua/uasc"
	"github.com/stretchr/testify/require"
)

// Close must stop the secure channel's dispatcher before, not after, the
// best-effort CloseSecureChannel send it makes on the way out.
//
// (*SecureChannel).close() sends a CloseSecureChannelRequest to the peer
// and only then - on this branch, in a defer after the send has returned
// - closes s.closing, the dispatcher's only stop signal. The send is
// synchronous and bounded by nothing but its write deadline, the
// client's RequestTimeout (10 s by default): against a peer that has
// stopped reading - an application whose request path is wedged while
// the connection stays up - the kernel's buffers fill, the send blocks
// for that whole deadline, and the dispatcher runs on for every second
// of it. What it does meanwhile depends on the peer: against a silent
// one it sits in a read of a connection nothing will ever close, and
// once the connection does die it spins, re-reading the failure at full
// speed, until the send times out and the defer runs. Either way the
// goroutine - and the channel it keeps reachable - outlives the close
// by up to RequestTimeout, on the teardown path of every Client.Close,
// not only of the failed Dial the other dispatcher rows cover.
//
// Nothing in the send needs the dispatcher, so the signal need not, and
// must not, wait for it: close() passes a nil response handler, so the
// send registers no handler and returns as soon as its chunks are on
// the wire, and the requests still in flight learn of the disconnect
// through s.disconnected, which the dispatcher closes on its way out.
// The row checks the observable contract of moving the signal ahead of
// the send: after Close is called, no dispatcher goroutine remains well
// before the send's deadline can have passed.
//
// The peer plays the server's half up to the point where the client's
// traffic starts to go unread: it answers the HEL with the ACK, answers
// the OpenSecureChannel with a security token - so Dial succeeds and
// Close's send has an open channel to write to - and from then on it
// never reads again. The row then clogs the pipe to that peer: a
// fire-and-forget request several times larger than the kernel's two
// buffers fills the peer's receive buffer, and raw writes with a short
// deadline fill the client's send buffer until one of them blocks -
// the blocked write is the proof the pipe is clogged, without which
// the row would pass for the wrong reason, its Close send never
// blocking at all. The client's send buffer is shrunk first so the
// clog takes kilobytes rather than the socket defaults' hundreds of
// kilobytes; the peer's receive buffer keeps its default, which the
// kernel honours by closing the window once it is full of unread data.
// Nothing drains either buffer from then on, so Close's
// CloseSecureChannel chunk, a hundred-odd bytes, waits for its write
// deadline against a full pipe.
//
// A dispatcher parked in a read of a silent connection notices no stop
// signal; it checks s.closing between reads, at the top of its loop.
// So the peer, while reading nothing itself, keeps sending uacp Error
// frames - the frame a broken server on a live connection repeats -
// one every errFrameInterval. Each returns the dispatcher to its loop
// top within that interval, which is all the row needs: a dispatcher
// that has been signalled is gone within a couple of intervals, and one
// that Close has not signalled yet - the current order - keeps chewing
// frames for the whole deadline the send blocks.

const (
	// closeSendRequestTimeout is the RequestTimeout the client under
	// test runs with, and so the write deadline its blocked
	// CloseSecureChannel send runs out.
	closeSendRequestTimeout = 4 * time.Second

	// dispatcherStopsWithin is how long after Close the dispatcher may
	// take to be gone: a quarter of the send's deadline. On the
	// current order the dispatcher lives out the whole deadline, well
	// past this bound; signalled before the send, it is gone within a
	// couple of the peer's Error-frame intervals.
	dispatcherStopsWithin = closeSendRequestTimeout / 4

	// clogSendTimeout is the send timeout of the request the row clogs
	// the peer's receive buffer with: short, so the clog is in place
	// quickly, and the request's own write deadline is what ends the
	// send.
	clogSendTimeout = 250 * time.Millisecond

	// clogFillTimeout is the write deadline of the raw writes that
	// fill the client's send buffer, and of each write's wait before
	// the row gives up on the clog as broken.
	clogFillTimeout = 500 * time.Millisecond

	// clogFillDeadline bounds the whole fill: a few writes once the
	// receive buffer is full, and the row declines if the pipe never
	// clogs within it.
	clogFillDeadline = 3 * time.Second

	// errFrameInterval is how often the peer repeats its Error frame
	// once it has gone deaf: each frame brings the dispatcher back to
	// the top of its loop, where the stop signal is checked.
	errFrameInterval = 100 * time.Millisecond
)

// TestCloseStopsDispatcherWhileTheCloseSendBlocks checks that Close
// stops the secure channel's dispatcher before its CloseSecureChannel
// send returns, not after: against a peer that reads nothing the send
// blocks for its whole RequestTimeout, and the dispatcher must not run
// out that clock with it.
func TestCloseStopsDispatcherWhileTheCloseSendBlocks(t *testing.T) {
	endpoint := deafPeer(t)

	c, err := NewClient(endpoint,
		SecurityMode(ua.MessageSecurityModeNone),
		// The blocked CloseSecureChannel send runs out this deadline.
		RequestTimeout(closeSendRequestTimeout),
	)
	require.NoError(t, err, "NewClient failed")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, c.Dial(ctx),
		"the scripted peer answers the open, so Dial must succeed")

	// Shrink the client's send buffer towards the socket minimum, so
	// filling it takes kilobytes rather than the default hundreds of
	// kilobytes.
	require.NoError(t, c.conn().SetWriteBuffer(2048),
		"the client's send buffer could not be shrunk")

	// Fill the peer's receive buffer: one fire-and-forget request,
	// several times larger than the two buffers, sent with a short
	// deadline that the peer's unread backlog runs out. What it managed
	// to write stays unread on the peer's side.
	sc := c.SecureChannel()
	require.NotNil(t, sc, "the open channel must be reachable")
	err = sc.SendRequestWithTimeout(ctx, unreadByThePeer(), nil, clogSendTimeout, nil)
	require.Error(t, err,
		"a send larger than the peer's unread buffers must run out its write deadline")

	// Fill the client's send buffer too, and prove the clog: writes
	// keep going until one blocks, and the blocked one leaves both
	// buffers full - the receive window the peer closed when its
	// buffer filled, and the send buffer the row just filled. A pipe
	// that never clogged would let Close's send through at once, and
	// the row would pass without its stimulus.
	fillDeadline := time.Now().Add(clogFillDeadline)
	for {
		require.True(t, time.Now().Before(fillDeadline),
			"writes against the peer never blocked: the pipe did not clog")
		c.conn().SetWriteDeadline(time.Now().Add(clogFillTimeout))
		_, err = c.conn().Write(make([]byte, 512))
		if err != nil {
			require.True(t, errors.Is(err, os.ErrDeadlineExceeded),
				"a fill write must fail at its write deadline, not for another reason: %v", err)
			break // both buffers are full: the pipe is clogged
		}
	}

	// The test binary may carry dispatchers of other rows and other
	// suites, so the row scores against the count it starts with - and
	// its own channel's dispatcher is one of them.
	before, _ := dispatcherCount()
	require.Greater(t, before, 0,
		"the channel this row just dialed must have its dispatcher running")

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = c.Close(context.Background())
	}()

	// Close has signalled the dispatcher before its send, so the
	// dispatcher is gone within a couple of the peer's Error-frame
	// intervals - well before the send's deadline. On the current
	// order the signal waits for the send, and the dispatcher is
	// still here when this bound passes.
	deadline := time.Now().Add(dispatcherStopsWithin)
	for {
		now, dump := dispatcherCount()
		if now < before {
			break // no dispatcher of this client's is left
		}
		if time.Now().After(deadline) {
			t.Errorf("Close did not stop the secure channel dispatcher "+
				"within %s of being called - a quarter of the %s its blocked "+
				"CloseSecureChannel send waits for - and the count is still "+
				"%d, the %d it started at still among the living; "+
				"the dispatcher's stack:\n%s",
				dispatcherStopsWithin, closeSendRequestTimeout,
				now, before, dispatcherBlock(dump))
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Close itself returns only when the send's write deadline passes,
	// which bounds the row: the send blocked for the whole deadline
	// above, so this wait is the same few seconds again.
	select {
	case <-closed:
	case <-time.After(closeSendRequestTimeout + 2*time.Second):
		t.Fatalf("Close did not return within %s of its blocked send's deadline",
			closeSendRequestTimeout+2*time.Second)
	}
}

// deafPeer serves the server's half of the connection up to the open and
// then goes deaf: it answers the HEL with the ACK and the
// OpenSecureChannel with a security token, and never reads again. From
// the open on it repeats a uacp Error frame at errFrameInterval - the
// connection stays alive and talking, so a dispatcher parked in a read
// returns to its loop top, where the stop signal is checked, at those
// same intervals - and it holds every accepted connection until the
// test ends. It returns the endpoint to dial.
func deafPeer(t *testing.T) string {
	t.Helper()

	// Never port 4840, which other suites bind.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err, "the scripted peer could not listen")

	var (
		mu    sync.Mutex
		conns []*net.TCPConn
	)
	hold := make(chan struct{})
	t.Cleanup(func() {
		_ = ln.Close()
		close(hold)
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range conns {
			_ = conn.Close()
		}
	})

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return // the listener closed: the test is done
			}
			tcp := conn.(*net.TCPConn)
			mu.Lock()
			conns = append(conns, tcp)
			mu.Unlock()

			go func() {
				// Frame the connection the way a server half of
				// OPC 10000-6's handshake does, and complete the
				// HEL/ACK exchange.
				uc, err := uacp.NewConn(tcp, uacp.DefaultServerACK)
				if err != nil {
					return
				}
				if _, err := uc.Receive(); err != nil { // HEL
					return
				}
				if err := uc.Send("ACKF", uacp.DefaultServerACK); err != nil {
					return
				}

				// Answer the open, so the client's Dial succeeds and
				// Close has an open channel to send on.
				frame, err := uc.Receive() // OPN
				if err != nil {
					return
				}
				var m uasc.Message
				if _, err := m.Decode(frame); err != nil {
					return
				}
				opn, ok := m.Service.(*ua.OpenSecureChannelRequest)
				if !ok {
					return
				}
				resp, err := openSecureChannelResponse(opn, m.SequenceHeader.RequestID)
				if err != nil {
					return
				}
				if _, err := uc.Write(resp); err != nil {
					return
				}

				// Deaf from here: no further read, so the client's
				// writes clog the buffers. Repeat an Error frame -
				// uc is used after each hold check so the connection
				// stays reachable while the peer waits, or its end
				// would be finalized and read by the client as a
				// clean end - until the test tears the peer down or
				// the client hangs up.
				ticker := time.NewTicker(errFrameInterval)
				defer ticker.Stop()
				for {
					select {
					case <-hold:
						return
					case <-ticker.C:
						if err := uc.Send("ERRF", &uacp.Error{
							ErrorCode: uint32(ua.StatusBadTCPInternalError),
						}); err != nil {
							return // the client hung up
						}
					}
				}
			}()
		}
	}()

	return "opc.tcp://" + ln.Addr().String()
}

// openSecureChannelResponse encodes the OpenSecureChannelResponse that
// answers req: a security token with an hour of revised lifetime, so no
// renewal or expiry the row does not script can fire while it runs, and
// the request's own request id, under SecurityPolicy None - the policy
// the client dialed with - with the sequence number a first chunk
// carries.
func openSecureChannelResponse(req *ua.OpenSecureChannelRequest, reqID uint32) ([]byte, error) {
	resp := &ua.OpenSecureChannelResponse{
		ResponseHeader: &ua.ResponseHeader{
			Timestamp:          time.Now(),
			RequestHandle:      req.RequestHeader.RequestHandle,
			ServiceResult:      ua.StatusOK,
			ServiceDiagnostics: &ua.DiagnosticInfo{},
			StringTable:        []string{},
			AdditionalHeader:   ua.NewExtensionObject(nil),
		},
		ServerProtocolVersion: 0,
		SecurityToken: &ua.ChannelSecurityToken{
			ChannelID:       1,
			TokenID:         1,
			CreatedAt:       time.Now(),
			RevisedLifetime: uint32(time.Hour / time.Millisecond),
		},
		ServerNonce: nil,
	}
	m := &uasc.Message{
		MessageHeader: &uasc.MessageHeader{
			Header: uasc.NewHeader(uasc.MessageTypeOpenSecureChannel, uasc.ChunkTypeFinal, 1),
			AsymmetricSecurityHeader: uasc.NewAsymmetricSecurityHeader(
				ua.SecurityPolicyURINone, nil, nil),
			SequenceHeader: uasc.NewSequenceHeader(1, reqID),
		},
		TypeID:  ua.NewFourByteExpandedNodeID(0, ua.ServiceTypeID(resp)),
		Service: resp,
	}
	return m.Encode()
}

// unreadByThePeer builds the request the row fills the peer's receive
// buffer with: a Read of thousands of nodes, several times more bytes
// than the two kernel buffers hold. It carries no response handler -
// the row wants bytes on the wire that nobody reads, not a request the
// peer must answer.
func unreadByThePeer() *ua.ReadRequest {
	nodes := make([]*ua.ReadValueID, 16000)
	for i := range nodes {
		nodes[i] = &ua.ReadValueID{
			NodeID:       ua.NewTwoByteNodeID(1),
			AttributeID:  ua.AttributeIDValue,
			DataEncoding: &ua.QualifiedName{},
		}
	}
	return &ua.ReadRequest{
		RequestHeader: &ua.RequestHeader{
			AuthenticationToken: ua.NewTwoByteNodeID(0),
			Timestamp:           time.Now(),
			RequestHandle:       1,
		},
		NodesToRead: nodes,
	}
}
