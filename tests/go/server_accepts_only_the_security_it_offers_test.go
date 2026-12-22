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
// A server accepts an OpenSecureChannel only with the SecurityPolicy and
// SecurityMode of one of the endpoints it offers. OPC 10000-6 v1.05 §6.7.4:
//
//	"The Server shall return an error response as described in OPC 10000-4
//	 if there are any errors with the parameters specified by the Client."
//
// OPC 10000-4 v1.05 §5.6.2.3 Table 12 names the answer for each security
// parameter:
//
//	"Bad_SecurityModeRejected The security mode does not meet the
//	 requirements set by the server."
//	"Bad_SecurityPolicyRejected The security policy does not meet the
//	 requirements set by the Server."
//
// The requirements are the endpoints the server advertises: each
// EndpointDescription carries the SecurityMode and SecurityPolicyURI the
// channel must be opened with (OPC 10000-4 §7.14), so a server enabled with
// Basic256Sha256/SignAndEncrypt offers exactly that pair and none other.
//
// What this verifies: a server enabled with only
// Basic256Sha256/SignAndEncrypt refuses a client that opens the channel
// with Basic256Sha256/Sign, and refuses a None/None client at the session:
// the None OpenSecureChannel itself it answers, for discovery only (see
// TestDiscoveryChannelOfASecureOnlyServer_Part4_554). A matching
// SignAndEncrypt client is served, and a server that also offers None
// still serves a None client. A refused client fails to connect, or
// connects and then fails its first read; a served client reads
// Server_NamespaceArray.
//
// What this does NOT verify: the status the server answers a refused
// OpenSecureChannel with. A refused OpenSecureChannel closes the
// connection silently, so a refused client times out waiting for the
// OpenSecureChannel response; the row pins only that the channel is
// refused and cannot be used, not the transport Error message a separate
// change answers with. The status of the per-service refusal on a None
// channel is pinned by TestDiscoveryChannelOfASecureOnlyServer_Part4_554.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
)

func TestServerAcceptsOnlyOfferedSecurity_Part4_562(t *testing.T) {
	srvCert, srvKey := genSelfSignedCert(t, "urn:gopcua:conformance:server")
	cliCert, cliKey := genSelfSignedCert(t, "urn:gopcua:conformance:client")
	portSignAndEncryptOnly := freeLocalhostPort(t)

	signAndEncryptOnly := server.New(
		server.EnableSecurity("Basic256Sha256", ua.MessageSecurityModeSignAndEncrypt),
		server.EnableAuthMode(ua.UserTokenTypeAnonymous),
		server.EndPoint("localhost", portSignAndEncryptOnly),
		server.PrivateKey(srvKey),
		server.Certificate(srvCert),
	)
	require.NoError(t, signAndEncryptOnly.Start(context.Background()))
	defer signAndEncryptOnly.Close()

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

	// refused reports the error of opening a client against addr and
	// reading Server_NamespaceArray on it: the client must fail one of the
	// two, and the error says which.
	refused := func(t *testing.T, addr string, opts ...opcua.Option) error {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		c, err := opcua.NewClient(addr, opts...)
		require.NoError(t, err)
		if err := c.Connect(ctx); err != nil {
			return err
		}
		defer c.Close(ctx)
		_, err = c.NamespaceArray(ctx)
		return err
	}

	// served asserts the client connects and reads Server_NamespaceArray.
	served := func(t *testing.T, addr string, opts ...opcua.Option) {
		t.Helper()
		require.NoError(t, refused(t, addr, opts...), "client must connect and read")
	}

	// A refused client waits for an OpenSecureChannel response that never
	// comes, so give it a short request timeout instead of the 10s default.
	noneClient := []opcua.Option{
		opcua.SecurityPolicy("None"),
		opcua.SecurityMode(ua.MessageSecurityModeNone),
		opcua.AuthAnonymous(),
		opcua.RequestTimeout(3 * time.Second),
	}
	signClient := []opcua.Option{
		opcua.SecurityPolicy("Basic256Sha256"),
		opcua.SecurityMode(ua.MessageSecurityModeSign),
		opcua.Certificate(cliCert),
		opcua.PrivateKey(cliKey),
		opcua.RemoteCertificate(srvCert),
		opcua.AuthAnonymous(),
		opcua.RequestTimeout(3 * time.Second),
	}
	signAndEncryptClient := []opcua.Option{
		opcua.SecurityPolicy("Basic256Sha256"),
		opcua.SecurityMode(ua.MessageSecurityModeSignAndEncrypt),
		opcua.Certificate(cliCert),
		opcua.PrivateKey(cliKey),
		opcua.RemoteCertificate(srvCert),
		opcua.AuthAnonymous(),
	}

	sAndEOnlyAddr := fmt.Sprintf("opc.tcp://localhost:%d", portSignAndEncryptOnly)
	withNoneAddr := fmt.Sprintf("opc.tcp://localhost:%d", portWithNone)

	t.Run("None client refused a session by a SignAndEncrypt-only server", func(t *testing.T) {
		// The None channel opens — it is the discovery channel — but
		// the session on it is refused, so Connect fails.
		require.Error(t, refused(t, sAndEOnlyAddr, noneClient...), "a None client must not be able to connect and read")
	})
	t.Run("Sign client refused by a SignAndEncrypt-only server", func(t *testing.T) {
		require.Error(t, refused(t, sAndEOnlyAddr, signClient...), "a Sign client must not be able to connect and read")
	})
	t.Run("SignAndEncrypt client served by a SignAndEncrypt-only server", func(t *testing.T) {
		served(t, sAndEOnlyAddr, signAndEncryptClient...)
	})
	t.Run("None client served by a server that offers None", func(t *testing.T) {
		served(t, withNoneAddr, noneClient...)
	})
}
