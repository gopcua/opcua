// Copyright 2018-2020 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package ua

import (
	"encoding/binary"
	"fmt"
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
				bodyKind:     keptBody,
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
		e := &ExtensionObject{body: string(body), bodyKind: keptBody}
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
		{name: "empty-known-body", wire: []byte{1, 0, 0x41, 1, ExtensionObjectBinary, 0, 0, 0, 0}, raw: []byte{}},
		{name: "unknown", wire: unknownExtensionObjectBytes([]byte{7}), raw: []byte{7}},
		{name: "known", wire: knownWire, value: known.Value},
		{name: "xml", wire: xmlWire, value: &xml},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nullWire := []byte{1, 2, 0x60, 0xea, ExtensionObjectBinary, 0xff, 0xff, 0xff, 0xff}
			emptyXMLWire := []byte{1, 2, 0x60, 0xea, ExtensionObjectXML, 0, 0, 0, 0}
			for _, previous := range [][]byte{knownWire, unknownExtensionObjectBytes([]byte{1, 2}), nullWire, emptyXMLWire} {
				var e ExtensionObject
				_, err := e.Decode(previous)
				require.NoError(t, err)
				n, err := e.Decode(tc.wire)
				require.NoError(t, err)
				require.Equal(t, len(tc.wire), n)
				require.Equal(t, tc.value, e.Value)
				require.Equal(t, tc.raw, e.Body())
				got, err := e.Encode()
				require.NoError(t, err)
				require.Equal(t, tc.wire, got)
			}
		})
	}
}

func TestExtensionObjectBodyErrors(t *testing.T) {
	wire := unknownExtensionObjectBytes([]byte{1, 2, 3})
	for n := 0; n < len(wire); n++ {
		e := ExtensionObject{Value: &AnonymousIdentityToken{}, body: "\x09", bodyKind: keptBody}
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
		e.body, e.bodyKind = "\xff", keptBody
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

// emptyStruct has no fields, so its value encodes to an empty body.
type emptyStruct struct{}

func init() {
	RegisterExtensionObject(NewFourByteNodeID(2, 60002), new(emptyStruct))
}

// TestExtensionObjectDecodesToWhatEncodes decodes the bodies an extension
// object can carry, for a type that is not registered, a registered type
// with fields and a registered type without fields. Each either fails to
// decode or encodes to the bytes it was decoded from.
func TestExtensionObjectDecodesToWhatEncodes(t *testing.T) {
	unknown := []byte{1, 2, 0x60, 0xea}
	withFields := []byte{1, 0, 0x41, 1} // AnonymousIdentityToken
	noFields := []byte{1, 2, 0x62, 0xea}
	token, err := Encode(&AnonymousIdentityToken{PolicyID: "anonymous"})
	require.NoError(t, err)
	xml, err := Encode(XMLElement("<vendor/>"))
	require.NoError(t, err)

	wire := func(typeID []byte, mask byte, body []byte) []byte {
		b := append(slices.Clone(typeID), mask)
		b = binary.LittleEndian.AppendUint32(b, uint32(len(body)))
		return append(b, body...)
	}
	// withLength is a packet whose Length says length and that has no body.
	withLength := func(typeID []byte, mask byte, length uint32) []byte {
		return binary.LittleEndian.AppendUint32(append(slices.Clone(typeID), mask), length)
	}

	type tc struct {
		name    string
		wire    []byte
		wantErr error
	}
	var cases []tc
	for _, typ := range []struct {
		name string
		id   []byte
	}{{"unknown", unknown}, {"with-fields", withFields}, {"no-fields", noFields}} {
		for _, mask := range []byte{ExtensionObjectBinary, ExtensionObjectXML} {
			cases = append(cases,
				tc{name: fmt.Sprintf("%s/mask-%d/empty", typ.name, mask), wire: wire(typ.id, mask, []byte{})},
				tc{name: fmt.Sprintf("%s/mask-%d/null", typ.name, mask), wire: withLength(typ.id, mask, 0xffffffff)},
			)
		}
		cases = append(cases, tc{name: typ.name + "/xml", wire: wire(typ.id, ExtensionObjectXML, xml)})
	}
	cases = append(cases,
		tc{name: "unknown/body", wire: wire(unknown, ExtensionObjectBinary, []byte{7})},
		tc{name: "with-fields/body", wire: wire(withFields, ExtensionObjectBinary, token)},
		tc{name: "with-fields/truncated", wire: wire(withFields, ExtensionObjectBinary, []byte{1, 0, 0, 0}), wantErr: io.ErrUnexpectedEOF},
		tc{name: "mask-3", wire: wire(unknown, 3, []byte{}), wantErr: StatusBadDecodingError},
		tc{name: "mask-255", wire: withLength(withFields, 255, 0xffffffff), wantErr: StatusBadDecodingError},
		tc{name: "length--2", wire: withLength(withFields, ExtensionObjectBinary, 0xfffffffe), wantErr: io.ErrUnexpectedEOF},
		tc{name: "length-beyond-the-packet", wire: withLength(unknown, ExtensionObjectBinary, 0x7fffffff), wantErr: io.ErrUnexpectedEOF},
	)

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var e ExtensionObject
			n, err := e.Decode(c.wire)
			if c.wantErr != nil {
				require.ErrorIs(t, err, c.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, len(c.wire), n)
			got, err := e.Encode()
			require.NoError(t, err)
			require.Equal(t, c.wire, got)

			e.UpdateMask()
			got, err = e.Encode()
			require.NoError(t, err)
			require.Equal(t, c.wire, got, "after UpdateMask")

			// The same object inside a Variant.
			variant, err := Encode(MustVariant(&e))
			require.NoError(t, err)
			var v Variant
			_, err = Decode(variant, &v)
			require.NoError(t, err)
			got, err = Encode(&v)
			require.NoError(t, err)
			require.Equal(t, variant, got, "in a Variant")
		})
	}
}

func TestExtensionObjectEmptyBodyOfTypeWithoutFields(t *testing.T) {
	var e ExtensionObject
	_, err := e.Decode([]byte{1, 2, 0x62, 0xea, ExtensionObjectBinary, 0, 0, 0, 0})
	require.NoError(t, err)
	require.Equal(t, &emptyStruct{}, e.Value)
	require.Nil(t, e.Body())
}

func TestExtensionObjectWithoutValueDoesNotEncode(t *testing.T) {
	e := &ExtensionObject{TypeID: NewFourByteExpandedNodeID(0, 321), EncodingMask: ExtensionObjectBinary}
	_, err := e.Encode()
	require.Error(t, err)
}
