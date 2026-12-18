//go:build conformance

// A Browse with includeSubtypes set to false returns only references of
// the exact referenceTypeId; a Browse with it set to true returns
// references of the type and its subtypes. Neither setting may take the
// server down, including for a referenceTypeId whose subtype closure
// holds HasSubtype.
//
// The clause is OPC 10000-4 §5.9.2, the BrowseDescription table: the
// referenceTypeId field "Specifies the NodeId of the ReferenceType to
// follow. Only instances of this ReferenceType or its subtypes are
// returned", and the includeSubtypes field "Indicates whether subtypes of
// the ReferenceType should be included in the browse. If TRUE, then
// instances of referenceTypeId and all of its subtypes are returned"
// (checked 2026-11-27 against
// https://reference.opcfoundation.org/specs/OPC-10000-4/5.9.2; the
// production code's doc comment cites the same service as 5.8.2 under
// the v105 numbering). The conformance unit is the Browse unit of the
// View Services group; its numeric id is not verified. This row has no
// knownBug constant: it landed after the fix for the crash it guards
// (https://github.com/gopcua/opcua/pull/950), because a panic
// kills the whole test binary and cannot be logged as a known bug.
// Measured 2026-11-27 on the tree without that fix, the first browse
// dies in panic: slice bounds out of range in suitableRefType
// (server/view_service.go:166) - the !subtypes filter's delete loop
// evaluates its index once, so it deletes the same slot until
// slices.Delete runs past the end. With the fix, gopcua passes it.
//
// Neighbouring rows:
// browse_include_subtypes_false_excludes_proper_subtypes_test.go scores
// the same includeSubtypes=false obligation on a referenceTypeId whose
// closure holds no HasSubtype, where this row's closure holds it: the
// two are one behaviour in two stimuli, and the same fix closed both.
//
// The row runs against the in-tree gopcua server - the shared fixture in
// harness.go, whose namespace 0 is the NodeNameSpace the standard
// NodeSet2 is imported into at New() (server/server.go:150-158) - with a
// real gopcua client connected over the wire, browsing the References
// ReferenceType node (i=31) through the real ViewService.Browse.
// See harness.go.
//
// The row asserts, for the References node's two HasSubtype references:
// with includeSubtypes=false and referenceTypeId=References they are not
// returned (HasSubtype is a proper subtype of References, not the type
// itself); with the same referenceTypeId and includeSubtypes=true they
// are; and with referenceTypeId=HasSubtype and includeSubtypes=false
// they are again, because the reference is of exactly that type. Every
// browse must be answered. It deliberately asserts nothing about
// MapNamespace namespaces, whose Browse (server/namespace_map.go:76)
// ignores the filter entirely - a separate gap - and nothing about the
// browse direction. Both halves of the round trip are gopcua, so the
// row scores the filter's outcome and not bytes.
//
// Reference stack read: open62541's referenceTypeIndices
// (src/server/ua_services_view.c) turns a referenceTypeId into the set
// of the type's own index alone when includeSubtypes is false and into
// the type with all its subtypes when it is true, and every Browse path
// filters references by that set; it passes all three arms.

package server

import (
	"testing"

	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
)

func TestBrowseIncludeSubtypesReturnsOnlyTheExactReferenceType(t *testing.T) {
	h, teardown, why := startServerAndClient()
	defer teardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	// The References ReferenceType node, i=31 in namespace 0. Its forward
	// references are the HasSubtype references to HierarchicalReferences
	// and NonHierarchicalReferences.
	references := ua.NewNumericNodeID(0, id.References)
	hasSubtype := ua.NewNumericNodeID(0, id.HasSubtype)

	refs, why := browseRefs(h.client, references, references, false)
	if why != "" {
		t.Errorf("gopcua's own behaviour made this run unscoreable: %s", why)
		return
	}
	if len(refs) != 0 {
		t.Errorf("includeSubtypes=false with referenceTypeId=References "+
			"returned %d references, want 0: a HasSubtype reference is a "+
			"proper subtype of References, not an instance of it, so the "+
			"clause's false case excludes it", len(refs))
	}

	refs, why = browseRefs(h.client, references, references, true)
	if why != "" {
		t.Errorf("gopcua's own behaviour made this run unscoreable: %s", why)
		return
	}
	if len(refs) != 2 {
		t.Errorf("includeSubtypes=true with referenceTypeId=References "+
			"returned %d references, want the 2 HasSubtype references - "+
			"the clause's true case returns the type and its subtypes",
			len(refs))
	}

	refs, why = browseRefs(h.client, references, hasSubtype, false)
	if why != "" {
		t.Errorf("gopcua's own behaviour made this run unscoreable: %s", why)
		return
	}
	if len(refs) != 2 {
		t.Errorf("includeSubtypes=false with referenceTypeId=HasSubtype "+
			"returned %d references, want the 2 HasSubtype references - "+
			"the node's references are instances of exactly that type, so "+
			"the clause's false case keeps them", len(refs))
	}
}
