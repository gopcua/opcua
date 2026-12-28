//go:build conformance

// A Write of a non-Value attribute whose value is not of the attribute's
// type is refused with Bad_TypeMismatch and stores nothing.
//
// The clause is OPC 10000-4 v1.05 §5.11.4.2 Table 53 (Write Service
// Parameters), on the value the write carries: "A Server shall return a
// Bad_TypeMismatch error if the data type of the written value is not the
// same type or subtype of the Attribute's DataType." Table 55 (Write
// Operation Level Result Codes) lists Bad_TypeMismatch among the
// operation-level codes, and §7.38.2's Table 179 defines it: "The value
// supplied for the attribute is not of the same type as the attribute's
// value" - the wording this repo's own ua/status_gen.go carries verbatim
// on StatusBadTypeMismatch. The citations were fetched from
// reference.opcfoundation.org, so unlike the older rows' citations they
// are checkable. No conformance unit is named: none was read for this
// row. The clause's twin on the read side already lives in the server:
// NodeNameSpace.Attribute answers Bad_TypeMismatch when a stored DataType
// attribute cannot be normalized (server/namespace_node.go:174), and the
// TODO the fix answers is Node.SetAttribute's own (server/node.go:197:
// "probably need to do some type checking here").
//
// Neighbouring rows: setattribute_on_a_subscribed_tag_returns_test.go
// scores the same ns.SetAttribute call path - where AttributeService.Write
// lands, server/attribute_service.go:90 - accepting a well-typed Value
// write and notifying it; this row scores the same path's refusal arm,
// and a server that answered the scored write by accepting it fails here
// while passing that row's accept-half. a_panic_while_answering_a_request_
// fails_only_that_request_test.go scores the server surviving a panic in
// application code; this row scores never storing the value whose
// reading panics a client, so the panic the server must survive never
// happens. tests/go/write_nonvalue_attribute_test.go pins the accept arm
// for a well-typed non-Value write - the control arm here is that row's
// behaviour on this row's own node.
//
// The row runs against the in-tree gopcua server and a real gopcua client
// connected over the wire - the shared fixture - with a NodeNameSpace of
// the row's own added to the fixture's server through the server's public
// API, as the panic row adds its: the fixture's MapNamespace holds a map
// of values, not a node with non-Value attributes to write. See harness.go.
//
// The row asserts two facts about the scored Write: the operation-level
// status it is answered with is Bad_TypeMismatch, and the BrowseName read
// back afterwards - a raw Read, deliberately not the client's Node.BrowseName
// accessor - still answers Good with the QualifiedName the node was built
// with. A server that answers Bad_TypeMismatch but stores anyway passes
// the first and fails the second; one that stores nothing but answers
// Good fails the first. The control arm first writes a well-typed
// DisplayName to the same node: without it, a server that refused every
// non-Value write would pass the scored arm for the wrong reason, and the
// control's read-back proves the accept arm works on the node the scored
// write then mistypes. The two-operation arm then puts a wrong-typed
// BrowseName and a well-typed DisplayName in ONE Write request and
// demands per-item answers - Results[0] Bad_TypeMismatch, Results[1]
// Good, and a read-back that shows only the DisplayName changed - so a
// fix that refused the whole request cannot pass it. The row deliberately
// pins no internal layer: which of Node.SetAttribute,
// NodeNameSpace.SetAttribute (server/namespace_node.go:273) or the
// service handler refuses the write is the fix's shape, and only the
// wire answer and the stored state are this row's to score. It also
// asserts nothing about what the server logs, and scores no bytes: both
// the status and the read-back crossed the wire through two gopcua
// codecs, so a bug symmetric on both halves is invisible here, the
// caveat the write-half rows carry; the client's accessor half - that a
// Good answer carrying a wrong-typed value must not panic the reader -
// is held by the root package's unit rows and tests/go's poison-chain
// row, not here.
//
// gopcua did not pass this row on the tree this suite was written against
// (measured 2026-12-23): the wrong-typed BrowseName write was answered
// Good, and the read-back carried the written string under status Good -
// the poison the triage probe measured end to end. The node-attribute
// type-check fix closed it.
//
// TODO(oss-baseline) closed: Bad_InternalError is absent from Write's
// Table 55 (Write Operation Level Result Codes), so Bad_TypeMismatch
// stands - the status Table 53 names for this case, listed among
// Table 55's operation-level codes, defined by Table 179's wording that
// this repo's own ua/status_gen.go carries verbatim on StatusBadTypeMismatch.
//
// Declined explicitly: the "or subtype" half of Table 53's sentence. Both
// reference stacks accept subtypes, but the fixture's nodes carry no
// DataType hierarchy, so no legal subtype stimulus exists on the in-tree
// server; this row's stimulus - and the poison-chain row's - is a
// cross-type-family write every stack refuses.
//
// No reference stack has been read for the refusal arm.
// tests/go/write_nonvalue_attribute_test.go names open62541
// (copyAttributeIntoNode) and UA-.NETStandard (NodeState attribute
// writes) for the accept arm the control mirrors; the two-operation arm's
// per-item shape is open62541's Service_Write
// (ua_server_async.c:1016-1037): the operation count is checked, then
// each item is answered on its own, the response header staying Good.

package server

import (
	"context"
	"fmt"
	"testing"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
)

func TestWrongTypedAttributeWriteIsRefusedAndNotStored(t *testing.T) {
	h, teardown, why := startServerAndClient()
	defer teardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	// The row's own namespace on the fixture's server, per the header.
	ns := server.NewNodeNameSpace(h.srv, "WrongTypedWriteNS")
	target := ns.AddNewVariableNode("wrongTypedWriteTarget", int32(42))

	ctx, cancel := context.WithTimeout(context.Background(), 3*respond)
	defer cancel()

	// Control: a well-typed non-Value write on the same node is accepted
	// and stored. UpdateMask matters here: the value the server stores is
	// the value this row sent, and a LocalizedText without its mask would
	// cross the wire empty and fail the control's read-back for a reason
	// that has nothing to do with the write path.
	control := &ua.LocalizedText{Text: "displayed by the control"}
	control.UpdateMask()

	status, why := writeAttr(ctx, h.client, target.ID(), ua.AttributeIDDisplayName, ua.MustVariant(control))
	switch {
	case why != "":
		t.Fatalf("could not set the test up: %s", why)
	case status != ua.StatusOK:
		t.Errorf("gopcua's own behaviour made this run unscoreable: "+
			"the well-typed DisplayName write was answered %v, not Good, so the "+
			"refused arm below could pass for a server that refuses every non-Value write",
			status)
		return
	}
	dv, why := readAttr(ctx, h.client, target.ID(), ua.AttributeIDDisplayName)
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}
	if why := attrMismatch(ua.AttributeIDDisplayName, dv, "displayed by the control"); why != "" {
		t.Errorf("gopcua's own behaviour made this run unscoreable: "+
			"the well-typed DisplayName write was not stored: %s", why)
		return
	}

	// The scored write: BrowseName carries a string, and the attribute is
	// spec-typed QualifiedName.
	scored, why := writeAttr(ctx, h.client, target.ID(), ua.AttributeIDBrowseName,
		ua.MustVariant("definitely not a QualifiedName"))
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}
	refused := scored == ua.StatusBadTypeMismatch

	// And it stored nothing: the BrowseName is still the one the node was
	// built with.
	dv, why = readAttr(ctx, h.client, target.ID(), ua.AttributeIDBrowseName)
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}
	poison := attrMismatch(ua.AttributeIDBrowseName, dv, "wrongTypedWriteTarget")

	switch {
	case refused && poison != "":
		t.Errorf("the wrong-typed BrowseName write was refused but the attribute was "+
			"changed anyway: %s", poison)
	case !refused:
		t.Errorf("the wrong-typed BrowseName write was answered %v, not Bad_TypeMismatch; "+
			"OPC 10000-4 v1.05 §5.11.4.2 Table 53: \"A Server shall return a "+
			"Bad_TypeMismatch error if the data type of the written value is not the "+
			"same type or subtype of the Attribute's DataType\"",
			scored)
	default:
		t.Logf("the wrong-typed BrowseName write was answered Bad_TypeMismatch and the " +
			"BrowseName the node was built with was still there to read")
	}

	// The two-operation arm: a wrong-typed BrowseName and a well-typed
	// DisplayName on the same node in ONE request. The answer is per item,
	// with the response header Good - open62541's Service_Write shape
	// (ua_server_async.c:1016-1037) - so the well-typed item must be
	// served beside the refused one, and the read-back must show only the
	// DisplayName changed.
	twoOp := &ua.LocalizedText{Text: "displayed by the two-operation arm"}
	twoOp.UpdateMask()
	perItem, why := writeTwoAttrs(ctx, h.client, target.ID(),
		ua.AttributeIDBrowseName, ua.MustVariant("still not a QualifiedName"),
		ua.AttributeIDDisplayName, ua.MustVariant(twoOp))
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	switch {
	case perItem[0] == ua.StatusBadTypeMismatch && perItem[1] == ua.StatusOK:
		dvBn, rwhy := readAttr(ctx, h.client, target.ID(), ua.AttributeIDBrowseName)
		if rwhy != "" {
			t.Fatalf("could not set the test up: %s", rwhy)
		}
		dvDn, rwhy := readAttr(ctx, h.client, target.ID(), ua.AttributeIDDisplayName)
		if rwhy != "" {
			t.Fatalf("could not set the test up: %s", rwhy)
		}
		switch {
		case attrMismatch(ua.AttributeIDBrowseName, dvBn, "wrongTypedWriteTarget") != "":
			t.Errorf("the two-operation Write refused its wrong-typed BrowseName item "+
				"but the attribute was changed anyway: %s",
				attrMismatch(ua.AttributeIDBrowseName, dvBn, "wrongTypedWriteTarget"))
		case attrMismatch(ua.AttributeIDDisplayName, dvDn, "displayed by the two-operation arm") != "":
			t.Errorf("the two-operation Write's well-typed DisplayName item was answered "+
				"Good but was not stored: %s",
				attrMismatch(ua.AttributeIDDisplayName, dvDn, "displayed by the two-operation arm"))
		default:
			t.Logf("in one Write request the wrong-typed BrowseName item was answered " +
				"Bad_TypeMismatch, the well-typed DisplayName item Good, and only the " +
				"DisplayName changed")
		}
	default:
		t.Errorf("the Write of a wrong-typed BrowseName and a well-typed DisplayName in one "+
			"request was answered %v and %v, not Bad_TypeMismatch and Good per item; OPC "+
			"10000-4 v1.05 §5.11.4.2 Table 53's Bad_TypeMismatch is an operation-level "+
			"error, and Table 55 lists it among the operation-level codes",
			perItem[0], perItem[1])
	}
}

// writeAttr sends one client Write of a single attribute of node and
// returns the operation-level status the server answered with, or 0 and
// the reason the write never completed.
func writeAttr(ctx context.Context, c *opcua.Client, node *ua.NodeID, attr ua.AttributeID, v *ua.Variant) (ua.StatusCode, string) {
	resp, err := c.Write(ctx, &ua.WriteRequest{
		NodesToWrite: []*ua.WriteValue{{
			NodeID:      node,
			AttributeID: attr,
			Value: &ua.DataValue{
				EncodingMask: ua.DataValueValue,
				Status:       ua.StatusOK,
				Value:        v,
			},
		}},
	})
	if err != nil {
		return 0, fmt.Sprintf("the Write did not complete: %v", err)
	}
	if len(resp.Results) != 1 {
		return 0, fmt.Sprintf("the Write was answered with %d results for the one operation sent", len(resp.Results))
	}
	return resp.Results[0], ""
}

// writeTwoAttrs sends one client Write of two attributes of the same
// node - first with v1, then with v2 - and returns the two
// operation-level statuses the server answered with, or nil and the
// reason the write never completed. One request is the point: the answer
// is per item, and the arm that calls this scores the pair.
func writeTwoAttrs(ctx context.Context, c *opcua.Client, node *ua.NodeID, attr1 ua.AttributeID, v1 *ua.Variant, attr2 ua.AttributeID, v2 *ua.Variant) ([]ua.StatusCode, string) {
	resp, err := c.Write(ctx, &ua.WriteRequest{
		NodesToWrite: []*ua.WriteValue{
			{
				NodeID:      node,
				AttributeID: attr1,
				Value: &ua.DataValue{
					EncodingMask: ua.DataValueValue,
					Status:       ua.StatusOK,
					Value:        v1,
				},
			},
			{
				NodeID:      node,
				AttributeID: attr2,
				Value: &ua.DataValue{
					EncodingMask: ua.DataValueValue,
					Status:       ua.StatusOK,
					Value:        v2,
				},
			},
		},
	})
	if err != nil {
		return nil, fmt.Sprintf("the Write did not complete: %v", err)
	}
	if len(resp.Results) != 2 {
		return nil, fmt.Sprintf("the Write was answered with %d results for the two operations sent", len(resp.Results))
	}
	return resp.Results, ""
}

// readAttr sends one client Read of a single attribute of node and returns
// the answer, or nil and the reason the read never completed.
func readAttr(ctx context.Context, c *opcua.Client, node *ua.NodeID, attr ua.AttributeID) (*ua.DataValue, string) {
	resp, err := c.Read(ctx, &ua.ReadRequest{
		NodesToRead: []*ua.ReadValueID{{
			NodeID:      node,
			AttributeID: attr,
		}},
	})
	if err != nil {
		return nil, fmt.Sprintf("the Read did not complete: %v", err)
	}
	if len(resp.Results) != 1 {
		return nil, fmt.Sprintf("the Read was answered with %d results for the one node asked", len(resp.Results))
	}
	return resp.Results[0], ""
}

// attrMismatch reports why dv does not answer Good with the type attr is
// spec-typed to carry - a QualifiedName for BrowseName, a LocalizedText
// for DisplayName - holding want as its name or text, or "" if it does.
// It reads the answer's shape and not how the server came to store it.
func attrMismatch(attr ua.AttributeID, dv *ua.DataValue, want string) string {
	var name, wantType string
	switch attr {
	case ua.AttributeIDBrowseName:
		name, wantType = "the BrowseName", "a QualifiedName"
	case ua.AttributeIDDisplayName:
		name, wantType = "the DisplayName", "a LocalizedText"
	default:
		return fmt.Sprintf("attrMismatch scores BrowseName and DisplayName only, not %v", attr)
	}
	if dv.Status != ua.StatusOK {
		return fmt.Sprintf("the read of %s was answered %v, not Good", name, dv.Status)
	}
	if dv.Value == nil || dv.Value.Value() == nil {
		return fmt.Sprintf("the read of %s was answered Good with no value", name)
	}
	switch v := dv.Value.Value().(type) {
	case *ua.QualifiedName:
		if attr != ua.AttributeIDBrowseName {
			return fmt.Sprintf("the read of %s was answered Good with a %T, not %s",
				name, v, wantType)
		}
		if v.Name != want {
			return fmt.Sprintf("the read of %s was answered %q, not the %q the node was built with",
				name, v.Name, want)
		}
		return ""
	case *ua.LocalizedText:
		if attr != ua.AttributeIDDisplayName {
			return fmt.Sprintf("the read of %s was answered Good with a %T, not %s",
				name, v, wantType)
		}
		if v.Text != want {
			return fmt.Sprintf("the read of %s was answered %q, not the %q the control wrote",
				name, v.Text, want)
		}
		return ""
	default:
		return fmt.Sprintf("the read of %s was answered Good with a %T, not %s",
			name, v, wantType)
	}
}
