//go:build linux

package server

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gopcua/opcua/internal/synblackhole"
)

// This file is Linux only, for the reason given in
// uacp/handshake_reversehello_dial_linux_test.go.

// A hostile ReverseHello whose reverse dial is pending must not hold up
// anyone else: a legitimate client connects and completes a session while the
// dial is provably still in flight.
func TestServer_CompletesASessionWhileAReverseHelloDialIsPending(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	endpoint, node := startReverseHelloServer(t)
	requireAnswers(t, endpoint, 5*time.Second)

	bh := synblackhole.NewSynBlackhole(t)

	raw, err := net.Dial("tcp", hostPort(endpoint))
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	_, err = raw.Write(synblackhole.ReverseHelloFrame(t, bh.Addr(), endpoint))
	require.NoError(t, err)

	// construct the condition: the reverse dial must be provably pending
	// before the test scores anything against it
	deadline := time.Now().Add(2 * time.Second)
	var pending []string
	for {
		pending = synblackhole.StacksWith("handshakeAndRegister", "DialContext")
		if len(pending) > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	require.NotEmpty(t, pending, "could not set the test up: the reverse dial never became pending in the server")
	t.Logf("reverse dial pending in the server's handshake goroutine:\n%s", pending[0])

	// the legitimate client: a full session, connected while the hostile
	// dial is pending
	start := time.Now()
	c := connect(t, ctx, endpoint)
	requireReadsOK(t, ctx, c, node)
	requireReadsOK(t, ctx, c, node)
	t.Logf("a session connected and read twice in %s while the reverse dial was pending", time.Since(start))

	// and it keeps answering on the same session
	requireReadsOK(t, ctx, c, node)

	if still := synblackhole.StacksWith("handshakeAndRegister", "DialContext"); len(still) > 0 {
		t.Logf("the reverse dial was still pending after the session completed")
	} else {
		t.Logf("the reverse dial was no longer pending after the session completed")
	}
}
