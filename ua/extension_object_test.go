// Copyright 2018-2020 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package ua

import (
	"encoding/binary"
	"io"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExtensionObject(t *testing.T) {
	cases := []CodecTestCase{
		{
			Name:   "anonymous-user-identity-token",
			Struct: NewExtensionObject(&AnonymousIdentityToken{PolicyID: "anonymous"}),
			Bytes: []byte{
				// TypeID
				0x01, 0x00, 0x41, 0x01,
				// EncodingMask
				0x01,
				// Length
				0x0d, 0x00, 0x00, 0x00,
				// AnonymousIdentityToken
				0x09, 0x00, 0x00, 0x00, 0x61, 0x6e, 0x6f, 0x6e, 0x79, 0x6d, 0x6f, 0x75, 0x73,
			},
		},
	}
	RunCodecTest(t, cases)
}

// OPC 10000-6 §5.2.2.15, Table 25: "The length shall be specified if the body is encoded" - a negative length cannot be satisfied (see ReadN).
func TestExtensionObjectDecodeRejectsNegativeInt32BodyLength(t *testing.T) {
	for _, n := range []uint32{0x80000000} {
		d := []byte{
			// TypeID
			0x00, 0x00,
			// EncodingMask: ExtensionObjectBinary
			0x01,
			// Length
			byte(n), byte(n >> 8), byte(n >> 16), byte(n >> 24),
		}
		var e ExtensionObject
		_, err := e.Decode(d)
		require.Equal(t, io.ErrUnexpectedEOF, err)
	}
}

func TestExtensionObjectUnknownType(t *testing.T) {
	// ns=2;i=1234 is not registered, so the body cannot be decoded.
	typeID := NewFourByteExpandedNodeID(2, 1234)
	body := []byte{0x2a, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
	bytes := []byte{
		// TypeID
		0x01, 0x02, 0xd2, 0x04,
		// EncodingMask
		0x01,
		// Length
		0x08, 0x00, 0x00, 0x00,
		// Body
		0x2a, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	}

	RunCodecTest(t, []CodecTestCase{
		{
			Name: "unknown-type-keeps-body",
			Struct: &ExtensionObject{
				EncodingMask: ExtensionObjectBinary,
				TypeID:       typeID,
				body:         string(body),
				hasBody:      true,
			},
			Bytes: bytes,
		},
	})

	t.Run("body does not alias the input", func(t *testing.T) {
		b := slices.Clone(bytes)
		var e ExtensionObject
		_, err := e.Decode(b)
		require.NoError(t, err)
		require.Nil(t, e.Value)
		require.Equal(t, body, e.Body())

		b[9] = 0xff
		require.Equal(t, body, e.Body())

		e.Body()[0] = 0xff
		require.Equal(t, body, e.Body())
	})

	t.Run("decoded value has no body", func(t *testing.T) {
		e := &ExtensionObject{body: string(body), hasBody: true}
		b, err := NewExtensionObject(&AnonymousIdentityToken{PolicyID: "anonymous"}).Encode()
		require.NoError(t, err)
		_, err = e.Decode(b)
		require.NoError(t, err)
		require.IsType(t, &AnonymousIdentityToken{}, e.Value)
		require.Nil(t, e.Body())
	})

	t.Run("empty object has no body", func(t *testing.T) {
		var e ExtensionObject
		_, err := e.Decode([]byte{0x00, 0x00, 0x00})
		require.NoError(t, err)
		require.Nil(t, e.Value)
		require.Nil(t, e.Body())
	})
}

func unknownExtensionObjectBytes(body []byte) []byte {
	b := []byte{0x01, 0x02, 0x60, 0xea, ExtensionObjectBinary, 0, 0, 0, 0}
	binary.LittleEndian.PutUint32(b[5:], uint32(len(body)))
	return append(b, body...)
}

// TestExtensionObjectBody keeps a body of an unknown type, also an empty one,
// through UpdateMask and Encode.
func TestExtensionObjectBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{name: "nonempty", body: []byte{0, 0xff, 1, 2, 3}},
		{name: "empty", body: []byte{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := unknownExtensionObjectBytes(tc.body)
			var e ExtensionObject
			n, err := e.Decode(append(wire, 0xab))
			require.NoError(t, err)
			require.Equal(t, len(wire), n)
			require.Equal(t, NewFourByteExpandedNodeID(2, 60000), e.TypeID)
			require.Equal(t, uint8(ExtensionObjectBinary), e.EncodingMask)
			require.Nil(t, e.Value)
			require.NotNil(t, e.Body())
			require.Equal(t, tc.body, e.Body())

			e.UpdateMask()
			require.Equal(t, uint8(ExtensionObjectBinary), e.EncodingMask)
			got, err := e.Encode()
			require.NoError(t, err)
			require.Equal(t, wire, got)
		})
	}
}

// TestExtensionObjectDecodeReset decodes into an extension object that holds
// a value or a body from an earlier decode.
func TestExtensionObjectDecodeReset(t *testing.T) {
	known := NewExtensionObject(&AnonymousIdentityToken{PolicyID: "anonymous"})
	knownWire, err := known.Encode()
	require.NoError(t, err)
	xml := XMLElement("<vendor/>")
	xmlObject := NewExtensionObject(&xml)
	xmlWire, err := xmlObject.Encode()
	require.NoError(t, err)

	for _, tc := range []struct {
		name  string
		wire  []byte
		value interface{}
		raw   []byte
	}{
		{name: "empty-object", wire: []byte{0, 0, ExtensionObjectEmpty}},
		{name: "null-body", wire: []byte{1, 2, 0x60, 0xea, ExtensionObjectBinary, 0xff, 0xff, 0xff, 0xff}},
		{name: "empty-unknown-body", wire: unknownExtensionObjectBytes(nil), raw: []byte{}},
		{name: "empty-known-body", wire: []byte{1, 0, 0x41, 1, ExtensionObjectBinary, 0, 0, 0, 0}},
		{name: "unknown", wire: unknownExtensionObjectBytes([]byte{7}), raw: []byte{7}},
		{name: "known", wire: knownWire, value: known.Value},
		{name: "xml", wire: xmlWire, value: &xml},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, previous := range [][]byte{knownWire, unknownExtensionObjectBytes([]byte{1, 2})} {
				var e ExtensionObject
				_, err := e.Decode(previous)
				require.NoError(t, err)
				n, err := e.Decode(tc.wire)
				require.NoError(t, err)
				require.Equal(t, len(tc.wire), n)
				require.Equal(t, tc.value, e.Value)
				require.Equal(t, tc.raw, e.Body())
			}
		})
	}
}

func TestExtensionObjectBodyErrors(t *testing.T) {
	wire := unknownExtensionObjectBytes([]byte{1, 2, 3})
	for n := 0; n < len(wire); n++ {
		e := ExtensionObject{Value: &AnonymousIdentityToken{}, body: "\x09", hasBody: true}
		_, err := e.Decode(wire[:n])
		require.ErrorIs(t, err, io.ErrUnexpectedEOF, "prefix length %d", n)
		require.Nil(t, e.Value)
		require.Nil(t, e.Body())
	}

	// The complete body still contains a truncated registered structure.
	malformed := []byte{1, 0, 0x41, 1, ExtensionObjectBinary, 4, 0, 0, 0, 1, 0, 0, 0}
	var e ExtensionObject
	_, err := e.Decode(malformed)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.IsType(t, &AnonymousIdentityToken{}, e.Value)
	require.Nil(t, e.Body())
}

// TestExtensionObjectDecodedValuePreferred sets a body next to a value:
// UpdateMask and Encode go by the value.
func TestExtensionObjectDecodedValuePreferred(t *testing.T) {
	xml := XMLElement("<vendor/>")
	for _, value := range []interface{}{&AnonymousIdentityToken{PolicyID: "anonymous"}, &xml} {
		e := NewExtensionObject(value)
		want, err := e.Encode()
		require.NoError(t, err)
		e.body, e.hasBody = "\xff", true
		e.UpdateMask()
		got, err := e.Encode()
		require.NoError(t, err)
		require.Equal(t, want, got)

		var decoded ExtensionObject
		_, err = decoded.Decode(got)
		require.NoError(t, err)
		require.Equal(t, value, decoded.Value)
		require.Nil(t, decoded.Body())
	}
}

// emptyValueStruct has no fields, so it encodes to an empty body.
type emptyValueStruct struct{}

// TestExtensionObjectEmptyBodyOfValueRegisteredType decodes an empty body of
// a type registered by value rather than by pointer. Deciding whether to keep
// the empty body must not instantiate the type, which panics for a value.
func TestExtensionObjectEmptyBodyOfValueRegisteredType(t *testing.T) {
	RegisterExtensionObject(NewFourByteNodeID(2, 60002), emptyValueStruct{})
	wire := []byte{0x01, 0x02, 0x62, 0xea, ExtensionObjectBinary, 0, 0, 0, 0}
	var e ExtensionObject
	n, err := e.Decode(wire)
	require.NoError(t, err)
	require.Equal(t, len(wire), n)
	require.Nil(t, e.Value)
	require.Nil(t, e.Body())
}

// OPC 10000-6 §5.2.2.15: an XML body is the UTF-8 XmlElement and the Length
// is its only length prefix. The OPC Foundation .NET stack sends these, for
// example in the Variant arrays of its reference Sample Server.
func TestExtensionObjectXML(t *testing.T) {
	xml := XMLElement("<a>b</a>")
	RunCodecTest(t, []CodecTestCase{
		{
			Name: "xml-body",
			Struct: &ExtensionObject{
				EncodingMask: ExtensionObjectXML,
				TypeID:       NewFourByteExpandedNodeID(2, 5000),
				Value:        &xml,
			},
			Bytes: []byte{
				// TypeID
				0x01, 0x02, 0x88, 0x13,
				// EncodingMask
				0x02,
				// Length
				0x08, 0x00, 0x00, 0x00,
				// Body: the XML itself, no second length prefix
				0x3c, 0x61, 0x3e, 0x62, 0x3c, 0x2f, 0x61, 0x3e,
			},
		},
	})

	// The decoder must consume exactly the body, so what follows the
	// extension object in a Variant array still decodes.
	t.Run("in a variant array", func(t *testing.T) {
		b := []byte{
			// Variant: array of Variant, 2 elements
			0x98, 0x02, 0x00, 0x00, 0x00,
			// element 0: ExtensionObject with an XML body
			0x16, 0x01, 0x02, 0x88, 0x13, 0x02, 0x08, 0x00, 0x00, 0x00,
			0x3c, 0x61, 0x3e, 0x62, 0x3c, 0x2f, 0x61, 0x3e,
			// element 1: Int32 7
			0x06, 0x07, 0x00, 0x00, 0x00,
		}
		v := new(Variant)
		n, err := v.Decode(b)
		require.NoError(t, err)
		require.Equal(t, len(b), n)
		vs, ok := v.Value().([]*Variant)
		require.True(t, ok, "%T", v.Value())
		require.Len(t, vs, 2)
		eo, ok := vs[0].Value().(*ExtensionObject)
		require.True(t, ok, "%T", vs[0].Value())
		require.Equal(t, &xml, eo.Value)
		require.Equal(t, int32(7), vs[1].Value())

		out, err := v.Encode()
		require.NoError(t, err)
		require.Equal(t, b, out)
	})
}
