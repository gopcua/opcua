package server

import (
	"context"
	"testing"
	"time"

	"github.com/gopcua/opcua/uacp"
	"github.com/stretchr/testify/require"
)

// TestRegisterConnAfterCloseIsRefused hands the broker a connection after
// Close. It checks that no secure channel is registered for it, that
// RegisterConn returns instead of serving it, and that the connection is
// closed, so the client sees the refusal instead of waiting for its own
// timeout. Closing the broker first builds the ordering that the race
// between the accept loop and Server.Close can produce.
func TestRegisterConnAfterCloseIsRefused(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cb := newChannelBroker(nil, nil)
	require.NoError(t, cb.Close())

	l, err := uacp.Listen(ctx, "opc.tcp://127.0.0.1:0", nil)
	require.NoError(t, err)
	defer l.Close()

	accepted := make(chan *uacp.Conn, 1)
	go func() {
		c, err := l.Accept(ctx)
		if err == nil {
			accepted <- c
		}
		close(accepted)
	}()
	client, err := uacp.Dial(ctx, "opc.tcp://"+l.Addr().String())
	require.NoError(t, err)
	defer client.Close()
	conn, ok := <-accepted
	require.True(t, ok, "the listener did not accept the client's connection")
	defer conn.Close()

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		_ = cb.RegisterConn(ctx, conn, nil, nil)
	}()
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("RegisterConn is still serving a connection handed to it after Close")
	}

	cb.mu.RLock()
	registered := len(cb.s)
	cb.mu.RUnlock()
	require.Zero(t, registered, "a secure channel was registered on a closed broker")

	// The server closed its end, so the client's read ends without waiting
	// for the deadline.
	require.NoError(t, client.SetReadDeadline(time.Now().Add(2*time.Second)))
	_, err = client.Receive()
	require.Error(t, err)
	require.False(t, isTimeout(err), "the refused connection is still open: %v", err)
}

func isTimeout(err error) bool {
	t, ok := err.(interface{ Timeout() bool })
	return ok && t.Timeout()
}
