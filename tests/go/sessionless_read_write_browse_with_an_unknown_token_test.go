//go:build integration
// +build integration

// Copyright 2018-2026 opcua authors. All rights reserved.
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file.

package uatest2

// Red-first regression test for the advisory GHSA-f4c2-pgq2-g885
// ("Server-side Read, Write and Browse do not require a valid session"),
// following security_conformance_test.go's convention: the clauses are
// quoted verbatim so the expected behavior is reviewable against the
// test body without opening the specification. It replaces the
// verification PoC sessionless_read_write_browse_test.go, whose
// measurements it keeps; the knownBug mechanism it uses is the one
// tests/README.md describes.
//
// The server under test is the production server configured the way the
// reporters configured it: a Basic256Sha256/SignAndEncrypt-only endpoint
// with EnableAuthMode(UserTokenTypeUserName). The client mints a fresh
// self-signed certificate no server ever trusted, opens the secure
// channel with Dial - no CreateSession, no ActivateSession - and then
// sends raw service requests whose RequestHeader.AuthenticationToken is
// i=3735928559 (0xdeadbeef), a token the server never issued.
//
// The clauses: OPC 10000-4 v1.05 §5.7.2.1:
//
//	"The Session created with this Service shall not be used until the
//	 Client calls the ActivateSession Service and proves possession of
//	 its ApplicationInstanceCertificate and any user identity token
//	 that it provided."
//
// and OPC 10000-4 §5.7.3.1:
//
//	"This Service request shall be issued by the Client before it
//	 issues any Service request other than CloseSession after
//	 CreateSession."
//
// Read, Write and Browse are each "any Service request other than
// CloseSession", so a channel that never ran CreateSession may not be
// served them, and the fault OPC 10000-4 §7.38.2 Table 178 names for a
// session id the server never minted is:
//
//	"Bad_SessionIdInvalid The Session id is not valid."
//
// What this verifies: a sessionless Read, Write and Browse over the
// real SignAndEncrypt channel are all rejected with Bad_SessionIdInvalid,
// and a sessionless Write that is rejected changes nothing. The
// CreateSubscription arm is the control: the same token on the same
// channel is already rejected today (server/subscription_service.go
// CreateSubscription looks the session up and answers
// Bad_SessionIdInvalid), and the fix must keep that answer.
//
// What this does NOT verify: the wire bytes (both peers are gopcua, so
// the checks score delivery and the status codes, not bytes); the
// never-activated token class and the remaining session-gated services,
// which tests/server holds row by row; and the None-channel context of
// the original PoC, which TestDiscoveryChannelOfASecureOnlyServer_
// Part4_554 already pins (a sessionless Read on the discovery channel of
// a secure-only server is refused with Bad_SecurityModeInsufficient).
//
// No reference stack has been read for this behaviour. The reporters'
// own measurement of gopcua is the defect's evidence, and this test
// keeps it measured on every run.

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/server/attrs"
	"github.com/gopcua/opcua/ua"
)

// unknownToken is an AuthenticationToken the server never issued.
// 0xdeadbeef = i=3735928559, the token the reporters used.
var unknownToken = ua.NewNumericNodeID(0, 0xdeadbeef)

// forwardingLogger forwards the server's logs to the test log.
type forwardingLogger struct{ t *testing.T }

func (l forwardingLogger) log(level, msg string, args ...any) {
	l.t.Logf("[srv %s] %s", level, fmt.Sprintf(msg, args...))
}
func (l forwardingLogger) Debug(msg string, args ...any) { l.log("DEBUG", msg, args...) }
func (l forwardingLogger) Error(msg string, args ...any) { l.log("ERROR", msg, args...) }
func (l forwardingLogger) Info(msg string, args ...any)  { l.log("INFO", msg, args...) }
func (l forwardingLogger) Warn(msg string, args ...any)  { l.log("WARN", msg, args...) }

// sessionlessTestServer starts the production server on a free port,
// configured like the reporters' PoCs: Basic256Sha256 SignAndEncrypt
// only, EnableAuthMode(UserName). It returns the server, its address, a
// Map namespace with a "secret" and a "writeTarget" value, and a Node
// namespace with an "open" node (no AccessLevel attributes: global
// access) and a "protected" node (AccessLevel 0) - the fixture
// sessionless_access_is_refused_before_the_access_level_check_test.go
// shares.
func sessionlessTestServer(t *testing.T) (*server.Server, string, *server.MapNamespace, *server.NodeNameSpace) {
	t.Helper()

	srvCert, srvKey := genSelfSignedCert(t, "urn:gopcua:conformance:server")
	port := freeLocalhostPort(t)

	srv := server.New(
		server.Certificate(srvCert),
		server.PrivateKey(srvKey),
		server.EnableSecurity("Basic256Sha256", ua.MessageSecurityModeSignAndEncrypt),
		server.EnableAuthMode(ua.UserTokenTypeUserName),
		server.EndPoint("localhost", port),
		server.SetLogger(forwardingLogger{t}),
	)
	require.NoError(t, srv.Start(context.Background()))
	t.Cleanup(func() { _ = srv.Close() })

	mns := server.NewMapNamespace(srv, "poc")
	mns.Mu.Lock()
	mns.Data["secret"] = "initial-value"
	mns.Data["writeTarget"] = "initial"
	mns.Mu.Unlock()

	nns := server.NewNodeNameSpace(srv, "pocnodes")
	open := nns.AddNewVariableStringNode("open", int32(5))
	nns.Objects().AddRef(open, id.HasComponent, true)
	protected := server.NewNode(
		ua.NewStringNodeID(nns.ID(), "protected"),
		map[ua.AttributeID]*ua.DataValue{
			ua.AttributeIDAccessLevel:     server.DataValueFromValue(byte(ua.AccessLevelTypeNone)),
			ua.AttributeIDUserAccessLevel: server.DataValueFromValue(byte(ua.AccessLevelTypeNone)),
			ua.AttributeIDBrowseName:      server.DataValueFromValue(attrs.BrowseName("protected")),
			ua.AttributeIDNodeClass:       server.DataValueFromValue(uint32(ua.NodeClassVariable)),
		},
		nil,
		func() *ua.DataValue { return server.DataValueFromValue(int32(9)) },
	)
	nns.AddNode(protected)

	addr := fmt.Sprintf("opc.tcp://localhost:%d", port)

	// Wait until the server answers discovery.
	deadline := time.Now().Add(15 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, err := opcua.GetEndpoints(ctx, addr)
		cancel()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server at %s never answered discovery: %v", addr, err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	return srv, addr, mns, nns
}

// sessionlessAttackerDial mints a fresh self-signed client certificate
// no server ever trusted, discovers the Basic256Sha256 SignAndEncrypt
// endpoint, and opens the secure channel with Dial: no session is
// created or activated.
func sessionlessAttackerDial(t *testing.T, addr string) (*opcua.Client, *ua.EndpointDescription) {
	t.Helper()

	cliCert, cliKey := genSelfSignedCert(t, "urn:gopcua:conformance:client")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	eps, err := opcua.GetEndpoints(ctx, addr)
	require.NoError(t, err)

	var ep *ua.EndpointDescription
	for _, e := range eps {
		if e.SecurityPolicyURI == ua.SecurityPolicyURIBasic256Sha256 &&
			e.SecurityMode == ua.MessageSecurityModeSignAndEncrypt {
			ep = e
			break
		}
	}
	require.NotNil(t, ep, "no Basic256Sha256/SignAndEncrypt endpoint advertised")

	c, err := opcua.NewClient(addr,
		opcua.SecurityFromEndpoint(ep, ua.UserTokenTypeUserName),
		opcua.Certificate(cliCert),
		opcua.PrivateKey(cliKey),
		opcua.AutoReconnect(false),
	)
	require.NoError(t, err)
	require.NoError(t, c.Dial(ctx), "Dial must open the SignAndEncrypt channel")
	t.Cleanup(func() { _ = c.Close(ctx) })

	// The channel really is the secured one: this is not the None
	// discovery channel.
	require.True(t, c.SecureChannel().HasMessageSecurity(),
		"the attacker's channel must be the SignAndEncrypt channel")

	return c, ep
}

// The sessionless senders: each sends one service request whose
// AuthenticationToken is unknownToken, over the channel only (no
// session). A ServiceFault arrives as both the handler's response and
// SendRequest's error (uasc/secure_channel.go handleResponse), so a
// rejected request comes back as an error carrying Bad_SessionIdInvalid
// and a served one as its value.

// sessionlessRead sends one Read whose AuthenticationToken is unknownToken
// and returns the first result - or nil and the error the request came
// back with.
func sessionlessRead(ctx context.Context, t *testing.T, c *opcua.Client, node *ua.NodeID) (*ua.DataValue, error) {
	t.Helper()
	var dv *ua.DataValue
	err := c.SecureChannel().SendRequest(ctx,
		&ua.ReadRequest{
			NodesToRead: []*ua.ReadValueID{{
				NodeID:      node,
				AttributeID: ua.AttributeIDValue,
			}},
		},
		unknownToken,
		func(r ua.Response) error {
			res, ok := r.(*ua.ReadResponse)
			if !ok {
				return fmt.Errorf("unexpected response %T", r)
			}
			if len(res.Results) > 0 {
				dv = res.Results[0]
			}
			return nil
		})
	return dv, err
}

// sessionlessWrite sends one Write whose AuthenticationToken is
// unknownToken and returns the first per-node status - or the error the
// request came back with, which is what a rejected write is.
func sessionlessWrite(ctx context.Context, t *testing.T, c *opcua.Client, node *ua.NodeID, v any) (ua.StatusCode, error) {
	t.Helper()
	var status ua.StatusCode = ua.StatusBad
	err := c.SecureChannel().SendRequest(ctx,
		&ua.WriteRequest{
			NodesToWrite: []*ua.WriteValue{{
				NodeID:      node,
				AttributeID: ua.AttributeIDValue,
				Value: &ua.DataValue{
					EncodingMask: ua.DataValueValue,
					Value:        ua.MustVariant(v),
				},
			}},
		},
		unknownToken,
		func(r ua.Response) error {
			res, ok := r.(*ua.WriteResponse)
			if !ok {
				return fmt.Errorf("unexpected response %T", r)
			}
			if len(res.Results) > 0 {
				status = res.Results[0]
			}
			return nil
		})
	return status, err
}

// sessionlessBrowse sends one Browse whose AuthenticationToken is
// unknownToken and returns the first result - or nil and the error the
// request came back with.
func sessionlessBrowse(ctx context.Context, t *testing.T, c *opcua.Client, node *ua.NodeID) (*ua.BrowseResult, error) {
	t.Helper()
	var result *ua.BrowseResult
	err := c.SecureChannel().SendRequest(ctx,
		&ua.BrowseRequest{
			View: &ua.ViewDescription{
				ViewID: ua.NewTwoByteNodeID(0),
			},
			NodesToBrowse: []*ua.BrowseDescription{{
				NodeID:          node,
				BrowseDirection: ua.BrowseDirectionForward,
				ReferenceTypeID: ua.NewNumericNodeID(0, 0), // any
				ResultMask:      63,
			}},
		},
		unknownToken,
		func(r ua.Response) error {
			res, ok := r.(*ua.BrowseResponse)
			if !ok {
				return fmt.Errorf("unexpected response %T", r)
			}
			if len(res.Results) > 0 {
				result = res.Results[0]
			}
			return nil
		})
	return result, err
}

// sessionlessValue renders the value a served Read carried, for the
// failure line: "" when the answer carried nothing.
func sessionlessValue(dv *ua.DataValue) string {
	if dv == nil || dv.Value == nil {
		return ""
	}
	return fmt.Sprintf("%v", dv.Value.Value())
}

// sessionlessNodeStatus renders the per-node status a served request
// carried, for the failure line: 0 when the answer carried nothing.
func sessionlessNodeStatus(dv *ua.DataValue) ua.StatusCode {
	if dv == nil {
		return 0
	}
	return dv.Status
}

func TestSessionlessReadWriteBrowseWithAnUnknownToken_Part4_7382(t *testing.T) {
	_, addr, mns, _ := sessionlessTestServer(t)
	c, _ := sessionlessAttackerDial(t, addr)

	secretID := ua.NewStringNodeID(mns.ID(), "secret")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	t.Run("Read is rejected with Bad_SessionIdInvalid", func(t *testing.T) {
		dv, err := sessionlessRead(ctx, t, c, secretID)
		switch {
		case err == nil:
			t.Errorf("the sessionless Read was served (%q came back), not rejected "+
				"with Bad_SessionIdInvalid", sessionlessValue(dv))
		case !errors.Is(err, ua.StatusBadSessionIDInvalid):
			t.Errorf("the sessionless Read was answered with %v, not Bad_SessionIdInvalid", err)
		default:
			t.Log("the sessionless Read was rejected with Bad_SessionIdInvalid")
		}
	})

	t.Run("Write is rejected with Bad_SessionIdInvalid and changes nothing", func(t *testing.T) {
		_, err := sessionlessWrite(ctx, t, c, secretID, "owned-by-unauthenticated-client")
		switch {
		case err == nil:
			t.Errorf("the sessionless Write was served (the stored value is now %v), "+
				"not rejected with Bad_SessionIdInvalid", mns.GetValue("secret"))
		case !errors.Is(err, ua.StatusBadSessionIDInvalid):
			t.Errorf("the sessionless Write was answered with %v, not Bad_SessionIdInvalid", err)
		default:
			if got := mns.GetValue("secret"); got != "initial-value" {
				t.Errorf("the sessionless Write was rejected with Bad_SessionIdInvalid "+
					"but the stored value is %v: a rejected write must change nothing", got)
				return
			}
			t.Log("the sessionless Write was rejected with Bad_SessionIdInvalid and " +
				"changed nothing")
		}
	})

	t.Run("Browse is rejected with Bad_SessionIdInvalid", func(t *testing.T) {
		for _, browse := range []struct {
			name string
			node *ua.NodeID
		}{
			{"the map namespace's ObjectsFolder", ua.NewNumericNodeID(mns.ID(), id.ObjectsFolder)},
			{"namespace 0's ObjectsFolder", ua.NewNumericNodeID(0, id.ObjectsFolder)},
		} {
			_, err := sessionlessBrowse(ctx, t, c, browse.node)
			switch {
			case err == nil:
				t.Errorf("the sessionless Browse of %s was served, not rejected with "+
					"Bad_SessionIdInvalid", browse.name)
			case !errors.Is(err, ua.StatusBadSessionIDInvalid):
				t.Errorf("the sessionless Browse of %s was answered with %v, not "+
					"Bad_SessionIdInvalid", browse.name, err)
			default:
				t.Logf("%s was rejected with Bad_SessionIdInvalid",
					browse.name)
			}
		}
	})

	t.Run("CONTROL CreateSubscription with the same token is rejected", func(t *testing.T) {
		err := c.SecureChannel().SendRequest(ctx,
			&ua.CreateSubscriptionRequest{
				RequestedPublishingInterval: 1000,
				RequestedLifetimeCount:      60,
				RequestedMaxKeepAliveCount:  20,
			},
			unknownToken,
			func(r ua.Response) error { return nil })
		require.Error(t, err, "the session-gated sibling must reject the unknown token")
		require.True(t, errors.Is(err, ua.StatusBadSessionIDInvalid),
			"want Bad_SessionIdInvalid, got %v", err)
	})
}
