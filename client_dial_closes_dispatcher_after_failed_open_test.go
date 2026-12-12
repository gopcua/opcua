package opcua

import (
	"context"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/stretchr/testify/require"
)

// A secure channel's dispatcher goroutine must not outlive a Dial that
// failed.
//
// The secure channel Dial builds starts its dispatcher as a side effect
// of opening (uasc.SecureChannel.open starts it before the
// OpenSecureChannel request is sent), and Dial's error paths close only
// the underlying connection, never the channel: when OpenSecureChannel
// fails, Dial closes the uacp connection and returns, and nothing ever
// closes the abandoned channel or its dispatcher.
//
// That abandoned dispatcher then spins. Its loop exits only on the
// channel's closing signal or io.EOF; a read on the locally-closed
// connection fails at once with "use of closed network connection" -
// which is neither - so every iteration reads, wraps the error, finds no
// handler for it and continues, at full speed, for the life of the
// process. The channel is unreferenced once Dial has given up on it, so
// not even the garbage collector can reach it.
//
// The reconnecting client makes this a leak per attempt: the monitor's
// createSecureChannel action redials in a loop until one attempt
// succeeds, and every attempt that fails at the open leaves one spinning
// dispatcher behind. A server that is briefly unwilling or unable to
// answer OpenSecureChannel - it accepts the connection, completes the
// HEL/ACK handshake, and then stays silent past the client's request
// timeout, or answers with an ERR frame - collects one spinning
// goroutine per reconnect interval until the process restarts.
//
// That is the flavour a customer's debug captures show: a channel whose
// every line is "uasc 2/0: err: ... use of closed network connection"
// alternating with "uasc 2/0: no handler for <nil>" about fifteen hundred
// times a second, next to a later channel that serves the subscription
// and is healthy. The spinning channel never carried traffic in the
// captures: it is not the channel that was reconnected away from, it is
// an open that failed.
//
// The contract this test checks is the observable one: after Dial
// returns an error, no secure channel dispatcher goroutine remains. It
// holds for every way of meeting it - Dial closing the channel it
// abandons, or the dispatcher treating a dead connection as a reason to
// stop - so the test does not care which one is implemented.
//
// Two of the three ways a scripted open can fail leave the leak:
// the server never answers the open, and the server answers it with an
// ERR frame while holding the connection open. Both make OpenSecureChannel
// fail with the connection alive on the server's side, so the only way
// the client's reads can fail is the client's own close - the
// errNetClosing spin. The third way, the server closing the connection
// cleanly before the open, is the control: the dispatcher meets io.EOF
// and exits on its own, so that row proves the test is about the leak,
// not about any failed Dial leaving something behind.

const (
	// dispatcherStackMark identifies a secure channel dispatcher
	// goroutine in a stack dump. The module path prefix may vary; the
	// package-qualified function name does not.
	dispatcherStackMark = "uasc.(*SecureChannel).dispatcher("

	// dispatcherExitBound is how long a dispatcher that is on its way
	// out may take to be gone.
	dispatcherExitBound = 5 * time.Second
)

// openAnswer is how the scripted server treats the OpenSecureChannel
// request once the HEL/ACK handshake is done.
type openAnswer int

const (
	// answerNothing: complete the handshake, then stay silent. The
	// client's OpenSecureChannel runs out its request timeout against a
	// connection that is alive on the server's side.
	answerNothing openAnswer = iota

	// answerErrf: complete the handshake, answer the
	// OpenSecureChannel with an ERR frame, then hold the connection
	// open. The open fails at once; the connection stays alive until
	// the client closes it.
	answerErrf

	// answerClose: complete the handshake, consume the
	// OpenSecureChannel request, then close the connection cleanly.
	// The client's reads meet io.EOF, not a reset: the connection has no
	// unread data left on the server's side when it closes.
	answerClose
)

// TestDialClosesDispatcherAfterFailedOpen checks that a Dial whose
// OpenSecureChannel fails leaves no secure channel dispatcher goroutine
// running, whichever of the three scripted ways the open failed by.
func TestDialClosesDispatcherAfterFailedOpen(t *testing.T) {
	for _, tt := range []struct {
		name   string
		answer openAnswer
	}{
		{"open is never answered", answerNothing},
		{"open is answered with an ERR frame", answerErrf},
		{"connection ends cleanly before the open", answerClose},
	} {
		t.Run(tt.name, func(t *testing.T) {
			endpoint := scriptedOpenServer(t, tt.answer)

			c, err := NewClient(endpoint,
				SecurityMode(ua.MessageSecurityModeNone),
				// Keep the silence flavour quick: the open fails when
				// this timeout runs out.
				RequestTimeout(300*time.Millisecond),
			)
			require.NoError(t, err, "NewClient failed")

			// The test binary may carry dispatchers leaked by earlier
			// rows of this test - on unfixed code the two leak rows run
			// before the control - or by other tests in the package, so
			// the row compares against the count it started with rather
			// than against zero.
			before, _ := dispatcherCount()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			dialErr := c.Dial(ctx)
			require.Error(t, dialErr,
				"the scripted server never completes an open, so Dial must fail")

			// Close what Dial left reachable, the way a caller that
			// gives up does. The leaked dispatcher is not reachable
			// through the client - Dial never adopted the channel -
			// which is exactly why nothing stops it.
			_ = c.Close(ctx)

			deadline := time.Now().Add(dispatcherExitBound)
			for {
				now, dump := dispatcherCount()
				if now <= before {
					return // no dispatcher of this Dial's is left
				}
				if time.Now().After(deadline) {
					t.Errorf("Dial failed with %q but left %d secure channel "+
						"dispatcher goroutine(s) running %s after it returned; "+
						"one of them:\n%s",
						dialErr, now-before, dispatcherExitBound,
						dispatcherBlock(dump))
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
		})
	}
}

// scriptedOpenServer serves the uacp half of a connection and then
// treats the open as its answer says, accepting connections until the
// test ends. It returns the endpoint to dial.
//
// Each connection is served by its own goroutine so that the holds of
// the answerNothing and answerErrf answers - which keep their connection
// open for as long as the client stays interested - do not block the
// accept loop.
func scriptedOpenServer(t *testing.T, answer openAnswer) string {
	t.Helper()

	// Never port 4840, which other suites bind.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err, "the scripted server could not listen")

	// Hold the accepted connections open until the test ends, so the
	// silence of the answerNothing and answerErrf answers is a
	// connection the client cannot read an end of: the holds must not
	// read what the client sends either, or the connection would be
	// idle on this side too and could be finalized - and its close read
	// by the client as a clean io.EOF - before the open has failed.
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

				switch answer {
				case answerErrf:
					if _, err := uc.Receive(); err != nil { // OPN
						return
					}
					uc.SendError(ua.StatusBadTCPInternalError)
					// Hold the connection without reading, so the
					// client's reads fail only once it closes the
					// connection itself. uc is used after the hold
					// so the connection stays reachable while the
					// hold blocks: a connection nothing references is
					// finalized, its end read by the client as a
					// clean io.EOF, and the open fails without the
					// leak this row is about.
					<-hold
					_ = uc.Close()
				case answerClose:
					// Consume the OPN so the close is a clean end,
					// not a reset with data unread.
					_, _ = uc.Receive()
					_ = uc.Close()
				default: // answerNothing
					// Hold the connection without reading, saying
					// nothing: the open runs out the client's request
					// timeout against it. See answerErrf for why uc
					// is used after the hold.
					<-hold
					_ = uc.Close()
				}
			}()
		}
	}()

	return "opc.tcp://" + ln.Addr().String()
}

// dispatcherCount returns how many secure channel dispatcher goroutines
// are running and the stack dump it counted them in.
func dispatcherCount() (n int, dump string) {
	buf := make([]byte, 1<<20)
	for {
		written := runtime.Stack(buf, true)
		if written < len(buf) {
			dump := string(buf[:written])
			return strings.Count(dump, dispatcherStackMark), dump
		}
		buf = make([]byte, 2*len(buf)) // the dump did not fit: grow and retry
	}
}

// dispatcherBlock returns the first whole goroutine stack of dump that
// is running the secure channel dispatcher, the one a failure reports as
// evidence. It returns the empty string when there is none.
func dispatcherBlock(dump string) string {
	at := strings.Index(dump, dispatcherStackMark)
	if at < 0 {
		return ""
	}
	// The dump runs whole goroutine blocks together, "goroutine N ..."
	// separated by a blank line, so the block the dispatcher is in runs
	// from the goroutine header above the mark to the next one below it.
	start := strings.LastIndex(dump[:at], "\ngoroutine ")
	if start < 0 {
		start = 0 // the dispatcher is in the dump's first block
	} else {
		start++
	}
	if end := strings.Index(dump[start:], "\n\ngoroutine "); end >= 0 {
		return dump[start : start+end]
	}
	return dump[start:]
}
