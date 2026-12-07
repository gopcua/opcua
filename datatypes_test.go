// Copyright 2018-2020 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package opcua

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/server/attrs"
	"github.com/gopcua/opcua/ua"
)

func TestDataTypesDecode(t *testing.T) {
	endpoint, ns := startDataTypesServer(t)
	c := connectDataTypesClient(t, endpoint)
	d := NewDataTypes(c)

	eo := extensionObjectWithBody(t, ua.NewStringNodeID(ns, "Point.Binary"), []byte{
		// x
		0x01, 0x00, 0x00, 0x00,
		// mode
		0x02, 0x00, 0x00, 0x00,
		// temperature
		0x00, 0x00, 0x00, 0x00, 0x00, 0x80, 0x35, 0x40,
		// inner.y
		0x03, 0x00, 0x00, 0x00,
	})
	want := &ua.Structure{Fields: []*ua.StructureFieldValue{
		{Name: "x", Value: int32(1)},
		{Name: "mode", Value: int32(2)},
		{Name: "temperature", Value: 21.5},
		{Name: "inner", Value: &ua.Structure{Fields: []*ua.StructureFieldValue{{Name: "y", Value: int32(3)}}}},
	}}

	ctx := context.Background()
	got, err := d.Decode(ctx, eo)
	require.NoError(t, err)
	require.Equal(t, want, got)

	// The definitions are cached, so decoding again needs no connection.
	require.NoError(t, c.Close(ctx))
	got, err = d.Decode(ctx, eo)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestDataTypesDecodeErrors(t *testing.T) {
	endpoint, ns := startDataTypesServer(t)
	c := connectDataTypesClient(t, endpoint)
	d := NewDataTypes(c)
	ctx := context.Background()

	t.Run("no body", func(t *testing.T) {
		_, err := d.Decode(ctx, &ua.ExtensionObject{TypeID: ua.NewTwoByteExpandedNodeID(0)})
		require.ErrorContains(t, err, "extension object has no undecoded body")
	})

	t.Run("unknown encoding", func(t *testing.T) {
		eo := extensionObjectWithBody(t, ua.NewStringNodeID(ns, "Missing.Binary"), []byte{0x01})
		_, err := d.Decode(ctx, eo)
		require.ErrorContains(t, err, "has 0 data types, expected 1")
	})

	t.Run("concrete structure without definition", func(t *testing.T) {
		_, err := d.DataType(ctx, ua.NewStringNodeID(ns, "Shape"))
		require.ErrorContains(t, err, "server provides no DataTypeDefinition for structure")
	})

	t.Run("concrete structure with a definition on its supertype only", func(t *testing.T) {
		_, err := d.DataType(ctx, ua.NewStringNodeID(ns, "Circle"))
		require.ErrorContains(t, err, "server provides no DataTypeDefinition for structure")
	})
}

// A field of an abstract structure type holds a subtype in an extension
// object, also when the server provides a definition for the abstract type.
func TestDataTypesAbstractStructure(t *testing.T) {
	endpoint, ns := startDataTypesServer(t)
	c := connectDataTypesClient(t, endpoint)
	d := NewDataTypes(c)

	dt, err := d.DataType(context.Background(), ua.NewStringNodeID(ns, "Base"))
	require.NoError(t, err)
	require.Equal(t, &ua.DataType{BuiltinType: ua.TypeIDExtensionObject}, dt)
}

// startDataTypesServer starts a server with the data types of a Point
// structure. It retries on a fresh port because server.New fixes the listen
// address from its first endpoint.
func startDataTypesServer(t *testing.T) (string, uint16) {
	t.Helper()

	const attempts = 5
	for range attempts {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		port := l.Addr().(*net.TCPAddr).Port
		require.NoError(t, l.Close())

		s := server.New(
			server.EndPoint("127.0.0.1", port),
			server.EnableSecurity("None", ua.MessageSecurityModeNone),
			server.EnableAuthMode(ua.UserTokenTypeAnonymous),
		)
		nodeNS := server.NewNodeNameSpace(s, "DataTypes")
		s.AddNamespace(nodeNS)
		addDataTypeNodes(nodeNS)

		if err := s.Start(context.Background()); err != nil {
			t.Logf("server did not start on port %d, retrying on a fresh port: %v", port, err)
			_ = s.Close()
			continue
		}
		t.Cleanup(func() { _ = s.Close() })
		return fmt.Sprintf("opc.tcp://127.0.0.1:%d", port), nodeNS.ID()
	}
	t.Fatalf("no free port survived long enough to start the server in %d attempts", attempts)
	return "", 0
}

// addDataTypeNodes adds a Point structure with a field of every kind of data
// type that needs a lookup: an enumeration, a subtype of a built-in type and
// a nested structure. Shape is a structure without a definition, Base an
// abstract structure with one and Circle a subtype of Inner without its own.
func addDataTypeNodes(nodeNS *server.NodeNameSpace) {
	ns := nodeNS.ID()
	nodeID := func(name string) *ua.NodeID { return ua.NewStringNodeID(ns, name) }
	// The server only returns references with a browse name, display name
	// and type definition.
	inverse := func(refType uint32, target *ua.NodeID) *ua.ReferenceDescription {
		return &ua.ReferenceDescription{
			ReferenceTypeID: ua.NewNumericNodeID(0, refType),
			IsForward:       false,
			NodeID:          ua.NewExpandedNodeID(target, "", 0),
			BrowseName:      attrs.BrowseName(target.String()),
			DisplayName:     attrs.DisplayName(target.String(), ""),
			NodeClass:       ua.NodeClassDataType,
			TypeDefinition:  ua.NewTwoByteExpandedNodeID(0),
		}
	}
	addType := func(name string, abstract bool, def any, refs ...*ua.ReferenceDescription) {
		attributes := map[ua.AttributeID]*ua.DataValue{
			ua.AttributeIDNodeClass:  server.DataValueFromValue(uint32(ua.NodeClassDataType)),
			ua.AttributeIDBrowseName: server.DataValueFromValue(attrs.BrowseName(name)),
			ua.AttributeIDIsAbstract: server.DataValueFromValue(abstract),
		}
		if def != nil {
			attributes[ua.AttributeIDDataTypeDefinition] = server.DataValueFromValue(ua.NewExtensionObject(def))
		}
		nodeNS.AddNode(server.NewNode(nodeID(name), attributes, refs, nil))
	}
	add := func(name string, def any, refs ...*ua.ReferenceDescription) {
		addType(name, false, def, refs...)
	}
	field := func(name string, dataType *ua.NodeID) *ua.StructureField {
		return &ua.StructureField{Name: name, DataType: dataType, ValueRank: -1}
	}

	add("Point", &ua.StructureDefinition{
		DefaultEncodingID: nodeID("Point.Binary"),
		Fields: []*ua.StructureField{
			field("x", ua.NewTwoByteNodeID(id.Int32)),
			field("mode", nodeID("Mode")),
			field("temperature", nodeID("Celsius")),
			field("inner", nodeID("Inner")),
		},
	})
	nodeNS.AddNode(server.NewNode(
		nodeID("Point.Binary"),
		map[ua.AttributeID]*ua.DataValue{
			ua.AttributeIDNodeClass:  server.DataValueFromValue(uint32(ua.NodeClassObject)),
			ua.AttributeIDBrowseName: server.DataValueFromValue(attrs.BrowseName("Default Binary")),
		},
		[]*ua.ReferenceDescription{inverse(id.HasEncoding, nodeID("Point"))},
		nil,
	))
	add("Mode", &ua.EnumDefinition{Fields: []*ua.EnumField{{Value: 2, Name: "Auto"}}})
	add("Celsius", nil, inverse(id.HasSubtype, ua.NewTwoByteNodeID(id.Double)))
	add("Inner", &ua.StructureDefinition{Fields: []*ua.StructureField{field("y", ua.NewTwoByteNodeID(id.Int32))}})
	add("Shape", nil, inverse(id.HasSubtype, ua.NewTwoByteNodeID(id.Structure)))
	addType("Base", true, &ua.StructureDefinition{Fields: []*ua.StructureField{field("z", ua.NewTwoByteNodeID(id.Int32))}})
	add("Circle", nil, inverse(id.HasSubtype, nodeID("Inner")))
}

func connectDataTypesClient(t *testing.T, endpoint string) *Client {
	t.Helper()

	c, err := NewClient(endpoint, SecurityMode(ua.MessageSecurityModeNone))
	require.NoError(t, err)
	require.NoError(t, c.Connect(context.Background()))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = c.Close(ctx)
	})
	return c
}

// extensionObjectWithBody decodes an extension object of an unregistered type
// with the given encoding id and body.
func extensionObjectWithBody(t *testing.T, encoding *ua.NodeID, body []byte) *ua.ExtensionObject {
	t.Helper()

	buf := ua.NewBuffer(nil)
	buf.WriteStruct(ua.NewExpandedNodeID(encoding, "", 0))
	buf.WriteByte(ua.ExtensionObjectBinary)
	buf.WriteUint32(uint32(len(body)))
	buf.Write(body)
	require.NoError(t, buf.Error())

	eo := new(ua.ExtensionObject)
	_, err := eo.Decode(buf.Bytes())
	require.NoError(t, err)
	return eo
}
