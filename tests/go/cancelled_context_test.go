//go:build integration
// +build integration

// Copyright 2018-2026 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package uatest2

// A read whose context is already cancelled returns context.Canceled and
// leaves the channel usable: the next read succeeds and the client stays
// connected.

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
)

func TestCancelledContextDoesNotBreakNextRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	endpoint := startNoneServer(t)

	c, err := opcua.NewClient(endpoint, opcua.SecurityMode(ua.MessageSecurityModeNone))
	require.NoError(t, err)

	require.NoError(t, c.Connect(ctx))
	defer c.Close(ctx)

	node := c.Node(ua.NewNumericNodeID(0, id.Server_ServerStatus_CurrentTime))

	_, err = node.Value(ctx)
	require.NoError(t, err)

	cancelled, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	cancelReq()
	_, err = node.Value(cancelled)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, opcua.Connected, c.State())

	// A few seconds is enough for a healthy read and shorter than the
	// client's reconnect interval, so a gap that stalls the channel fails
	// here instead of being hidden by a reconnect.
	short, stop := context.WithTimeout(context.Background(), 4*time.Second)
	defer stop()
	_, err = node.Value(short)
	require.NoError(t, err)
	require.Equal(t, opcua.Connected, c.State())
}

// startNoneServer listens on a kernel-assigned port. server.New fixes the
// address from its first endpoint, so a port taken between the probe and
// Start is retried on a fresh one.
func startNoneServer(t *testing.T) string {
	t.Helper()

	const attempts = 5
	for range attempts {
		port, err := freeTCPPort()
		require.NoError(t, err)

		srv := server.New(
			server.EndPoint("127.0.0.1", port),
			server.EnableSecurity("None", ua.MessageSecurityModeNone),
			server.EnableAuthMode(ua.UserTokenTypeAnonymous),
		)
		if err := srv.Start(context.Background()); err != nil {
			t.Logf("server did not start on port %d, retrying: %v", port, err)
			continue
		}
		t.Cleanup(func() { _ = srv.Close() })
		return fmt.Sprintf("opc.tcp://127.0.0.1:%d", port)
	}

	t.Fatal("no free port survived long enough to start the server")
	return ""
}

func freeTCPPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		return 0, err
	}
	return port, nil
}
