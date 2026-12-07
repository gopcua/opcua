// Copyright 2018-2020 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package ua

import (
	"github.com/gopcua/opcua/errors"
)

// Structure is a structure decoded at runtime from its StructureDefinition
// by DecodeStructure.
type Structure struct {
	// Fields holds the decoded fields in the order of the definition. An
	// optional field that is not present is left out.
	Fields []*StructureFieldValue
}

// StructureFieldValue is a decoded field of a Structure.
//
// Value holds a scalar of a built-in type as the Go type a Variant decodes
// it to, a nested structure as a *Structure, and an array as an []any of
// those. A null array is a nil []any.
type StructureFieldValue struct {
	Name  string
	Value any
}

// DataType describes how the values of a data type that is not a built-in
// type are encoded.
type DataType struct {
	// Definition is the definition of a structure type. Values of the type
	// are decoded into a *Structure.
	Definition *StructureDefinition

	// BuiltinType is the built-in type that values are encoded as when the
	// data type is not a structure, for example TypeIDInt32 for an
	// enumeration or TypeIDDouble for Duration. It is ignored when
	// Definition is set.
	BuiltinType TypeID
}

// DataTypeResolver returns how the values of a data type that is not a
// built-in type are encoded. DecodeStructure calls it for the data type of
// every field that is not a built-in type, for example to look up the
// DataTypeDefinition attribute of a nested structure.
type DataTypeResolver func(dataType *NodeID) (*DataType, error)

// DecodeStructure decodes the binary body of a structure, as returned by
// ExtensionObject.Body, using the definition of its data type, as read from
// the DataTypeDefinition attribute of the data type node.
//
// The data types of fields that are not built-in types are looked up with
// resolve, which can be nil if all fields are built-in types.
//
// Structures and structures with optional fields are supported, with scalar
// and one-dimensional array fields. Unions, structures with subtyped values
// and multi-dimensional array fields return an error.
//
// See OPC 10000-6 §5.2.6 and §5.2.7.
func DecodeStructure(body []byte, def *StructureDefinition, resolve DataTypeResolver) (*Structure, error) {
	d := &structureDecoder{resolve: resolve}
	buf := NewBuffer(body)
	s, err := d.decodeStructure(buf, def, 0)
	if err != nil {
		return nil, err
	}
	// The body holds exactly one structure. Bytes left over mean the
	// definition does not match what the server encoded.
	if buf.Len() > 0 {
		return nil, errors.Errorf("%d bytes left after decoding the structure", buf.Len())
	}
	return s, nil
}

type structureDecoder struct {
	resolve DataTypeResolver
}

func (d *structureDecoder) decodeStructure(buf *Buffer, def *StructureDefinition, depth int) (*Structure, error) {
	// A definition can refer to itself through its fields, so limit the
	// nesting like any other decode.
	if depth > maxDecodeNesting {
		return nil, StatusBadEncodingLimitsExceeded
	}
	if def == nil {
		return nil, errors.New("structure definition is nil")
	}

	var mask uint32
	switch def.StructureType {
	case StructureTypeStructure:
	case StructureTypeStructureWithOptionalFields:
		// Bit n of the mask is set when the n-th optional field is present.
		mask = buf.ReadUint32()
	default:
		return nil, errors.Errorf("structure type %s is not supported", def.StructureType)
	}

	s := &Structure{Fields: make([]*StructureFieldValue, 0, len(def.Fields))}
	var optional int
	for _, f := range def.Fields {
		if def.StructureType == StructureTypeStructureWithOptionalFields && f.IsOptional {
			if optional == 32 {
				return nil, errors.New("structure has more than 32 optional fields")
			}
			present := mask&(1<<optional) != 0
			optional++
			if !present {
				continue
			}
		}

		v, err := d.decodeField(buf, f, depth)
		if err != nil {
			return nil, errors.Errorf("field %s: %w", f.Name, err)
		}
		s.Fields = append(s.Fields, &StructureFieldValue{Name: f.Name, Value: v})
	}
	return s, buf.Error()
}

func (d *structureDecoder) decodeField(buf *Buffer, f *StructureField, depth int) (any, error) {
	switch f.ValueRank {
	case -1:
		return d.decodeValue(buf, f.DataType, depth)
	case 1:
		n := buf.ReadInt32()
		if buf.Error() != nil {
			return nil, buf.Error()
		}
		if n == -1 {
			return []any(nil), nil
		}
		if n < -1 || int(n) > MaxVariantArrayLength {
			return nil, StatusBadEncodingLimitsExceeded
		}
		// n comes off the wire, so do not size the slice by it.
		var vals []any
		for range n {
			v, err := d.decodeValue(buf, f.DataType, depth)
			if err != nil {
				return nil, err
			}
			vals = append(vals, v)
		}
		return vals, nil
	default:
		return nil, errors.Errorf("value rank %d is not supported", f.ValueRank)
	}
}

func (d *structureDecoder) decodeValue(buf *Buffer, dataType *NodeID, depth int) (any, error) {
	if dataType == nil {
		return nil, errors.New("data type is nil")
	}
	if typ, ok := builtinTypeID(dataType); ok {
		return d.decodeBuiltin(buf, typ, depth)
	}

	if d.resolve == nil {
		return nil, errors.Errorf("data type %s is not a built-in type", dataType)
	}
	dt, err := d.resolve(dataType)
	if err != nil {
		return nil, errors.Errorf("resolving data type %s failed: %w", dataType, err)
	}
	if dt == nil {
		return nil, errors.Errorf("data type %s is unknown", dataType)
	}
	// A field of a concrete structure type holds the structure itself, not
	// an extension object.
	if dt.Definition != nil {
		return d.decodeStructure(buf, dt.Definition, depth+1)
	}
	if dt.BuiltinType < TypeIDBoolean || dt.BuiltinType > TypeIDDiagnosticInfo {
		return nil, errors.Errorf("data type %s resolves to invalid built-in type %d", dataType, dt.BuiltinType)
	}
	return d.decodeBuiltin(buf, dt.BuiltinType, depth)
}

func (d *structureDecoder) decodeBuiltin(buf *Buffer, typ TypeID, depth int) (any, error) {
	// Values that nest, like an ExtensionObject or a Variant, continue the
	// nesting count of the structure that holds them.
	buf.depth = depth
	v := new(Variant)
	v.setType(typ)
	val := v.decodeValue(buf)
	return val, buf.Error()
}

// builtinTypeID returns the built-in type of a data type node id. The node
// ids of the built-in data types in namespace 0 are the type ids, with
// Structure (22) encoded as an ExtensionObject and BaseDataType (24) as a
// Variant.
func builtinTypeID(dataType *NodeID) (TypeID, bool) {
	if dataType.Namespace() != 0 {
		return 0, false
	}
	switch dataType.Type() {
	case NodeIDTypeTwoByte, NodeIDTypeFourByte, NodeIDTypeNumeric:
	default:
		return 0, false
	}
	id := dataType.IntID()
	if id < uint32(TypeIDBoolean) || id > uint32(TypeIDDiagnosticInfo) {
		return 0, false
	}
	return TypeID(id), true
}
