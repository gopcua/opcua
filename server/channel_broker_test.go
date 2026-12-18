package server

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/gopcua/opcua/uasc"
	"github.com/stretchr/testify/require"
)

// OPC 10000-6 §7.1.1 binds a SecureChannel to the connection it was
// opened on (paraphrased; the spec text is not checkable in this
// tree): when the client goes away, the channel ends with the
// connection. A response the connection that just ended still had
// queued - a Publish response, say - must therefore fail once the
// server has noticed, not return nil after writing into a socket
// nobody reads, where the server consumes a notification the client
// never receives.
func TestSendFailsAfterClientDisconnect(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())

	srv := New(
		EnableSecurity("None", ua.MessageSecurityModeNone),
		EnableAuthMode(ua.UserTokenTypeAnonymous),
		EndPoint("127.0.0.1", port),
	)
	ctx := context.Background()
	require.NoError(t, srv.Start(ctx))
	defer func() { _ = srv.Close() }()

	endpoint := fmt.Sprintf("opc.tcp://127.0.0.1:%d", port)
	client, err := opcua.NewClient(endpoint, opcua.SecurityMode(ua.MessageSecurityModeNone))
	require.NoError(t, err)
	require.NoError(t, client.Connect(ctx))

	// Hold the server side of the client's channel while it is live: the
	// broker drops it from its map on disconnect, and what that leaves
	// behind is what the send exercises.
	var sc *uasc.SecureChannel
	require.Eventually(t, func() bool {
		srv.cb.mu.RLock()
		defer srv.cb.mu.RUnlock()
		for _, c := range srv.cb.s {
			sc = c
			return true
		}
		return false
	}, 5*time.Second, time.Millisecond)

	require.NoError(t, client.Close(ctx))

	// Wait until the broker's receive loop has noticed and dropped the
	// channel, so the send happens on the state the disconnect leaves
	// behind rather than racing the loop's exit.
	require.Eventually(t, func() bool {
		srv.cb.mu.RLock()
		defer srv.cb.mu.RUnlock()
		return len(srv.cb.s) == 0
	}, 5*time.Second, time.Millisecond)

	// What the first send returns is what the test checks: an open
	// channel writes into the socket the peer went away from and
	// returns nil, which is the lost response.
	err = sc.SendResponseWithContext(ctx, 1, &ua.PublishResponse{
		ResponseHeader: responseHeader(1, ua.StatusOK),
	})
	require.Error(t, err, "the channel's connection ended, so a queued response must fail, not vanish into the socket")
}

// TestCloseWhileClientsConnect closes the server while clients keep connecting. Run with
// -race: RegisterConn must not call wg.Add concurrently with Close's wg.Wait, and no secure
// channel may be registered after Close.
func TestCloseWhileClientsConnect(t *testing.T) {
	for i := 0; i < 10; i++ {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		port := l.Addr().(*net.TCPAddr).Port
		require.NoError(t, l.Close())

		ctx, cancel := context.WithCancel(context.Background())
		s := New(
			EndPoint("127.0.0.1", port),
			EnableSecurity("None", ua.MessageSecurityModeNone),
			EnableAuthMode(ua.UserTokenTypeAnonymous),
		)
		require.NoError(t, s.Start(ctx))

		url := fmt.Sprintf("opc.tcp://127.0.0.1:%d", port)
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for j := 0; j < 8; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					dctx, dcancel := context.WithTimeout(ctx, time.Second)
					c, err := uacp.Dial(dctx, url)
					dcancel()
					if err == nil {
						c.Close()
					}
				}
			}()
		}
		time.Sleep(20 * time.Millisecond)
		require.NoError(t, s.Close())
		close(stop)
		wg.Wait()
		cancel()

		s.cb.mu.RLock()
		n := len(s.cb.s)
		s.cb.mu.RUnlock()
		require.Zero(t, n, "secure channels registered after Close")
	}
}
