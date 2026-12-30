package server

import (
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gopcua/opcua/internal/synblackhole"
	"github.com/gopcua/opcua/ua"
)

// Test for what the server does when the dial a ReverseHello asks for is
// refused: it closes the connection the message arrived on, reports the failed
// handshake, leaves no handshake goroutine behind and keeps serving other
// clients.
//
// The test finds the report by the "handshake with " prefix that
// handshakeAndRegister logs, so it fails if that prefix changes.

// startReverseHelloServer starts a server with one readable variable and
// returns its endpoint together with the variable's node id.
func startReverseHelloServer(t *testing.T, opts ...Option) (endpoint string, node *ua.NodeID) {
	t.Helper()
	port := freePort(t)
	srv := New(append([]Option{
		EndPoint("127.0.0.1", port),
		EnableSecurity("None", ua.MessageSecurityModeNone),
		EnableAuthMode(ua.UserTokenTypeAnonymous),
	}, opts...)...)
	ns := NewNodeNameSpace(srv, "test")
	n := ns.AddNewVariableNode("v", int32(1))
	ns.Objects().AddRef(n, RefTypeIDHasComponent, true)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, srv.Start(ctx))
	t.Cleanup(func() {
		cancel()
		srv.Close()
	})
	return srv.URLs()[0], n.ID()
}

// handshakeLogger records the lines the server logs as warnings, formatted,
// which is where a failed handshake is reported. Error is not formatted: the
// production call sites the vet printf check flags pass non-constant
// messages to it, and a formatting implementation would turn Logger.Error
// into a printf wrapper for the whole package.
type handshakeLogger struct {
	mu   sync.Mutex
	msgs []string
}

func (l *handshakeLogger) Debug(string, ...any) {}
func (l *handshakeLogger) Info(string, ...any)  {}
func (l *handshakeLogger) Error(string, ...any) {}

func (l *handshakeLogger) Warn(msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.msgs = append(l.msgs, fmt.Sprintf(msg, args...))
}

func (l *handshakeLogger) warnings() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.msgs)
}

// A ReverseHello whose ServerURI the kernel refuses at once must fail cleanly
// and leave the server serving: the connection the frame arrived on is closed
// in silence, the failed handshake is reported and leaves no handshake
// goroutine behind, and a client that connects next completes a session.
func TestServer_KeepsServingAfterARefusedReverseHelloDial(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	logs := &handshakeLogger{}
	endpoint, node := startReverseHelloServer(t, SetLogger(logs))
	requireAnswers(t, endpoint, 5*time.Second)

	// earlier tests in the package may still be winding down their own
	// handshake goroutines; the test scores its own dial's goroutine against
	// that ambient baseline, which can only shrink while no other test runs
	baseline := len(synblackhole.StacksWith("handshakeAndRegister"))

	// a loopback port with nothing listening on it
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	refused := ln.Addr().String()
	require.NoError(t, ln.Close())

	raw, err := net.Dial("tcp", hostPort(endpoint))
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	_, err = raw.Write(synblackhole.ReverseHelloFrame(t, refused, endpoint))
	require.NoError(t, err)

	// the handshake fails cleanly: the connection the frame arrived on is
	// closed, in silence and at once
	require.NoError(t, raw.SetReadDeadline(time.Now().Add(2*time.Second)))
	start := time.Now()
	closed, err := io.ReadAll(raw)
	require.NoError(t, err)
	require.Empty(t, closed, "a refused reverse dial must close the connection it arrived on with no bytes of its own, got %x", closed)
	t.Logf("connection of the refused ReverseHello closed after %s", time.Since(start))

	// the failed handshake is reported
	deadline := time.Now().Add(2 * time.Second)
	var failureLine string
	for failureLine == "" && time.Now().Before(deadline) {
		for _, msg := range logs.warnings() {
			if strings.Contains(msg, "handshake with ") && strings.Contains(msg, refused) {
				failureLine = msg
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	require.NotEmpty(t, failureLine, "the server must report the failed handshake in its log; warnings so far: %v", logs.warnings())
	t.Logf("server reported the refused reverse dial: %s", failureLine)

	// and no handshake goroutine lingers behind the failed dial: the count
	// must return to the ambient baseline
	leakDeadline := time.Now().Add(time.Second)
	var leaked []string
	for {
		leaked = synblackhole.StacksWith("handshakeAndRegister")
		if len(leaked) <= baseline || time.Now().After(leakDeadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	require.LessOrEqual(t, len(leaked), baseline, "the failed reverse dial must not leave a handshake goroutine behind:\n%s", strings.Join(leaked, "\n\n"))

	// the server keeps accepting: a client that connects next completes a
	// session
	c := connect(t, ctx, endpoint)
	requireReadsOK(t, ctx, c, node)
	requireReadsOK(t, ctx, c, node)
	t.Logf("a session connected and read twice after the refused reverse dial")
}
