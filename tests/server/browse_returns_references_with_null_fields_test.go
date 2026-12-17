//go:build conformance

// A client Browse of a node returns a reference whose target has no
// type definition, with the reference's null fields carried as their
// null values: a reference to a Method target has a null TypeDefinition
// and, when the address space left its DisplayName unset, a null
// LocalizedText, and the client sees the reference either way.
//
// The clauses: OPC 10000-4 §5.9.2 (Browse) - the server answers a Browse
// with the references that match the BrowseDescription, so a matching
// reference is returned, not dropped; and OPC 10000-4 §7.29
// (ReferenceDescription), parameter typeDefinition: "Type definition
// NodeId of the TargetNode. Type definitions are only available for the
// NodeClasses Object and Variable. For all other NodeClasses a null
// NodeId shall be returned." A reference to a Method target therefore
// carries a null TypeDefinition and is still returned. The null values
// themselves are the encoding row's clause, OPC 10000-6 §5.1.2 Table 1:
// every built-in type has one, and a null field is encoded as that
// value, not skipped. Before the fix, measured 2026-12-01 with
// go test -count=3 -tags=conformance -run
// TestBrowseReturnsReferencesWithNullFields ./tests/server/, the row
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
// uses, and stores the three references in it, because the scored branch
// is NodeNameSpace.Browse and the fixture's MapNamespace never reaches
// it. See harness.go.
//
// The row asserts that the browse of the container node answers Good
// with the two references that name nodes, and that the method
// reference names the method node it points at, carries NodeClass
// Method, a null TypeDefinition and a null DisplayName; the companion
// reference, with no null fields, is the control that proves the browse
// reached the container's references at all, and its own field values
// are not scored. The third stored reference names no node at all -
// its ExpandedNodeID is present but holds a nil inner NodeId - and the
// row scores the skip the other way round: the browse must answer Good
// without it, because the response's TypeDefinition is resolved from
// the target a reference names and this one names nothing. Before the
// guard covered the empty ExpandedNodeID, the target lookup behind it
// panicked in Server.Node instead - measured 2026-12-12 with go test
// -count=1 -tags=conformance -run
// TestBrowseReturnsReferencesWithNullFields ./tests/server/, which
// died in that panic; the row keeps the skip measured on every run.
// The row deliberately does not score bytes: both nulls crossed the
// wire through two gopcua codecs, so the checks score delivery, and
// the literal bytes for a ReferenceDescription's null fields are held
// by ../encoding/reference_description_with_nil_fields_encodes_test.go,
// which this row names and rests on for them. It also does not score a
// stored reference with a nil ExpandedNodeID - the same names-no-node
// rule, in the form a wire client cannot tell from the skipped empty
// one - and it does not score the BrowseDescription's ResultMask,
// which the server ignores.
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
	// holding the three references - two to the targets, one that
	// names no node - a method node with no type definition and no
	// display name, and a variable node as the control target.
	// NewNodeNameSpace seeds its own Objects folder at the ObjectsFolder
	// id, and its id counter starts at 100, so 1000 and up name nothing
	// else.
	containerID = 1000
	methodID    = 1001
	companionID = 1002

	// companionName, methodName and nowhereName are the browse names
	// of the three references, which is how the row tells the returned
	// references apart.
	companionName = "Companion"
	methodName    = "Reset"
	nowhereName   = "Nowhere"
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

	var companion, method, nowhere *ua.ReferenceDescription
	for _, r := range refs {
		if r.BrowseName == nil {
			continue
		}
		switch {
		case r.BrowseName.Name == companionName:
			companion = r
		case r.BrowseName.Name == methodName:
			method = r
		case r.BrowseName.Name == nowhereName:
			nowhere = r
		}
	}

	if companion == nil {
		t.Errorf("gopcua's own behaviour made this run unscoreable: the browse "+
			"of the container node returned %d references, not even the one with "+
			"no null fields, so the method reference's absence scores nothing",
			len(refs))
		return
	}
	if nowhere != nil {
		t.Errorf("the browse returned the reference that names no node, "+
			"with target %v: a reference whose ExpandedNodeID holds a nil "+
			"inner NodeId names nothing to describe, so Browse must skip it",
			nowhere.NodeID)
	}
	if why := methodRefWellFormed(method, ns.ID()); why != "" {
		t.Errorf("%s", why)
	}
}

// addBrowseNamespace creates the row's node namespace on srv and returns it.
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
			{
				ReferenceTypeID: ua.NewNumericNodeID(0, id.HasComponent),
				IsForward:       true,
				// NodeID is present but holds no inner NodeId: the
				// reference names no node, so Browse must skip it,
				// not resolve a type definition from nothing.
				NodeID:     &ua.ExpandedNodeID{},
				BrowseName: &ua.QualifiedName{NamespaceIndex: ns.ID(), Name: nowhereName},
				NodeClass:  ua.NodeClassMethod,
			},
		},
		nil,
	)
	ns.AddNode(container)
	return ns
}

// browseContainer sends the container node's Browse request and
// returns its references, or the reason none arrived.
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

// methodRefWellFormed returns "" if r is the method reference the row
// scores, or the reason it is not.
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
