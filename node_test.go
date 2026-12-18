package opcua

import (
	"context"
	"errors"
	"testing"

	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

// browseStubClient answers Browse and BrowseNext with canned responses,
// independent of what the node asked for.
type browseStubClient struct {
	stubClient
	browse     *ua.BrowseResponse
	browseNext *ua.BrowseNextResponse
}

func (c *browseStubClient) Browse(context.Context, *ua.BrowseRequest) (*ua.BrowseResponse, error) {
	return c.browse, nil
}

func (c *browseStubClient) BrowseNext(context.Context, *ua.BrowseNextRequest) (*ua.BrowseNextResponse, error) {
	return c.browseNext, nil
}

// TestNodeReferencesRejectsWrongBrowseResults guards Browse against a server
// that returns a different number of results than the request had nodes to
// browse. OPC 10000-4 5.7.3.2 sizes and orders the results like the request's
// nodesToBrowse, so a mismatched answer is malformed and has to come back as
// an error rather than as a panic on the caller's goroutine.
func TestNodeReferencesRejectsWrongBrowseResults(t *testing.T) {
	newNode := func(res *ua.BrowseResponse) *Node {
		return NewNode(ua.NewNumericNodeID(0, id.Server_ServerStatus), &browseStubClient{browse: res})
	}

	t.Run("empty", func(t *testing.T) {
		n := newNode(&ua.BrowseResponse{ResponseHeader: &ua.ResponseHeader{}})

		_, err := n.References(context.Background(), 0, ua.BrowseDirectionForward, 0, true)

		require.Equal(t, ua.StatusBadUnknownResponse, err)
	})

	t.Run("longer than requested", func(t *testing.T) {
		n := newNode(&ua.BrowseResponse{
			ResponseHeader: &ua.ResponseHeader{},
			Results: []*ua.BrowseResult{
				{StatusCode: ua.StatusOK},
				{StatusCode: ua.StatusOK},
			},
		})

		_, err := n.References(context.Background(), 0, ua.BrowseDirectionForward, 0, true)

		require.Equal(t, ua.StatusBadUnknownResponse, err)
	})
}

// TestNodeReferencesRejectsWrongBrowseNextResults guards BrowseNext against
// a server that answers a continuation with a different number of results
// than the request had continuation points. OPC 10000-4 5.7.4.2 sizes and
// orders the results like the request's continuationPoints, so a mismatched
// answer is malformed and has to come back as an error rather than as a
// panic on the caller's goroutine.
func TestNodeReferencesRejectsWrongBrowseNextResults(t *testing.T) {
	newNode := func(res *ua.BrowseNextResponse) *Node {
		return NewNode(ua.NewNumericNodeID(0, id.Server_ServerStatus), &browseStubClient{
			browse: &ua.BrowseResponse{
				ResponseHeader: &ua.ResponseHeader{},
				Results: []*ua.BrowseResult{{
					StatusCode:        ua.StatusOK,
					ContinuationPoint: []byte{1},
				}},
			},
			browseNext: res,
		})
	}

	t.Run("empty", func(t *testing.T) {
		n := newNode(&ua.BrowseNextResponse{ResponseHeader: &ua.ResponseHeader{}})

		_, err := n.References(context.Background(), 0, ua.BrowseDirectionForward, 0, true)

		require.Equal(t, ua.StatusBadUnknownResponse, err)
	})

	t.Run("longer than requested", func(t *testing.T) {
		n := newNode(&ua.BrowseNextResponse{
			ResponseHeader: &ua.ResponseHeader{},
			Results: []*ua.BrowseResult{
				{StatusCode: ua.StatusOK},
				{StatusCode: ua.StatusOK},
			},
		})

		_, err := n.References(context.Background(), 0, ua.BrowseDirectionForward, 0, true)

		require.Equal(t, ua.StatusBadUnknownResponse, err)
	})
}

// readStubClient answers Read with a canned response, independent of what
// the node asked for.
type readStubClient struct {
	stubClient
	read *ua.ReadResponse
}

func (c *readStubClient) Read(context.Context, *ua.ReadRequest) (*ua.ReadResponse, error) {
	return c.read, nil
}

// TestNodeAttributeRejectsWrongReadResults guards Attribute against a server
// that returns a different number of results than the request had nodes to
// read. OPC 10000-4 5.11.2.2 sizes and orders Read's results like the
// request's nodesToRead, so a mismatched answer is malformed and has to come
// back as Bad_UnknownResponse rather than as a panic on the caller's
// goroutine.
func TestNodeAttributeRejectsWrongReadResults(t *testing.T) {
	newNode := func(res *ua.ReadResponse) *Node {
		return NewNode(ua.NewNumericNodeID(0, id.Server_ServerStatus), &readStubClient{read: res})
	}

	t.Run("empty", func(t *testing.T) {
		n := newNode(&ua.ReadResponse{ResponseHeader: &ua.ResponseHeader{}})

		_, err := n.Attribute(context.Background(), ua.AttributeIDValue)

		require.True(t, errors.Is(err, ua.StatusBadUnknownResponse))
	})

	t.Run("longer than requested", func(t *testing.T) {
		n := newNode(&ua.ReadResponse{
			ResponseHeader: &ua.ResponseHeader{},
			Results: []*ua.DataValue{
				{Status: ua.StatusOK},
				{Status: ua.StatusOK},
			},
		})

		_, err := n.Attribute(context.Background(), ua.AttributeIDValue)

		require.True(t, errors.Is(err, ua.StatusBadUnknownResponse))
	})
}

// TestNodeAttributesRejectsWrongReadResults guards Attributes against a
// server that returns a different number of results than the request had
// nodes to read. OPC 10000-4 5.11.2.2 sizes and orders Read's results like
// the request's nodesToRead, one per requested attribute, so a mismatched
// answer is malformed and has to come back as Bad_UnknownResponse rather
// than as a panic on the caller's goroutine.
func TestNodeAttributesRejectsWrongReadResults(t *testing.T) {
	newNode := func(res *ua.ReadResponse) *Node {
		return NewNode(ua.NewNumericNodeID(0, id.Server_ServerStatus), &readStubClient{read: res})
	}

	t.Run("empty", func(t *testing.T) {
		n := newNode(&ua.ReadResponse{ResponseHeader: &ua.ResponseHeader{}})

		_, err := n.Attributes(context.Background(), ua.AttributeIDValue, ua.AttributeIDDataType)

		require.True(t, errors.Is(err, ua.StatusBadUnknownResponse))
	})

	t.Run("longer than requested", func(t *testing.T) {
		n := newNode(&ua.ReadResponse{
			ResponseHeader: &ua.ResponseHeader{},
			Results: []*ua.DataValue{
				{Status: ua.StatusOK},
				{Status: ua.StatusOK},
				{Status: ua.StatusOK},
			},
		})

		_, err := n.Attributes(context.Background(), ua.AttributeIDValue, ua.AttributeIDDataType)

		require.True(t, errors.Is(err, ua.StatusBadUnknownResponse))
	})
}

// TestNodeTranslateBrowsePathsToNodeIDsRejectsWrongResults guards
// TranslateBrowsePathsToNodeIDs against a server that returns a different
// number of results than the request had browse paths. OPC 10000-4 5.9.4.2
// sizes and orders TranslateBrowsePathsToNodeIds' results like the request's
// browsePaths, so a mismatched answer is malformed and has to come back as
// Bad_UnknownResponse rather than as a panic on the caller's goroutine.
func TestNodeTranslateBrowsePathsToNodeIDsRejectsWrongResults(t *testing.T) {
	newNode := func(res *ua.TranslateBrowsePathsToNodeIDsResponse) *Node {
		c := &stubClient{send: func(req ua.Request, h func(ua.Response) error) error {
			return h(res)
		}}
		return NewNode(ua.NewNumericNodeID(0, id.Server_ServerStatus), c)
	}

	path := []*ua.QualifiedName{{NamespaceIndex: 0, Name: "ServerStatus"}}

	t.Run("empty", func(t *testing.T) {
		n := newNode(&ua.TranslateBrowsePathsToNodeIDsResponse{ResponseHeader: &ua.ResponseHeader{}})

		_, err := n.TranslateBrowsePathsToNodeIDs(context.Background(), path)

		require.True(t, errors.Is(err, ua.StatusBadUnknownResponse))
	})

	t.Run("longer than requested", func(t *testing.T) {
		n := newNode(&ua.TranslateBrowsePathsToNodeIDsResponse{
			ResponseHeader: &ua.ResponseHeader{},
			Results: []*ua.BrowsePathResult{
				{StatusCode: ua.StatusOK},
				{StatusCode: ua.StatusOK},
			},
		})

		_, err := n.TranslateBrowsePathsToNodeIDs(context.Background(), path)

		require.True(t, errors.Is(err, ua.StatusBadUnknownResponse))
	})
}
