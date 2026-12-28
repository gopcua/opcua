//go:build integration
// +build integration

// Copyright 2018-2026 opcua authors. All rights reserved.
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file.

package uatest2

// Red-first regression test for the advisory GHSA-f4c2-pgq2-g885's
// blast-radius claim, following security_conformance_test.go's
// convention: the clause is quoted verbatim so the expected behavior is
// reviewable against the test body without opening the specification.
// It replaces the verification PoC
// sessionless_read_write_browse_test.go's NodeNameSpace arms, whose
// measurements it keeps; the knownBug mechanism it uses is the one
// tests/README.md describes.
//
// The clause: OPC 10000-4 §7.38.2 Table 178 names the fault a request
// owes the server when its AuthenticationToken names no session it
// minted:
//
//	"Bad_SessionIdInvalid The Session id is not valid."
//
// A sessionless request names no valid session id whatever node it
// addresses, so the refusal is owed before any property of the node it
// names is consulted. The reporters' evidence this test keeps measured:
// today the static AccessLevel bits still fire under a token the server
// never issued - a protected node answers Bad_UserAccessDenied - while a
// node without restrictions is read and written outright; the
// access-level check exists, and the session gate is what is missing in
// front of it.
//
// What this verifies: a sessionless Read and Write of a NodeNameSpace
// node are rejected with Bad_SessionIdInvalid whether the node is open
// (no AccessLevel attributes: global access) or protected
// (AccessLevel 0), over the same SignAndEncrypt channel and with the
// same unknown token TestSessionlessReadWriteBrowseWithAnUnknownToken_
// Part4_7382 drives.
//
// What this does NOT verify: the access-level check's own behaviour
// through a real session - read_test.go's TestReadPerms holds that
// half. The gate-before-AccessLevel order the demanded status rests on
// stands: open62541 checks the session before the node is consulted
// (processRequest -> getBoundSession, ua_services.c), and
// UA-.NETStandard validates the request first (ValidateRequest,
// SessionManager.cs), so both reference stacks fault the session
// before the access level.
//
// No reference stack has been read for this behaviour. The reporters'
// own measurement of gopcua is the defect's evidence, and this test
// keeps it measured on every run.
//
// The fixture and the sessionless senders are the ones
// sessionless_read_write_browse_with_an_unknown_token_test.go owns.

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gopcua/opcua/ua"
)

func TestSessionlessAccessIsRefusedBeforeTheAccessLevelCheck_Part4_7382(t *testing.T) {
	_, addr, _, nns := sessionlessTestServer(t)
	c, _ := sessionlessAttackerDial(t, addr)

	openID := ua.NewStringNodeID(nns.ID(), "open")
	protectedID := ua.NewStringNodeID(nns.ID(), "protected")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// demand scores one sessionless request the caller has already sent:
	// a served request is the misbehaviour, Bad_SessionIdInvalid is the
	// owed answer, and anything else is a wrong answer.
	demand := func(t *testing.T, what, served string, err error) {
		t.Helper()
		switch {
		case err == nil:
			t.Errorf("%s was served, not rejected with Bad_SessionIdInvalid: %s",
				what, served)
		case !errors.Is(err, ua.StatusBadSessionIDInvalid):
			t.Errorf("%s was answered with %v, not Bad_SessionIdInvalid", what, err)
		default:
			t.Logf("%s was rejected with Bad_SessionIdInvalid", what)
		}
	}

	t.Run("the open node is not readable or writable sessionless", func(t *testing.T) {
		dv, err := sessionlessRead(ctx, t, c, openID)
		served := "the read was served"
		if dv != nil {
			served = fmt.Sprintf("the read was served: %s came back", sessionlessValue(dv))
		}
		demand(t, "the sessionless Read of the open node", served, err)

		_, werr := sessionlessWrite(ctx, t, c, openID, int32(7))
		demand(t, "the sessionless Write of the open node",
			"the write was served: the node now holds the written value", werr)
	})

	t.Run("the protected node is refused before its AccessLevel is consulted", func(t *testing.T) {
		// A request that reached the handler would be denied by the
		// static bits: the served line carries the per-node status as
		// the evidence that the access-level check fired and the gate
		// did not.
		dv, err := sessionlessRead(ctx, t, c, protectedID)
		served := fmt.Sprintf("the read reached the access-level check and was answered %v",
			sessionlessNodeStatus(dv))
		demand(t, "the sessionless Read of the AccessLevel 0 node", served, err)

		status, werr := sessionlessWrite(ctx, t, c, protectedID, int32(1))
		demand(t, "the sessionless Write of the AccessLevel 0 node",
			fmt.Sprintf("the write reached the access-level check and was answered %v", status),
			werr)
	})
}
