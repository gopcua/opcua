package uacp

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestDialTimeoutCoversTheHandshake: a server that accepts TCP and never
// answers Hello. The dial timeout has to end the handshake, because the
// client's reconnect monitor dials with a ctx that has no deadline.
func TestDialTimeoutCoversTheHandshake(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	// The connection stays in the backlog: open, but never answered.
	t.Cleanup(func() { _ = ln.Close() })

	dialErr := make(chan error, 1)
	go func() {
		d := &Dialer{Dialer: &net.Dialer{Timeout: 200 * time.Millisecond}}
		_, err := d.Dial(context.Background(), "opc.tcp://"+ln.Addr().String())
		dialErr <- err
	}()

	select {
	case err := <-dialErr:
		var ne net.Error
		require.ErrorAs(t, err, &ne)
		require.True(t, ne.Timeout(), "got %v, want a timeout", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Dial is still blocked in the HEL/ACK handshake after the dial timeout")
	}
}

// TestDialTimeoutEndsWithTheHandshake: once Dial returned a connection, the
// dial timeout must not affect it anymore.
func TestDialTimeoutEndsWithTheHandshake(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ln, err := Listen(ctx, "opc.tcp://127.0.0.1:0", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	const timeout = time.Second
	srvErr := make(chan error, 1)
	go func() {
		c, err := ln.Accept(ctx)
		if err != nil {
			srvErr <- err
			return
		}
		defer c.Close()
		time.Sleep(timeout + 200*time.Millisecond)
		srvErr <- c.Send("MSGF", &Hello{EndpointURL: "late"})
	}()

	d := &Dialer{Dialer: &net.Dialer{Timeout: timeout}}
	c, err := d.Dial(ctx, "opc.tcp://"+ln.Addr().String())
	require.NoError(t, err)
	defer c.Close()

	_, err = c.Receive()
	require.NoError(t, err)
	require.NoError(t, <-srvErr)
}
