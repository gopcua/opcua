package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

// encodePanics is application code whose encoder panics.
type encodePanics struct{}

func (encodePanics) Encode() ([]byte, error) { panic("encodePanics") }

// decodePanics is a registered type whose decoder panics.
type decodePanics struct{}

func (*decodePanics) Encode() ([]byte, error)      { return []byte{1}, nil }
func (*decodePanics) Decode(b []byte) (int, error) { panic("decodePanics") }

var decodePanicsID = ua.NewFourByteNodeID(2, 61001)

func init() {
	ua.RegisterExtensionObject(decodePanicsID, new(decodePanics))
}

// startPanicServer starts a server with three variables: "ok" holds an
// int32, "readPanics" panics when it is read, and "encodePanics" holds a
// value whose encoder panics.
func startPanicServer(t *testing.T, opts ...Option) (endpoint string, ok, readPanics, encode *ua.NodeID) {
	t.Helper()
	port := freePort(t)
	srv := New(append([]Option{
		EndPoint("127.0.0.1", port),
		EnableSecurity("None", ua.MessageSecurityModeNone),
		EnableAuthMode(ua.UserTokenTypeAnonymous),
	}, opts...)...)
	ns := NewNodeNameSpace(srv, "test")
	add := func(name string, value any) *ua.NodeID {
		n := ns.AddNewVariableNode(name, value)
		ns.Objects().AddRef(n, RefTypeIDHasComponent, true)
		return n.ID()
	}
	ok = add("ok", int32(1))
	readPanics = add("readPanics", ValueFunc(func() *ua.DataValue { panic("readPanics") }))
	encode = add("encodePanics", ValueFunc(func() *ua.DataValue {
		return DataValueFromValue(&ua.ExtensionObject{
			TypeID:       ua.NewFourByteExpandedNodeID(2, 61002),
			EncodingMask: ua.ExtensionObjectBinary,
			Value:        encodePanics{},
		})
	}))

	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, srv.Start(ctx))
	t.Cleanup(func() {
		cancel()
		srv.Close()
	})
	return fmt.Sprintf("opc.tcp://127.0.0.1:%d", port), ok, readPanics, encode
}

func connect(t *testing.T, ctx context.Context, endpoint string) *opcua.Client {
	t.Helper()
	c, err := opcua.NewClient(endpoint, opcua.SecurityMode(ua.MessageSecurityModeNone))
	require.NoError(t, err)
	require.NoError(t, c.Connect(ctx))
	t.Cleanup(func() { c.Close(context.Background()) })
	return c
}

func read(ctx context.Context, c *opcua.Client, id *ua.NodeID) (*ua.ReadResponse, error) {
	return c.Read(ctx, &ua.ReadRequest{NodesToRead: []*ua.ReadValueID{{NodeID: id, AttributeID: ua.AttributeIDValue}}})
}

func requireReadsOK(t *testing.T, ctx context.Context, c *opcua.Client, id *ua.NodeID) {
	t.Helper()
	resp, err := read(ctx, c, id)
	require.NoError(t, err)
	require.Equal(t, ua.StatusOK, resp.Results[0].Status)
	require.Equal(t, int32(1), resp.Results[0].Value.Value())
}

// A panic in a service handler, here in the application's value function,
// fails only that request with Bad_InternalError and is logged with its
// stack.
func TestHandlerPanicFailsOnlyThatRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	logs := &errorLogger{}
	endpoint, ok, readPanics, _ := startPanicServer(t, SetLogger(logs))
	c := connect(t, ctx, endpoint)

	_, err := read(ctx, c, readPanics)
	require.ErrorIs(t, err, ua.StatusBadInternalError)
	requireReadsOK(t, ctx, c, ok)

	var panics []string
	for _, m := range logs.errors() {
		if strings.Contains(m, "panicked") {
			panics = append(panics, m)
		}
	}
	require.Len(t, panics, 1)
	require.Contains(t, panics[0], "handling *ua.ReadRequest panicked: readPanics")
	require.Contains(t, panics[0], "goroutine ")
}

// errorLogger records the messages the server logs as errors.
type errorLogger struct {
	mu   sync.Mutex
	msgs []string
}

func (l *errorLogger) Debug(string, ...any) {}
func (l *errorLogger) Info(string, ...any)  {}
func (l *errorLogger) Warn(string, ...any)  {}
func (l *errorLogger) Error(msg string, _ ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.msgs = append(l.msgs, msg)
}

func (l *errorLogger) errors() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.msgs)
}

// A panic while encoding a response answers that request with
// Bad_EncodingError, and the next response on the same channel still
// arrives: the response that failed to encode did not use up a sequence
// number.
func TestEncodePanicFailsOnlyThatRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	endpoint, ok, _, encode := startPanicServer(t)
	c := connect(t, ctx, endpoint)

	_, err := read(ctx, c, encode)
	require.ErrorIs(t, err, ua.StatusBadEncodingError)
	requireReadsOK(t, ctx, c, ok)
	requireReadsOK(t, ctx, c, ok)
}

// A panic while decoding a request drops only the channel it arrived on.
func TestDecodePanicDropsOnlyThatChannel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	endpoint, ok, _, _ := startPanicServer(t)
	victim := connect(t, ctx, endpoint)
	other := connect(t, ctx, endpoint)

	_, err := victim.Write(ctx, &ua.WriteRequest{NodesToWrite: []*ua.WriteValue{{
		NodeID:      ok,
		AttributeID: ua.AttributeIDValue,
		Value:       &ua.DataValue{EncodingMask: ua.DataValueValue, Value: ua.MustVariant(ua.NewExtensionObject(new(decodePanics)))},
	}}})
	require.Error(t, err)
	requireReadsOK(t, ctx, other, ok)
}

// A notification whose value fails to encode does not stop the
// subscription: once the value can be encoded again, the next change
// reaches the client.
func TestEncodePanicInANotificationDoesNotStopTheSubscription(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	port := freePort(t)
	dropped := &dropLogger{dropped: make(chan struct{}, 1)}
	srv := New(
		EndPoint("127.0.0.1", port),
		EnableSecurity("None", ua.MessageSecurityModeNone),
		EnableAuthMode(ua.UserTokenTypeAnonymous),
		SetLogger(dropped),
	)
	ns := NewNodeNameSpace(srv, "test")
	var broken atomic.Bool
	broken.Store(true)
	node := ns.AddNewVariableNode("v", ValueFunc(func() *ua.DataValue {
		if broken.Load() {
			return DataValueFromValue(&ua.ExtensionObject{
				TypeID:       ua.NewFourByteExpandedNodeID(2, 61002),
				EncodingMask: ua.ExtensionObjectBinary,
				Value:        encodePanics{},
			})
		}
		return DataValueFromValue(int32(7))
	}))
	ns.Objects().AddRef(node, RefTypeIDHasComponent, true)
	srvCtx, srvCancel := context.WithCancel(context.Background())
	require.NoError(t, srv.Start(srvCtx))
	t.Cleanup(func() {
		srvCancel()
		srv.Close()
	})

	c := connect(t, ctx, fmt.Sprintf("opc.tcp://127.0.0.1:%d", port))
	notify := make(chan *opcua.PublishNotificationData, 16)
	sub, err := c.Subscribe(ctx, &opcua.SubscriptionParameters{Interval: 100 * time.Millisecond}, notify)
	require.NoError(t, err)
	_, err = sub.Monitor(ctx, ua.TimestampsToReturnBoth, opcua.NewMonitoredItemCreateRequestWithDefaults(node.ID(), ua.AttributeIDValue, 1))
	require.NoError(t, err)

	select {
	case <-dropped.dropped:
	case <-ctx.Done():
		t.Fatal("the server never dropped the notification that fails to encode")
	}
	broken.Store(false)
	srv.ChangeNotification(node.ID())

	for {
		select {
		case n := <-notify:
			dcn, ok := n.Value.(*ua.DataChangeNotification)
			if !ok {
				continue
			}
			for _, item := range dcn.MonitoredItems {
				if item.Value.Value.Value() == int32(7) {
					return
				}
			}
		case <-ctx.Done():
			t.Fatal("no notification with the repaired value arrived")
		}
	}
}

// dropLogger signals when the server drops notifications it cannot encode.
// It keys on the "dropping " prefix of the line Subscription.run logs; a
// reword there must reword here too, or the test times out instead of
// failing.
type dropLogger struct{ dropped chan struct{} }

func (l *dropLogger) Debug(string, ...any) {}
func (l *dropLogger) Info(string, ...any)  {}
func (l *dropLogger) Warn(string, ...any)  {}
func (l *dropLogger) Error(msg string, _ ...any) {
	if strings.HasPrefix(msg, "dropping ") {
		select {
		case l.dropped <- struct{}{}:
		default:
		}
	}
}

// A value function that panics when a monitored item reads it, on the
// goroutine CreateMonitoredItems starts outside the request, gives a
// notification with Bad_InternalError instead of ending the server.
func TestValuePanicInANotificationGivesBadInternalError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	endpoint, ok, readPanics, _ := startPanicServer(t)
	c := connect(t, ctx, endpoint)

	notify := make(chan *opcua.PublishNotificationData, 16)
	sub, err := c.Subscribe(ctx, &opcua.SubscriptionParameters{Interval: 100 * time.Millisecond}, notify)
	require.NoError(t, err)
	_, err = sub.Monitor(ctx, ua.TimestampsToReturnBoth, opcua.NewMonitoredItemCreateRequestWithDefaults(readPanics, ua.AttributeIDValue, 1))
	require.NoError(t, err)

	for {
		select {
		case n := <-notify:
			dcn, isDataChange := n.Value.(*ua.DataChangeNotification)
			if !isDataChange || len(dcn.MonitoredItems) == 0 {
				continue
			}
			require.Equal(t, ua.StatusBadInternalError, dcn.MonitoredItems[0].Value.Status)
			requireReadsOK(t, ctx, c, ok)
			return
		case <-ctx.Done():
			t.Fatal("no notification arrived for the value that panics")
		}
	}
}

// A panic while the client encodes a request fails only that request: the
// client gets Bad_EncodingError and its next request on the same channel
// is answered.
func TestClientEncodePanicFailsOnlyThatRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	endpoint, ok, _, _ := startPanicServer(t)
	c := connect(t, ctx, endpoint)

	_, err := c.Write(ctx, &ua.WriteRequest{NodesToWrite: []*ua.WriteValue{{
		NodeID:      ok,
		AttributeID: ua.AttributeIDValue,
		Value: &ua.DataValue{EncodingMask: ua.DataValueValue, Value: ua.MustVariant(&ua.ExtensionObject{
			TypeID:       ua.NewFourByteExpandedNodeID(2, 61002),
			EncodingMask: ua.ExtensionObjectBinary,
			Value:        encodePanics{},
		})},
	}}})
	require.ErrorIs(t, err, ua.StatusBadEncodingError)
	requireReadsOK(t, ctx, c, ok)
}

// A panic while the client decodes a response is returned as an error
// that wraps Bad_DecodingError instead of ending the client program.
func TestClientDecodePanicReturnsAnError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	port := freePort(t)
	srv := New(
		EndPoint("127.0.0.1", port),
		EnableSecurity("None", ua.MessageSecurityModeNone),
		EnableAuthMode(ua.UserTokenTypeAnonymous),
	)
	ns := NewNodeNameSpace(srv, "test")
	n := ns.AddNewVariableNode("v", ua.NewExtensionObject(new(decodePanics)))
	ns.Objects().AddRef(n, RefTypeIDHasComponent, true)
	srvCtx, srvCancel := context.WithCancel(context.Background())
	require.NoError(t, srv.Start(srvCtx))
	t.Cleanup(func() {
		srvCancel()
		srv.Close()
	})
	c := connect(t, ctx, fmt.Sprintf("opc.tcp://127.0.0.1:%d", port))

	_, err := read(ctx, c, n.ID())
	require.ErrorIs(t, err, ua.StatusBadDecodingError)
}
