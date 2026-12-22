package server

import (
	"encoding/xml"
	"testing"

	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/schema"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

func importNodeSet(t *testing.T, nodeset string) *Server {
	t.Helper()
	var nodes schema.UANodeSet
	require.NoError(t, xml.Unmarshal([]byte(nodeset), &nodes))
	srv := New()
	require.NoError(t, srv.ImportNodeSet(&nodes))
	return srv
}

// refsTo returns the references n holds to the node target.
func refsTo(n *Node, target *ua.NodeID) []*ua.ReferenceDescription {
	var refs []*ua.ReferenceDescription
	for _, r := range n.refs {
		if r.NodeID.NodeID.String() == target.String() {
			refs = append(refs, r)
		}
	}
	return refs
}

// A nodeset may leave out the Aliases element, and a node its References.
func TestImportNodeSetWithoutAliasesOrReferences(t *testing.T) {
	srv := importNodeSet(t, `<UANodeSet xmlns="http://opcfoundation.org/UA/2011/03/UANodeSet.xsd">
  <NamespaceUris><Uri>urn:gopcua:test</Uri></NamespaceUris>
  <UAObject NodeId="ns=1;i=1" BrowseName="1:Bare"><DisplayName>Bare</DisplayName></UAObject>
</UANodeSet>`)
	require.NotNil(t, srv.Node(ua.NewNumericNodeID(1, 1)))
}

// A nodeset may name a reference type by the NodeId of one it does not
// define. ImportNodeSet resolves it from the server's namespace 0 and skips a
// reference it cannot resolve.
func TestImportNodeSetReferenceTypes(t *testing.T) {
	srv := importNodeSet(t, `<UANodeSet xmlns="http://opcfoundation.org/UA/2011/03/UANodeSet.xsd">
  <NamespaceUris><Uri>urn:gopcua:test</Uri></NamespaceUris>
  <Aliases><Alias Alias="HasComponent">i=47</Alias><Alias Alias="Broken">ns=1;i=abc</Alias></Aliases>
  <UAObject NodeId="ns=1;i=1" BrowseName="1:Machine">
    <DisplayName>Machine</DisplayName>
    <References>
      <Reference ReferenceType="i=35" IsForward="false">i=85</Reference>
      <Reference ReferenceType="i=32">i=85</Reference>
      <Reference ReferenceType="NotDeclared">i=85</Reference>
      <Reference ReferenceType="i=85">i=85</Reference>
      <Reference ReferenceType="ns=1;i=4001">i=85</Reference>
      <Reference ReferenceType="i=35">ns=x;i=1</Reference>
    </References>
  </UAObject>
</UANodeSet>`)
	machineID := ua.NewNumericNodeID(1, 1)
	objectsID := ua.NewNumericNodeID(0, id.ObjectsFolder)
	machine := srv.Node(machineID)
	require.NotNil(t, machine)

	got := refsTo(machine, objectsID)
	require.Len(t, got, 2, "only the Organizes and NonHierarchicalReferences references may be imported")
	require.Equal(t, uint32(id.Organizes), got[0].ReferenceTypeID.IntID())
	require.False(t, got[0].IsForward)
	require.Equal(t, uint32(id.NonHierarchicalReferences), got[1].ReferenceTypeID.IntID())
	require.True(t, got[1].IsForward)

	// Organizes is not symmetric, so the Objects folder gets the inverse;
	// NonHierarchicalReferences is symmetric, so it does not.
	inverse := refsTo(srv.Node(objectsID), machineID)
	require.Len(t, inverse, 1)
	require.Equal(t, uint32(id.Organizes), inverse[0].ReferenceTypeID.IntID())
	require.True(t, inverse[0].IsForward)
}

// A reference type named by NodeId is resolved from the server only in
// namespace 0, because AddRef keeps just the numeric part of the NodeId.
func TestImportNodeSetSkipsReferenceTypeOutsideNS0(t *testing.T) {
	srv := importNodeSet(t, `<UANodeSet xmlns="http://opcfoundation.org/UA/2011/03/UANodeSet.xsd">
  <NamespaceUris><Uri>urn:gopcua:test</Uri></NamespaceUris>
  <UAReferenceType NodeId="ns=1;i=4001" BrowseName="1:MyRefType"><DisplayName>MyRefType</DisplayName></UAReferenceType>
</UANodeSet>`)
	var nodes schema.UANodeSet
	require.NoError(t, xml.Unmarshal([]byte(`<UANodeSet xmlns="http://opcfoundation.org/UA/2011/03/UANodeSet.xsd">
  <UAObject NodeId="ns=1;i=2" BrowseName="1:Other">
    <DisplayName>Other</DisplayName>
    <References><Reference ReferenceType="ns=1;i=4001">i=85</Reference></References>
  </UAObject>
</UANodeSet>`), &nodes))
	require.NoError(t, srv.ImportNodeSet(&nodes))

	other := srv.Node(ua.NewNumericNodeID(1, 2))
	require.NotNil(t, other)
	require.Empty(t, refsTo(other, ua.NewNumericNodeID(0, id.ObjectsFolder)))
}
