//go:build integration

package uatest

import (
	"context"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/monitor"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

const (
	currentTimeNodeID   = "ns=0;i=2258"
	disconnectTimeout   = 5 * time.Second
	reconnectionTimeout = 10 * time.Second
)

// TestAutoReconnection performs an integration test the auto reconnection
// from an OPC/UA server.
func TestAutoReconnection(t *testing.T) {
	ctx := context.Background()

	srv := NewPythonServer("reconnection_server.py")
	defer srv.Close()

	// c.State() is a snapshot: a reconnect to localhost can finish between two
	// reads, so take every state change from the callback instead.
	downC := make(chan struct{}, 1)
	opts := append(srv.Opts, opcua.StateChangedFunc(func(s opcua.ConnState) {
		if s == opcua.Connected {
			return
		}
		select {
		case downC <- struct{}{}:
		default:
		}
	}))

	c, err := opcua.NewClient(srv.Endpoint, opts...)
	require.NoError(t, err, "NewClient failed")

	err = c.Connect(ctx)
	require.NoError(t, err, "Connect failed")
	defer c.Close(ctx)

	m, err := monitor.NewNodeMonitor(c)
	require.NoError(t, err, "NewNodeMonitor failed")

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	tests := []struct {
		name string
		req  *ua.CallMethodRequest
	}{
		{
			name: "connection_failure",
			req: &ua.CallMethodRequest{
				ObjectID:       ua.NewStringNodeID(2, "simulations"),
				MethodID:       ua.NewStringNodeID(2, "simulate_connection_failure"),
				InputArguments: []*ua.Variant{},
			},
		},
		{
			name: "securechannel_failure",
			req: &ua.CallMethodRequest{
				ObjectID:       ua.NewStringNodeID(2, "simulations"),
				MethodID:       ua.NewStringNodeID(2, "simulate_securechannel_failure"),
				InputArguments: []*ua.Variant{},
			},
		},
		{
			name: "session_failure",
			req: &ua.CallMethodRequest{
				ObjectID:       ua.NewStringNodeID(2, "simulations"),
				MethodID:       ua.NewStringNodeID(2, "simulate_session_failure"),
				InputArguments: []*ua.Variant{},
			},
		},
		{
			name: "subscription_failure",
			req: &ua.CallMethodRequest{
				ObjectID:       ua.NewStringNodeID(2, "simulations"),
				MethodID:       ua.NewStringNodeID(2, "simulate_subscription_failure"),
				InputArguments: []*ua.Variant{},
			},
		},
	}

	ch := make(chan *monitor.DataChangeMessage, 5)
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()

	sub, err := m.ChanSubscribe(
		sctx,
		&opcua.SubscriptionParameters{Interval: opcua.DefaultSubscriptionInterval},
		ch,
		currentTimeNodeID,
	)
	require.NoError(t, err, "ChanSubscribe failed")
	defer sub.Unsubscribe(ctx)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {

			select {
			case <-time.After(reconnectionTimeout):
				require.Fail(t, "Timeout reached, no value arrived before the failure was triggered")
			case msg := <-ch:
				require.NoError(t, msg.Error, "No error expected for first value")
			}

			// drop state changes left over from the previous subtest
			select {
			case <-downC:
			default:
			}

			go c.Call(ctx, tt.req)

			select {
			case <-time.After(disconnectTimeout):
				require.Fail(t, "Timeout reached, the connection did not go down as expected")
			case <-downC:
			}

			// A notification already in flight when the channel failed can still
			// arrive. Wait for the reconnect before taking the next value, so the
			// value comes from the restored subscription.
			require.Eventually(t, func() bool { return c.State() == opcua.Connected },
				reconnectionTimeout, 10*time.Millisecond, "Timeout reached, reconnection failed")

			// empty out the channel
			for len(ch) > 0 {
				<-ch
			}

			select {
			case <-time.After(reconnectionTimeout):
				require.Fail(t, "Timeout reached, no value after the reconnect")
			case msg := <-ch:
				require.NoError(t, msg.Error)
			}
		})
	}
}
