//go:build conformance

// A Browse with includeSubtypes set to false returns only references of
// the exact referenceTypeId: a reference whose type is a proper subtype
// of the requested ReferenceType is not an instance of it, and the
// clause excludes it.
//
// The clause is OPC 10000-4 §5.9.2, the BrowseDescription table: the
// referenceTypeId field "Specifies the NodeId of the ReferenceType to
// follow. Only instances of this ReferenceType or its subtypes are
// returned", and the includeSubtypes field "Indicates whether subtypes of
// the ReferenceType should be included in the browse. If TRUE, then
// instances of referenceTypeId and all of its subtypes are returned"
// (checked 2026-11-27 against
// https://reference.opcfoundation.org/specs/OPC-10000-4/5.9.2). The
// conformance unit is the Browse unit of the View Services group; its
// numeric id is not verified. gopcua does not have the behaviour yet:
// measured 2026-11-27, suitableRefType's !subtypes filter removes only
// HasSubtype entries from the candidate list
// (server/view_service.go:163-167) and then matches against the rest of
// the closure regardless of the flag, so a reference of any other proper
// subtype of the requested type is still returned.
// https://github.com/gopcua/opcua/pull/950 replaces the filter's
// crashing delete loop with a terminating DeleteFunc over the same
// entries, which ends the panic but not this, so this row lands now
// behind a knownBug constant and stays red after that fix.
//
// Neighbouring rows: none yet. The same obligation on a referenceTypeId
// whose closure holds HasSubtype - the closure that crashes the server -
// gets its row with the fix for that crash, because a panic cannot sit on
// main behind a constant. This row picks HasComponent, whose closure
// holds no HasSubtype, so the panic cannot reach it and what it scores is
// the wrong result that survives the fix.
//
// The row runs against its own in-tree gopcua server holding one
// NodeNameSpace, not the harness default, and constructs its own case:
// a variable held by a HasOrderedComponent reference, a proper subtype
// of HasComponent. Building the node makes the reference the row's
// own fact rather than whatever the imported nodeset carries, and the
// harness's MapNamespace cannot hold it - its Browse
// (server/namespace_map.go:76) never consults suitableRef, a separate
// gap this row does not score. The browse itself goes through the real
// ViewService.Browse over the wire with a real gopcua client, through
// browseRefs at the end of this file. See harness.go.
//
// The row asserts that the child is returned when the filter asks for
// HasComponent with includeSubtypes=true - a setup check, so the false
// case has something to exclude - and is not returned when it asks with
// includeSubtypes=false. The known-bug arm keys on a presence a fixed
// library does not show: the child returned under includeSubtypes=false.
// It deliberately asserts nothing about MapNamespace namespaces and
// nothing about the browse direction.
//
// Reference stack read: open62541's referenceTypeIndices
// (src/server/ua_services_view.c) uses the type's own index alone when
// includeSubtypes is false, so a HasOrderedComponent reference does not
// match a HasComponent filter there; it passes this row.

package server

import (
	"context"
	"fmt"
	"testing"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
)

func TestBrowseIncludeSubtypesFalseExcludesProperSubtypes(t *testing.T) {
	// knownBug records that gopcua does not do this yet; the text is
	// logged in place of a failure. ../README.md says when to delete it.
	const knownBug = "a Browse with includeSubtypes=false still returns " +
		"references whose type is a proper subtype of the requested " +
		"ReferenceTypeId: suitableRefType's !subtypes filter removes only " +
		"the HasSubtype entry from the candidate list and then matches " +
		"against the rest of the closure regardless of the flag, " +
		"server/view_service.go:163-167"

	port, why := freePort()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}
	srv := server.New(
		server.EnableSecurity("None", ua.MessageSecurityModeNone),
		server.EnableAuthMode(ua.UserTokenTypeAnonymous),
		server.EndPoint("127.0.0.1", port),
	)
	ns := server.NewNodeNameSpace(srv, "SubtypeFilterNS")
	parent := ns.Objects()
	child := ns.AddNewVariableNode("ordered-child", int32(1))
	parent.AddRef(child, id.HasOrderedComponent, true)

	ctx := context.Background()
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("could not set the test up: server start: %v", err)
	}
	defer func() { _ = srv.Close() }()

	endpoint := fmt.Sprintf("opc.tcp://127.0.0.1:%d", port)
	client, err := opcua.NewClient(endpoint, opcua.SecurityMode(ua.MessageSecurityModeNone))
	if err != nil {
		t.Fatalf("could not set the test up: new client: %v", err)
	}
	if err := client.Connect(ctx); err != nil {
		_ = client.Close(ctx)
		t.Fatalf("could not set the test up: connect: %v", err)
	}
	defer func() { _ = client.Close(ctx) }()

	hasComponent := ua.NewNumericNodeID(0, id.HasComponent)

	refs, why := browseRefs(client, parent.ID(), hasComponent, true)
	if why != "" {
		t.Errorf("gopcua's own behaviour made this run unscoreable: %s", why)
		return
	}
	if len(refs) != 1 {
		t.Fatalf("could not set the test up: the parent holds %d "+
			"references of the HasComponent closure, want the 1 "+
			"HasOrderedComponent child the row added, so the row cannot "+
			"score the filter on this node", len(refs))
	}

	refs, why = browseRefs(client, parent.ID(), hasComponent, false)
	if why != "" {
		t.Errorf("gopcua's own behaviour made this run unscoreable: %s", why)
		return
	}
	exactRefs := len(refs)

	switch {
	case exactRefs == 0 && knownBug != "":
		t.Errorf("this now passes (the browse with includeSubtypes=false " +
			"returned no reference) - delete the knownBug constant, every " +
			"arm that reads it, and anything only those arms used, in the " +
			"commit that fixed it")
	case exactRefs == 0:
		t.Logf("the browse with includeSubtypes=false returned no reference")
	case knownBug != "":
		t.Logf("known bug: %s (the browse with includeSubtypes=false "+
			"returned %d references, among them the HasOrderedComponent "+
			"child, which the clause's false case excludes)", knownBug,
			exactRefs)
	default:
		// The constant is gone and the wrong result stands: a plain
		// red, not a log line, so a deleted constant cannot silence the
		// behaviour it stood for.
		t.Errorf("the browse with includeSubtypes=false returned %d "+
			"references; the clause's false case returns only instances of "+
			"the referenceTypeId itself, and the HasOrderedComponent child "+
			"is a proper subtype of the HasComponent filter", exactRefs)
	}
}

// browseRefs asks c to browse node forward with the given
// referenceTypeId and includeSubtypes, and returns the references that
// came back and "" - or nil and the reason the browse was not answered
// with a Good result.
func browseRefs(c *opcua.Client, node, refType *ua.NodeID, includeSubtypes bool) ([]*ua.ReferenceDescription, string) {
	ctx, cancel := context.WithTimeout(context.Background(), respond)
	defer cancel()
	resp, err := c.Browse(ctx, &ua.BrowseRequest{
		RequestHeader: &ua.RequestHeader{},
		NodesToBrowse: []*ua.BrowseDescription{{
			NodeID:          node,
			BrowseDirection: ua.BrowseDirectionForward,
			ReferenceTypeID: refType,
			IncludeSubtypes: includeSubtypes,
			ResultMask:      uint32(ua.BrowseResultMaskAll),
		}},
	})
	if err != nil {
		return nil, fmt.Sprintf("the browse did not complete: %v", err)
	}
	if len(resp.Results) != 1 {
		return nil, fmt.Sprintf("the browse returned %d results for the one node asked", len(resp.Results))
	}
	if resp.Results[0].StatusCode != ua.StatusOK {
		return nil, fmt.Sprintf("the browse result was %v, not Good", resp.Results[0].StatusCode)
	}
	return resp.Results[0].References, ""
}
