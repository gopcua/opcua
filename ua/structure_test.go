// Copyright 2018-2020 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package ua

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gopcua/opcua/errors"
	"github.com/gopcua/opcua/id"
)

func TestDecodeStructure(t *testing.T) {
	inner := &StructureDefinition{
		Fields: []*StructureField{
			{Name: "x", DataType: NewTwoByteNodeID(id.Int32), ValueRank: -1},
		},
	}
	resolve := func(dataType *NodeID) (*DataType, error) {
		switch {
		case dataType.Equal(NewNumericNodeID(2, 100)):
			return &DataType{Definition: inner}, nil
		case dataType.Equal(NewNumericNodeID(2, 200)):
			// an enumeration
			return &DataType{BuiltinType: TypeIDInt32}, nil
		case dataType.Equal(NewFourByteNodeID(0, id.Duration)):
			return &DataType{BuiltinType: TypeIDDouble}, nil
		}
		return nil, nil
	}

	tests := []struct {
		name string
		def  *StructureDefinition
		body []byte
		want *Structure
	}{
		{
			name: "structure",
			def: &StructureDefinition{
				Fields: []*StructureField{
					{Name: "a", DataType: NewTwoByteNodeID(id.Int32), ValueRank: -1},
					{Name: "b", DataType: NewTwoByteNodeID(id.String), ValueRank: -1},
					{Name: "c", DataType: NewTwoByteNodeID(id.Boolean), ValueRank: -1},
				},
			},
			body: []byte{
				// a
				0x01, 0x00, 0x00, 0x00,
				// b
				0x02, 0x00, 0x00, 0x00, 'a', 'b',
				// c
				0x01,
			},
			want: &Structure{Fields: []*StructureFieldValue{
				{Name: "a", Value: int32(1)},
				{Name: "b", Value: "ab"},
				{Name: "c", Value: true},
			}},
		},
		{
			name: "optional fields",
			def: &StructureDefinition{
				StructureType: StructureTypeStructureWithOptionalFields,
				Fields: []*StructureField{
					{Name: "a", DataType: NewTwoByteNodeID(id.Int32), ValueRank: -1},
					{Name: "b", DataType: NewTwoByteNodeID(id.Int32), ValueRank: -1, IsOptional: true},
					{Name: "c", DataType: NewTwoByteNodeID(id.Int32), ValueRank: -1, IsOptional: true},
				},
			},
			body: []byte{
				// EncodingMask, only c is present
				0x02, 0x00, 0x00, 0x00,
				// a
				0x01, 0x00, 0x00, 0x00,
				// c
				0x03, 0x00, 0x00, 0x00,
			},
			want: &Structure{Fields: []*StructureFieldValue{
				{Name: "a", Value: int32(1)},
				{Name: "c", Value: int32(3)},
			}},
		},
		{
			name: "arrays",
			def: &StructureDefinition{
				Fields: []*StructureField{
					{Name: "a", DataType: NewTwoByteNodeID(id.Int32), ValueRank: 1},
					{Name: "b", DataType: NewTwoByteNodeID(id.Int32), ValueRank: 1},
					{Name: "c", DataType: NewTwoByteNodeID(id.Int32), ValueRank: 1},
				},
			},
			body: []byte{
				// a
				0x02, 0x00, 0x00, 0x00,
				0x01, 0x00, 0x00, 0x00,
				0x02, 0x00, 0x00, 0x00,
				// b, empty
				0x00, 0x00, 0x00, 0x00,
				// c, null
				0xff, 0xff, 0xff, 0xff,
			},
			want: &Structure{Fields: []*StructureFieldValue{
				{Name: "a", Value: []any{int32(1), int32(2)}},
				{Name: "b", Value: []any(nil)},
				{Name: "c", Value: []any(nil)},
			}},
		},
		{
			name: "resolved data types",
			def: &StructureDefinition{
				Fields: []*StructureField{
					{Name: "inner", DataType: NewNumericNodeID(2, 100), ValueRank: -1},
					{Name: "inners", DataType: NewNumericNodeID(2, 100), ValueRank: 1},
					{Name: "mode", DataType: NewNumericNodeID(2, 200), ValueRank: -1},
					{Name: "timeout", DataType: NewFourByteNodeID(0, id.Duration), ValueRank: -1},
				},
			},
			body: []byte{
				// inner
				0x07, 0x00, 0x00, 0x00,
				// inners
				0x01, 0x00, 0x00, 0x00,
				0x08, 0x00, 0x00, 0x00,
				// mode
				0x02, 0x00, 0x00, 0x00,
				// timeout
				0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xf8, 0x3f,
			},
			want: &Structure{Fields: []*StructureFieldValue{
				{Name: "inner", Value: &Structure{Fields: []*StructureFieldValue{{Name: "x", Value: int32(7)}}}},
				{Name: "inners", Value: []any{&Structure{Fields: []*StructureFieldValue{{Name: "x", Value: int32(8)}}}}},
				{Name: "mode", Value: int32(2)},
				{Name: "timeout", Value: 1.5},
			}},
		},
		{
			name: "abstract data type",
			def: &StructureDefinition{
				Fields: []*StructureField{
					{Name: "a", DataType: NewTwoByteNodeID(id.BaseDataType), ValueRank: -1},
				},
			},
			body: []byte{
				// a, a Variant of an Int32
				0x06, 0x05, 0x00, 0x00, 0x00,
			},
			want: &Structure{Fields: []*StructureFieldValue{
				{Name: "a", Value: MustVariant(int32(5))},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := DecodeStructure(tt.body, tt.def, resolve)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestDecodeStructureExtensionObjectBody(t *testing.T) {
	b := []byte{
		// TypeID ns=2;i=5001
		0x01, 0x02, 0x89, 0x13,
		// EncodingMask
		0x01,
		// Length
		0x09, 0x00, 0x00, 0x00,
		// a
		0x2a, 0x00, 0x00, 0x00,
		// b
		0x01, 0x00, 0x00, 0x00, 'x',
	}
	def := &StructureDefinition{
		Fields: []*StructureField{
			{Name: "a", DataType: NewTwoByteNodeID(id.Int32), ValueRank: -1},
			{Name: "b", DataType: NewTwoByteNodeID(id.String), ValueRank: -1},
		},
	}

	var eo ExtensionObject
	_, err := eo.Decode(b)
	require.NoError(t, err)
	require.Nil(t, eo.Value)

	got, err := DecodeStructure(eo.Body(), def, nil)
	require.NoError(t, err)
	want := &Structure{Fields: []*StructureFieldValue{
		{Name: "a", Value: int32(42)},
		{Name: "b", Value: "x"},
	}}
	require.Equal(t, want, got)
}

func TestDecodeStructureErrors(t *testing.T) {
	int32Field := []*StructureField{
		{Name: "a", DataType: NewTwoByteNodeID(id.Int32), ValueRank: -1},
	}
	custom := []*StructureField{
		{Name: "a", DataType: NewNumericNodeID(2, 100), ValueRank: -1},
	}
	// a structure whose only field is the structure itself
	recursive := &StructureDefinition{Fields: custom}

	tests := []struct {
		name    string
		def     *StructureDefinition
		resolve DataTypeResolver
		body    []byte
		want    string
		wantIs  error
	}{
		{
			name: "bytes left over",
			def:  &StructureDefinition{Fields: int32Field},
			body: []byte{0x01, 0x00, 0x00, 0x00, 0x02},
			want: "1 bytes left after decoding the structure",
		},
		{
			name:   "body too short",
			def:    &StructureDefinition{Fields: int32Field},
			body:   []byte{0x01, 0x00},
			wantIs: io.ErrUnexpectedEOF,
		},
		{
			name: "no resolver",
			def:  &StructureDefinition{Fields: custom},
			body: []byte{0x01, 0x00, 0x00, 0x00},
			want: "data type ns=2;i=100 is not a built-in type",
		},
		{
			name: "unknown data type",
			def:  &StructureDefinition{Fields: custom},
			resolve: func(*NodeID) (*DataType, error) {
				return nil, nil
			},
			body: []byte{0x01, 0x00, 0x00, 0x00},
			want: "data type ns=2;i=100 is unknown",
		},
		{
			name: "resolver error",
			def:  &StructureDefinition{Fields: custom},
			resolve: func(*NodeID) (*DataType, error) {
				return nil, StatusBadNodeIDUnknown
			},
			body:   []byte{0x01, 0x00, 0x00, 0x00},
			wantIs: StatusBadNodeIDUnknown,
		},
		{
			name: "invalid built-in type",
			def:  &StructureDefinition{Fields: custom},
			resolve: func(*NodeID) (*DataType, error) {
				return &DataType{}, nil
			},
			body: []byte{0x01, 0x00, 0x00, 0x00},
			want: "data type ns=2;i=100 resolves to invalid built-in type 0",
		},
		{
			name: "union",
			def:  &StructureDefinition{StructureType: StructureTypeUnion, Fields: int32Field},
			body: []byte{0x01, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00},
			want: "structure type StructureTypeUnion is not supported",
		},
		{
			name: "multi-dimensional array",
			def: &StructureDefinition{Fields: []*StructureField{
				{Name: "a", DataType: NewTwoByteNodeID(id.Int32), ValueRank: 2},
			}},
			want: "field a: opcua: value rank 2 is not supported",
		},
		{
			name: "array too long",
			def: &StructureDefinition{Fields: []*StructureField{
				{Name: "a", DataType: NewTwoByteNodeID(id.Int32), ValueRank: 1},
			}},
			body:   []byte{0x00, 0x00, 0x01, 0x00},
			wantIs: StatusBadEncodingLimitsExceeded,
		},
		{
			name: "recursive definition",
			def:  recursive,
			resolve: func(*NodeID) (*DataType, error) {
				return &DataType{Definition: recursive}, nil
			},
			wantIs: StatusBadEncodingLimitsExceeded,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := DecodeStructure(tt.body, tt.def, tt.resolve)
			if tt.wantIs != nil {
				require.True(t, errors.Is(err, tt.wantIs), "got %v", err)
				return
			}
			require.ErrorContains(t, err, tt.want)
		})
	}
}
