//go:build integration

package uatest

import (
	"context"
	"testing"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

// TestReadUnknowNodeID reads a value of an extension object type that
// the client has not registered, and checks that the connection stays
// usable afterwards.
func TestReadUnknowNodeID(t *testing.T) {
	ctx := context.Background()

	srv := NewPythonServer("read_unknow_node_id_server.py")
	defer srv.Close()

	c, err := opcua.NewClient(srv.Endpoint, srv.Opts...)
	require.NoError(t, err, "NewClient failed")

	err = c.Connect(ctx)
	require.NoError(t, err, "Connect failed")
	defer c.Close(ctx)

	// Read a node whose value is an extension object of a type the client
	// has not registered. The read succeeds with the server's status, and
	// the extension object keeps the undecoded body in Body() with a nil
	// Value, so the caller can decode it. Before, the client replaced the
	// status with StatusBadDataTypeIDUnknown and dropped the body.
	nodeWithUnknownType := ua.NewStringNodeID(2, "IntValZero")
	resp, err := c.Read(ctx, &ua.ReadRequest{
		NodesToRead: []*ua.ReadValueID{
			{NodeID: nodeWithUnknownType},
		},
	})
	require.NoError(t, err, "Read failed")
	require.Len(t, resp.Results, 1)

	dv := resp.Results[0]
	require.Equal(t, ua.StatusGood, dv.Status, "got different status for a node with an unknown type")
	require.NotNil(t, dv.Value, "no value for a node with an unknown type")
	eo, ok := dv.Value.Value().(*ua.ExtensionObject)
	require.True(t, ok, "got %T, want *ua.ExtensionObject", dv.Value.Value())
	require.Nil(t, eo.Value, "unregistered type decoded into Value")
	require.Equal(t, ua.NewStringNodeID(2, "IntValType"), eo.TypeID.NodeID, "type id")
	// IntVal{i: 0} is a single Int64 field, encoded as 8 zero bytes.
	require.Equal(t, make([]byte, 8), eo.Body(), "body of the unregistered type")

	// check that the connection is still usable by reading another node.
	_, err = c.Read(ctx, &ua.ReadRequest{
		NodesToRead: []*ua.ReadValueID{
			{
				NodeID: ua.NewNumericNodeID(0, id.Server_ServerStatus_State),
			},
		},
	})
	require.NoError(t, err, "Read failed")
}
