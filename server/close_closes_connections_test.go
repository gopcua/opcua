package server

import (
	"context"
	"testing"
	"time"

	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/stretchr/testify/require"
)

// TestCloseClosesConnectedClients checks that Close returns without waiting
// for the client to leave and that the client's connection is closed when it
// does.
func TestCloseClosesConnectedClients(t *testing.T) {
	ctx := context.Background()
	srv := New(
		EndPoint("127.0.0.1", 48444),
		EnableSecurity("None", ua.MessageSecurityModeNone),
		EnableAuthMode(ua.UserTokenTypeAnonymous),
	)
	require.NoError(t, srv.Start(ctx))

	client, err := uacp.Dial(ctx, "opc.tcp://127.0.0.1:48444")
	require.NoError(t, err)
	defer client.Close()

	require.Eventually(t, func() bool {
		srv.cb.mu.RLock()
		defer srv.cb.mu.RUnlock()
		return len(srv.cb.s) == 1
	}, 2*time.Second, 10*time.Millisecond, "the server did not register the connection")

	start := time.Now()
	require.NoError(t, srv.Close())
	require.Less(t, time.Since(start), 5*time.Second, "Close waited for the client to disconnect")

	// Drain until the connection ends; a timeout means it is still open.
	require.NoError(t, client.SetReadDeadline(time.Now().Add(2*time.Second)))
	for {
		_, err = client.Receive()
		if err != nil {
			break
		}
	}
	require.False(t, isTimeout(err), "the connection is still open after Close: %v", err)
}
