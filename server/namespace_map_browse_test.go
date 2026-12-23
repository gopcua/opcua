package server

import (
	"fmt"
	"testing"

	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

// mapBrowseTestServer builds a server with a MapNamespace of tagCount tags and
// returns a ViewService plus the Objects-folder node id to browse.
func mapBrowseTestServer(t *testing.T, tagCount int) (*ViewService, *ua.NodeID) {
	t.Helper()

	s := New()
	ns := NewMapNamespace(s, "maptest")
	for i := 0; i < tagCount; i++ {
		ns.Data[fmt.Sprintf("tag%04d", i)] = int32(i)
	}
	objects := ua.NewNumericNodeID(ns.ID(), id.ObjectsFolder)
	return &ViewService{srv: s}, objects
}

// TestMapNamespaceBrowseContinuationCollectsAllRefsOnce drives a full Browse +
// BrowseNext paging loop over a MapNamespace and asserts it yields the same set
// of references as a single unpaged Browse, each exactly once. Regression test
// for MapNamespace.Browse returning a non-deterministic order across pages.
func TestMapNamespaceBrowseContinuationCollectsAllRefsOnce(t *testing.T) {
	const tagCount = 200
	const pageSize = 10

	vs, parentID := mapBrowseTestServer(t, tagCount)

	// ground truth: one unpaged browse
	want := map[string]int{}
	for _, r := range callBrowse(t, vs, parentID, 0).References {
		want[refKey(r)]++
	}
	require.Len(t, want, tagCount, "ground-truth browse should see every tag exactly once")
	require.Greater(t, len(want), pageSize, "need more than one page for this test to be meaningful")

	// paged walk
	got := map[string]int{}
	res := callBrowse(t, vs, parentID, pageSize)
	require.Equal(t, ua.StatusOK, res.StatusCode)
	require.LessOrEqual(t, len(res.References), pageSize)
	for _, r := range res.References {
		got[refKey(r)]++
	}

	cp := res.ContinuationPoint
	rounds := 0
	for len(cp) > 0 {
		rounds++
		require.Less(t, rounds, tagCount+10, "BrowseNext did not terminate")

		next := callBrowseNext(t, vs, cp, false)
		require.Equal(t, ua.StatusOK, next.StatusCode)
		require.LessOrEqual(t, len(next.References), pageSize)
		for _, r := range next.References {
			got[refKey(r)]++
		}
		cp = next.ContinuationPoint
	}

	require.Equal(t, want, got, "paged browse of a MapNamespace must yield every reference exactly once")
	for k, n := range got {
		require.Equal(t, 1, n, "reference %s returned %d times", k, n)
	}
}

// TestMapNamespaceBrowseFiltersReferences checks that a MapNamespace applies
// the BrowseDescription's direction, reference type and node class mask, the
// way NodeNameSpace.Browse does.
func TestMapNamespaceBrowseFiltersReferences(t *testing.T) {
	const tagCount = 3

	tests := []struct {
		name     string
		dir      ua.BrowseDirection
		refType  uint32
		nilType  bool
		subtypes bool
		mask     ua.NodeClass
		want     int
	}{
		{name: "any reference type", dir: ua.BrowseDirectionForward, want: tagCount},
		{name: "both directions", dir: ua.BrowseDirectionBoth, want: tagCount},
		{name: "inverse", dir: ua.BrowseDirectionInverse, want: 0},
		{name: "HasComponent", dir: ua.BrowseDirectionForward, refType: id.HasComponent, want: tagCount},
		{name: "HierarchicalReferences with subtypes", dir: ua.BrowseDirectionForward, refType: id.HierarchicalReferences, subtypes: true, want: tagCount},
		{name: "HierarchicalReferences without subtypes", dir: ua.BrowseDirectionForward, refType: id.HierarchicalReferences, want: 0},
		{name: "Organizes", dir: ua.BrowseDirectionForward, refType: id.Organizes, subtypes: true, want: 0},
		{name: "HasProperty", dir: ua.BrowseDirectionForward, refType: id.HasProperty, subtypes: true, want: 0},
		{name: "no reference type", dir: ua.BrowseDirectionForward, nilType: true, subtypes: true, want: tagCount},
		{name: "Variable class", dir: ua.BrowseDirectionForward, mask: ua.NodeClassVariable, want: tagCount},
		{name: "Object class", dir: ua.BrowseDirectionForward, mask: ua.NodeClassObject, want: 0},
	}
	vs, parentID := mapBrowseTestServer(t, tagCount)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bd := &ua.BrowseDescription{
				NodeID:          parentID,
				BrowseDirection: tt.dir,
				ReferenceTypeID: ua.NewNumericNodeID(0, tt.refType),
				IncludeSubtypes: tt.subtypes,
				NodeClassMask:   uint32(tt.mask),
				ResultMask:      uint32(ua.BrowseResultMaskAll),
			}
			if tt.nilType {
				bd.ReferenceTypeID = nil
			}
			resp, err := vs.Browse(nil, &ua.BrowseRequest{
				RequestHeader: &ua.RequestHeader{},
				NodesToBrowse: []*ua.BrowseDescription{bd},
			}, 0)
			require.NoError(t, err)
			res := resp.(*ua.BrowseResponse).Results[0]
			require.Equal(t, ua.StatusGood, res.StatusCode)
			require.Len(t, res.References, tt.want)
			for _, r := range res.References {
				require.Equal(t, uint32(id.HasComponent), r.ReferenceTypeID.IntID())
				require.True(t, r.IsForward)
				require.Equal(t, ua.NodeClassVariable, r.NodeClass)
			}
		})
	}
}
