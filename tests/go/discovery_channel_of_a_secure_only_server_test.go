//go:build integration
// +build integration

// Copyright 2018-2026 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package uatest2

// Conformance regression test, following security_conformance_test.go's
// convention: the clause is quoted verbatim so the expected behavior is
// reviewable against the test body without opening the specification.
//
// Discovery works on every server, secure-only ones included, because it
// runs without message security; server/service_handlers.go cites the
// OPC 10000-4 clause that requires it. So a server always answers a
// SecurityPolicy None / SecurityMode None OpenSecureChannel, even when
// none of its endpoints offers that pair.
// When it does not, the channel serves the discovery services only; every
// other service on it is refused with Bad_SecurityModeInsufficient, which
// OPC 10000-4 §7.38.2 names exactly for that case:
//
//	"Bad_SecurityModeInsufficient The SecurityPolicy and/or
//	 MessageSecurityMode do not match the Server requirements to complete
//	 the operation."
//
// What this verifies: a None client runs GetEndpoints and FindServers
// against a SignAndEncrypt-only server; the same client's CreateSession
// (Connect) and a Read on that channel are refused with
// Bad_SecurityModeInsufficient; and a server that enables the None pair
// still serves everything over None.
//
// What this does NOT verify: FindServersOnNetwork, which the server
// answers Bad_ServiceUnsupported regardless of the channel
// (server/discovery_service.go).

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
)

func TestDiscoveryChannelOfASecureOnlyServer_Part4_554(t *testing.T) {
	srvCert, srvKey := genSelfSignedCert(t, "urn:gopcua:conformance:server")
	portSecureOnly := freeLocalhostPort(t)

	secureOnly := server.New(
		server.EnableSecurity("Basic256Sha256", ua.MessageSecurityModeSignAndEncrypt),
		server.EnableAuthMode(ua.UserTokenTypeAnonymous),
		server.EndPoint("localhost", portSecureOnly),
		server.PrivateKey(srvKey),
		server.Certificate(srvCert),
	)
	require.NoError(t, secureOnly.Start(context.Background()))
	defer secureOnly.Close()

	// Picked after the first server binds its port, so the two differ.
	portWithNone := freeLocalhostPort(t)
	withNone := server.New(
		server.EnableSecurity("None", ua.MessageSecurityModeNone),
		server.EnableSecurity("Basic256Sha256", ua.MessageSecurityModeSignAndEncrypt),
		server.EnableAuthMode(ua.UserTokenTypeAnonymous),
		server.EndPoint("localhost", portWithNone),
		server.PrivateKey(srvKey),
		server.Certificate(srvCert),
	)
	require.NoError(t, withNone.Start(context.Background()))
	defer withNone.Close()

	secureOnlyAddr := fmt.Sprintf("opc.tcp://localhost:%d", portSecureOnly)
	withNoneAddr := fmt.Sprintf("opc.tcp://localhost:%d", portWithNone)

	// A None client: it opens the unsecured channel discovery runs over.
	noneClient := func(t *testing.T, addr string) *opcua.Client {
		t.Helper()
		c, err := opcua.NewClient(addr,
			opcua.SecurityPolicy("None"),
			opcua.SecurityMode(ua.MessageSecurityModeNone),
			opcua.AuthAnonymous(),
			opcua.AutoReconnect(false),
			opcua.RequestTimeout(20*time.Second),
		)
		require.NoError(t, err)
		return c
	}

	t.Run("discovery over None works on a secure-only server", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		c := noneClient(t, secureOnlyAddr)

		// The channel the server does not offer as an endpoint opens
		// anyway: discovery must work without message security.
		require.NoError(t, c.Dial(ctx))
		defer c.Close(ctx)

		eps, err := c.GetEndpoints(ctx)
		require.NoError(t, err, "GetEndpoints must answer over the None channel")
		require.NotEmpty(t, eps.Endpoints)
		require.Equal(t, "http://opcfoundation.org/UA/SecurityPolicy#Basic256Sha256", eps.Endpoints[0].SecurityPolicyURI)
		require.Equal(t, ua.MessageSecurityModeSignAndEncrypt, eps.Endpoints[0].SecurityMode)

		servers, err := c.FindServers(ctx)
		require.NoError(t, err, "FindServers must answer over the None channel")
		require.NotEmpty(t, servers.Servers)
	})

	t.Run("CreateSession refused on the discovery channel", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		c := noneClient(t, secureOnlyAddr)

		// Connect opens the None channel, then runs CreateSession,
		// which the server refuses: the None pair is not an endpoint
		// it offers.
		err := c.Connect(ctx)
		require.Error(t, err, "a None client must not get a session on a secure-only server")
		require.True(t, errors.Is(err, ua.StatusBadSecurityModeInsufficient), "want Bad_SecurityModeInsufficient, got %v", err)
	})

	t.Run("Read never succeeds on the discovery channel", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		c := noneClient(t, secureOnlyAddr)
		require.NoError(t, c.Dial(ctx))
		defer c.Close(ctx)

		req := &ua.ReadRequest{NodesToRead: []*ua.ReadValueID{{
			NodeID:      ua.NewStringNodeID(0, "Server_NamespaceArray"),
			AttributeID: ua.AttributeIDValue,
		}}}
		_, err := c.Read(ctx, req)
		require.Error(t, err, "a Read must not succeed on the discovery channel")
		require.True(t, errors.Is(err, ua.StatusBadSecurityModeInsufficient), "want Bad_SecurityModeInsufficient, got %v", err)

		// The refusal costs the channel nothing: discovery still answers.
		_, err = c.GetEndpoints(ctx)
		require.NoError(t, err, "GetEndpoints must still answer after a refused Read")
	})

	t.Run("a server that enables None serves everything over None", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		c := noneClient(t, withNoneAddr)

		// The None pair is an endpoint this server offers, so the None
		// channel is a full channel: session, reads and all.
		require.NoError(t, c.Connect(ctx))
		defer c.Close(ctx)

		_, err := c.NamespaceArray(ctx)
		require.NoError(t, err, "a None client must be fully served when the server offers None")
	})
}
