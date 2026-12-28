//go:build integration
// +build integration

package uatest2

import (
	"context"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

// TestWrongTypedWriteDoesNotPoisonASecondClient_Part4_Write holds the whole
// chain: one client writes a wrong-typed BrowseName through the ordinary
// Write service, the server refuses the write, and a second, independent
// client then reads the same node's BrowseName through the Node accessor
// and gets the name the node was built with.
//
// OPC 10000-4 v1.05 §5.11.4.2 Table 53 (Write Service Parameters), on
// the value a write carries: "A Server shall return a Bad_TypeMismatch
// error if the data type of the written value is not the same type or
// subtype of the Attribute's DataType." Bad_TypeMismatch is defined by
// §7.38.2's Table 179: "The value supplied for the attribute is not of the
// same type as the attribute's value" - the wording this repo's own
// ua/status_gen.go carries verbatim on StatusBadTypeMismatch. The
// citations were fetched from reference.opcfoundation.org, so they are
// checkable. The client's half of the chain - that a Good answer carrying
// a wrong-typed Variant must reach the caller as an error and not a panic
// - is the same class the library has already published once:
// GHSA-j7fm-9qq8-2q35, the result-count checks (node_test.go's
// TestNodeAttributeRejectsWrongReadResults family, checkResultCount at
// client.go:1492), which hardened the Read answer's length. The root
// package's node_accessors_reject_a_malformed_read_answer_test.go holds
// that half for these five accessors; this row holds the server's refusal
// that keeps the malformed answer from ever being sent.
//
// gopcua did not pass this row on the tree this suite was written against
// (measured 2026-12-23, by the triage probe this row was adapted from):
// the write of a wrong-typed BrowseName to an ordinary node namespace the
// app had added was answered Good, the value was stored, and the second
// client's Node.BrowseName panicked its whole process in "interface
// conversion: interface {} is string, not *ua.QualifiedName". The
// node-attribute type-check fix closed it.
//
// Neighbouring rows: write_nonvalue_attribute_test.go is the accept arm -
// a well-typed non-Value write on this same server fixture is answered
// Good and stored; this row is its refusal twin on the same call path.
// write_unknown_namespace_test.go scores the same Write service's
// unknown-namespace arm. The server's own suite scores the same refusal
// without a second client in
// tests/server/wrong_typed_attribute_write_is_refused_and_not_stored_test.go
// - including the subtype decline: the fixture's nodes carry no DataType
// hierarchy, so no legal subtype stimulus exists on the in-tree server,
// and this row's stimulus, like that row's, is a cross-type-family write
// every stack refuses - and this row adds the second client the poison
// chain is named after, so a server that refused the write but left a
// poisoned value behind fails here at the read the second client makes.
//
// The row runs against the in-tree gopcua server from server.go - the
// ReadWriteVariable node, which the fixture marks writable - and the real
// gopcua client, twice: client A over the wire for the write, client B on
// its own connection for the read. See server.go and startServer().
//
// The row asserts the operation-level status of client A's write and the
// BrowseName client B reads through the Node accessor. It deliberately
// re-runs no panic: on the unfixed tree client B's accessor panic is the
// poison this row exists to keep from being stored, and the refusal
// assertion stops the row before client B ever connects if the server
// still accepts the write. It asserts nothing about the server's logs and
// scores no bytes - both facts crossed the wire through two gopcua
// codecs, so a bug symmetric on both halves is invisible to it, the same
// caveat the server suite's write-half rows carry.
//
// TODO(oss-baseline) closed: Bad_InternalError is absent from Write's
// Table 55 (Write Operation Level Result Codes), so Bad_TypeMismatch
// stands - the status Table 53 names for this case, listed among
// Table 55's operation-level codes, defined by Table 179's wording this
// repo's own ua/status_gen.go carries verbatim on StatusBadTypeMismatch.
//
// No reference stack has been read for this row;
// write_nonvalue_attribute_test.go names open62541 and UA-.NETStandard
// for the accept arm this row refuses the twin of.

func TestWrongTypedWriteDoesNotPoisonASecondClient_Part4_Write(t *testing.T) {
	ctx := context.Background()

	srv := startServer()
	defer srv.Close()

	// Wait until the server answers discovery: client A's Connect below
	// must not race the server's own startup.
	deadline := time.Now().Add(15 * time.Second)
	for {
		pctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, err := opcua.GetEndpoints(pctx, "opc.tcp://localhost:4840")
		cancel()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server at opc.tcp://localhost:4840 never answered discovery: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Client A: an ordinary client of the server, no session privileges
	// beyond the anonymous identity the fixture enables.
	a, err := opcua.NewClient("opc.tcp://localhost:4840", opcua.SecurityMode(ua.MessageSecurityModeNone))
	require.NoError(t, err, "NewClient failed")
	require.NoError(t, a.Connect(ctx), "Connect failed")
	defer a.Close(ctx)

	// ReadWriteVariable is the fixture's writable node; its BrowseName was
	// built by the server as attrs.BrowseName("ReadWriteVariable").
	target := ua.NewStringNodeID(1, "ReadWriteVariable")

	// Client A writes a BrowseName that is not a QualifiedName at all.
	wres, err := a.Write(ctx, &ua.WriteRequest{
		NodesToWrite: []*ua.WriteValue{{
			NodeID:      target,
			AttributeID: ua.AttributeIDBrowseName,
			Value: &ua.DataValue{
				EncodingMask: ua.DataValueValue,
				Status:       ua.StatusOK,
				Value:        ua.MustVariant("definitely not a QualifiedName"),
			},
		}},
	})
	require.NoError(t, err, "client A's Write failed")
	require.Len(t, wres.Results, 1, "one operation was sent")

	// The refusal: this row exists to keep client A's poison from ever
	// being stored, so the row stops before client B connects while the
	// write is not answered Bad_TypeMismatch.
	if wres.Results[0] != ua.StatusBadTypeMismatch {
		t.Errorf("the server must refuse a write whose value is not the attribute's type; "+
			"OPC 10000-4 v1.05 §5.11.4.2 Table 53: \"A Server shall return a "+
			"Bad_TypeMismatch error if the data type of the written value is not the "+
			"same type or subtype of the Attribute's DataType\", but the write was "+
			"answered %v", wres.Results[0])
		return
	}

	// Client B: a second, independent client of the same server, reading
	// the node A wrote at, through the typed accessor the poison chain
	// ends in. With the write refused, this read is an ordinary one.
	b, err := opcua.NewClient("opc.tcp://localhost:4840", opcua.SecurityMode(ua.MessageSecurityModeNone))
	require.NoError(t, err, "NewClient failed")
	require.NoError(t, b.Connect(ctx), "Connect failed")
	defer b.Close(ctx)

	bn, err := b.Node(target).BrowseName(ctx)
	require.NoError(t, err, "client B's BrowseName read must be an ordinary read")
	require.NotNil(t, bn)
	require.Equal(t, "ReadWriteVariable", bn.Name,
		"the refused write must have stored nothing; the BrowseName the node was built with must still be there")

	t.Log("the server refused client A's wrong-typed write and client B read the " +
		"name the node was built with")
}
