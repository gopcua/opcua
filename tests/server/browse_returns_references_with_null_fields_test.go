//go:build conformance

// A client Browse of a node returns a reference whose target has no
// type definition, with the reference's null fields carried as their
// null values: a reference to a Method target has a null TypeDefinition
// and, when the address space left its DisplayName unset, a null
// LocalizedText, and the client sees the reference either way.
//
// The clauses: OPC 10000-4 §5.8.2 (Browse) - the server answers a Browse
// with the references that match the BrowseDescription, so a matching
// reference is returned, not dropped; and the ReferenceDescription's
// TypeDefinition is the type definition of the target when the target is
// an Object or a Variable and is null for every other node class, so a
// reference to a Method target carries a null TypeDefinition and is
// still returned. The first clause's number is the one server/
// view_service.go cites; the second is a reading of the Part 4 tables
// that is not checkable in this tree, and the first author with the text
// in front of them should confirm or correct it, the way README.md asks
// for its OPC 10000-3 §5.6.2 8.58 citation. The null values themselves
// are the encoding row's clause, OPC 10000-6 §5.1.2 Table 1: every
// built-in type has one, and a null field is encoded as that value, not
// skipped. gopcua does not have the behaviour yet: measured 2026-12-01
// with go test -count=3 -tags=conformance -run
// TestBrowseReturnsReferencesWithNullFields ./tests/server/, which
// logged the known bug three times over - the Browse of server/
// namespace_node.go dropped the method reference at the nil-field check
// that an encoder fixed since opcua #956 had left without a reason; it
// passes since that check's removal, and this row keeps the return
// measured on every run.
//
// Neighbouring rows: setvalue_on_a_subscribed_tag_returns_test.go,
// setattribute_on_a_subscribed_tag_returns_test.go and
// read_while_writing_is_race_free_test.go drive the map namespace's
// attribute half, delete_monitored_items_on_a_deleted_subscription_
// answers_test.go drives the subscription services as raw calls, and
// client_keeps_working_across_token_renewals_test.go scores the pair's
// survival across token renewals; none of them touches the Browse path,
// and the MapNamespace the fixture wires fabricates its browse answer
// outright (server/namespace_map.go), so this row is the first to score
// the node namespace's Browse, where the nil-field check the row exists
// for lives (server/namespace_node.go).
//
// The row runs against the in-tree gopcua server and a real gopcua
// client connected over the wire - the shared fixture in harness.go -
// with one addition of its own: the row creates a second, node
// namespace on the harness server through the public API an application
// uses, and stores the two references in it, because the scored branch
// is NodeNameSpace.Browse and the fixture's MapNamespace never reaches
// it. See harness.go.
//
// The row asserts that the browse of the container node answers Good
// with both references, and that the method reference names the method
// node it points at, carries NodeClass Method, a null TypeDefinition and
// a null DisplayName; the companion reference, with no null fields, is
// the control that proves the browse reached the container's references
// at all, and its own field values are not scored. The row deliberately
// does not score bytes: both nulls crossed the wire through two gopcua
// codecs, so the checks score delivery, and the literal bytes for a
// ReferenceDescription's null fields are held by ../encoding/
// reference_description_with_nil_fields_encodes_test.go, which this row
// names and rests on for them. It also does not score a stored reference
// with a nil target NodeID - the response's TypeDefinition is resolved
// from the target, so such a reference names nothing to resolve and
// Browse skips it - and it does not score the BrowseDescription's
// ResultMask, which the server ignores.
//
// No reference stack has been read for this behaviour; what one would
// mean here - another server's Browse source, and another client's
// decode of a null TypeDefinition, since the verdict rests on the
// client's reading of the answer - is in README.md.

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

const (
	// browseNSName names the row's node namespace, so the header of the
	// namespace it creates says where it came from.
	browseNSName = "BrowseNS"

	// The node ids the row's namespace holds: a container object
	// referencing the two targets, a method node with no type definition
	// and no display name, and a variable node as the control target.
	// NewNodeNameSpace seeds its own Objects folder at the ObjectsFolder
	// id, and its id counter starts at 100, so 1000 and up name nothing
	// else.
	containerID = 1000
	methodID    = 1001
	companionID = 1002

	// companionName and methodName are the browse names of the two
	// references, which is how the row tells the returned references
	// apart.
	companionName = "Companion"
	methodName    = "Reset"
)

func TestBrowseReturnsReferencesWithNullFields(t *testing.T) {
	h, teardown, why := startServerAndClient()
	defer teardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	ns := addBrowseNamespace(h.srv)

	refs, why := browseContainer(context.Background(), h.client, ns.ID())
	if why != "" {
		t.Errorf("gopcua's own behaviour made this run unscoreable: %s", why)
		return
	}

	var companion, method *ua.ReferenceDescription
	for _, r := range refs {
		switch {
		case r.BrowseName == nil:
		case r.BrowseName.Name == companionName:
			companion = r
		case r.BrowseName.Name == methodName:
			method = r
		}
	}

	if companion == nil {
		t.Errorf("gopcua's own behaviour made this run unscoreable: the browse "+
			"of the container node returned %d references, not even the one with "+
			"no null fields, so the method reference's absence scores nothing",
			len(refs))
		return
	}
	if why := methodRefWellFormed(method, ns.ID()); why != "" {
		t.Errorf("%s", why)
	}
}

// addBrowseNamespace creates a node namespace on srv holding the two
// targets and the container node that references them, built the way an
// application builds them: the method reference is hand-built with a nil
// TypeDefinition and a nil DisplayName, the null values the
// specification leaves them for a target that is not an Object or a
// Variable, and the companion reference carries every field. It returns
// the namespace.
func addBrowseNamespace(srv *server.Server) *server.NodeNameSpace {
	ns := server.NewNodeNameSpace(srv, browseNSName)

	method := server.NewNode(
		ua.NewNumericNodeID(ns.ID(), methodID),
		server.Attributes{
			ua.AttributeIDNodeClass:  server.DataValueFromValue(uint32(ua.NodeClassMethod)),
			ua.AttributeIDBrowseName: server.DataValueFromValue(&ua.QualifiedName{NamespaceIndex: ns.ID(), Name: methodName}),
		},
		nil,
		nil,
	)
	companion := server.NewVariableNode(
		ua.NewNumericNodeID(ns.ID(), companionID), companionName, int32(0))
	ns.AddNode(method)
	ns.AddNode(companion)

	container := server.NewNode(
		ua.NewNumericNodeID(ns.ID(), containerID),
		server.Attributes{
			ua.AttributeIDNodeClass:  server.DataValueFromValue(uint32(ua.NodeClassObject)),
			ua.AttributeIDBrowseName: server.DataValueFromValue(&ua.QualifiedName{NamespaceIndex: ns.ID(), Name: "Container"}),
		},
		server.References{
			{
				ReferenceTypeID: ua.NewNumericNodeID(0, id.HasComponent),
				IsForward:       true,
				NodeID:          ua.NewNumericExpandedNodeID(ns.ID(), companionID),
				BrowseName:      &ua.QualifiedName{NamespaceIndex: ns.ID(), Name: companionName},
				DisplayName:     ua.NewLocalizedText(companionName),
				NodeClass:       ua.NodeClassVariable,
				TypeDefinition:  ua.NewNumericExpandedNodeID(0, id.BaseDataVariableType),
			},
			{
				ReferenceTypeID: ua.NewNumericNodeID(0, id.HasComponent),
				IsForward:       true,
				NodeID:          ua.NewNumericExpandedNodeID(ns.ID(), methodID),
				BrowseName:      &ua.QualifiedName{NamespaceIndex: ns.ID(), Name: methodName},
				// DisplayName and TypeDefinition stay nil: the null
				// LocalizedText and the null ExpandedNodeId on the wire.
				NodeClass: ua.NodeClassMethod,
			},
		},
		nil,
	)
	ns.AddNode(container)
	return ns
}

// browseContainer sends one Browse request for the container node over
// the client's session - forward HasComponent references, no node class
// filter - and returns the references the server returned and "" - or
// nil and the reason no scoreable answer arrived: a transport error, or
// an answer that is not one Good BrowseResult.
func browseContainer(ctx context.Context, c *opcua.Client, ns uint16) ([]*ua.ReferenceDescription, string) {
	res, err := c.Browse(ctx, &ua.BrowseRequest{
		View: &ua.ViewDescription{ViewID: ua.NewTwoByteNodeID(0)},
		NodesToBrowse: []*ua.BrowseDescription{{
			NodeID:          ua.NewNumericNodeID(ns, containerID),
			BrowseDirection: ua.BrowseDirectionForward,
			ReferenceTypeID: ua.NewNumericNodeID(0, id.HasComponent),
			IncludeSubtypes: false,
			NodeClassMask:   0,
			ResultMask:      uint32(ua.BrowseResultMaskAll),
		}},
	})
	if err != nil {
		return nil, fmt.Sprintf("the Browse of the container node failed: %v", err)
	}
	if len(res.Results) != 1 {
		return nil, fmt.Sprintf("the Browse of the container node was answered with %d results, not 1",
			len(res.Results))
	}
	if res.Results[0].StatusCode != ua.StatusOK {
		return nil, fmt.Sprintf("the Browse of the container node was refused: %v",
			res.Results[0].StatusCode)
	}
	return res.Results[0].References, ""
}

// methodRefWellFormed checks the method reference against what the
// Browse must return for a target with no type definition: the method
// node it names, NodeClass Method, a null TypeDefinition and a null
// DisplayName. It returns "" or the reason the reference does not, with
// "the method reference did not come back at all" for a nil one.
func methodRefWellFormed(r *ua.ReferenceDescription, ns uint16) string {
	if r == nil {
		return "the method reference did not come back at all"
	}
	if r.NodeID == nil || r.NodeID.NodeID == nil ||
		!r.NodeID.NodeID.Equal(ua.NewNumericNodeID(ns, methodID)) {
		return fmt.Sprintf("it names the target %v, not the method node ns=%d;i=%d",
			r.NodeID, ns, methodID)
	}
	if r.NodeClass != ua.NodeClassMethod {
		return fmt.Sprintf("it carries NodeClass %v, not Method", r.NodeClass)
	}
	if !isNullExpandedNodeID(r.TypeDefinition) {
		return fmt.Sprintf("it carries TypeDefinition %v, not the null ExpandedNodeId",
			r.TypeDefinition)
	}
	if !isNullLocalizedText(r.DisplayName) {
		return fmt.Sprintf("it carries DisplayName %+v, not the null LocalizedText",
			r.DisplayName)
	}
	return ""
}

// isNullExpandedNodeID reports whether td carries the null ExpandedNodeId
// (OPC 10000-6 §5.2.2.10): a nil pointer, or the two-byte NodeId i=0 -
// the two forms the wire cannot tell apart.
func isNullExpandedNodeID(td *ua.ExpandedNodeID) bool {
	if td == nil || td.NodeID == nil {
		return true
	}
	return td.NodeID.Type() == ua.NodeIDTypeTwoByte && td.NodeID.IntID() == 0
}

// isNullLocalizedText reports whether dn carries the null LocalizedText
// (OPC 10000-6 §5.2.2.14): a nil pointer, or an empty encoding mask with
// neither string present.
func isNullLocalizedText(dn *ua.LocalizedText) bool {
	return dn == nil ||
		(dn.EncodingMask == 0 && dn.Locale == "" && dn.Text == "")
}
