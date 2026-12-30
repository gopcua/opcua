//go:build linux

package uacp

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gopcua/opcua/internal/synblackhole"
)

// This file is Linux only: the test needs an address that never answers a
// connection attempt, and synblackhole builds one from how Linux handles a
// full accept queue.

// A ReverseHello whose ServerURI swallows SYNs must not hold the handshake
// past the deadline it was given: the whole exchange, the reverse dial
// included, ends within the timeout handed to Handshake, and ends in a
// failure.
func TestListener_HandshakeBoundsTheReverseHelloDial(t *testing.T) {
	// rhefTimeout is the handshake timeout the test hands the listener. The
	// bound the test scores is behavioural - the exchange must end within the
	// timeout it was given - so the fix may derive the dial's deadline from
	// this value any way it likes; the test pins the outcome, not the
	// constant's size.
	const rhefTimeout = 500 * time.Millisecond
	// dialBound is how long the test waits for the handshake to end once the
	// ReverseHello arrived: rhefTimeout plus the room a slow machine's
	// scheduling needs, and far below the kernel's SYN-retry period an
	// unbounded dial waits out, which is what the test must catch.
	const dialBound = 5 * time.Second
	// eofBound bounds the wait for the accepted connection to close, which
	// the ReverseHello path does right before it dials.
	const eofBound = 2 * time.Second

	ctx := context.Background()
	l, err := Listen(ctx, "opc.tcp://127.0.0.1:0", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	bh := synblackhole.NewSynBlackhole(t)

	raw, err := net.Dial("tcp", l.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	_, err = raw.Write(synblackhole.ReverseHelloFrame(t, bh.Addr(), l.Endpoint()))
	require.NoError(t, err)

	tc, err := l.AcceptTCP()
	require.NoError(t, err)

	start := time.Now()
	hsDone := make(chan error, 1)
	go func() {
		_, err := l.Handshake(tc, rhefTimeout)
		hsDone <- err
	}()

	// The ReverseHello is accepted and the connection it arrived on is closed
	// for the reverse dial, with no Error message: that close is the test's
	// evidence the frame reached the dial.
	require.NoError(t, raw.SetReadDeadline(time.Now().Add(eofBound)))
	closed, err := io.ReadAll(raw)
	require.NoError(t, err, "the ReverseHello path must close the accepted connection")
	require.Empty(t, closed,
		"the ReverseHello path must close the accepted connection without an Error message, got %x: this test scores the dial of a ReverseHello that is accepted, and a tree that answers it with an Error message makes the run unscoreable", closed)
	t.Logf("accepted connection closed for the reverse dial after %s", time.Since(start))

	if pending := synblackhole.StacksWith("DialContext"); len(pending) > 0 {
		t.Logf("reverse dial observed pending:\n%s", pending[0])
	} else {
		t.Logf("no DialContext frame observed in the stacks while probing")
	}

	// What the test scores: the exchange must end within the timeout the
	// handshake was given.
	returned := false
	var hsErr error
	select {
	case hsErr = <-hsDone:
		returned = true
	case <-time.After(dialBound):
	}

	switch {
	case !returned:
		t.Errorf("the reverse dial outlived the %s handshake bound: a ServerURI that swallows SYNs holds the handshake goroutine and its socket past the deadline the handshake was given", dialBound)
	default:
		require.Error(t, hsErr, "a reverse dial that cannot complete must fail the handshake")
		t.Logf("the reverse dial ended with the handshake: %s after the ReverseHello arrived, within its %s bound: %v",
			time.Since(start), rhefTimeout, hsErr)
	}
}
