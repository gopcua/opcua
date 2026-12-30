// Copyright 2018-2020 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package opcua

import (
	"context"
	"sync"

	"github.com/gopcua/opcua/errors"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
)

// maxSubtypeDepth limits how far DataType follows the HasSubtype references
// of a data type without a definition towards a built-in type, so that a
// server with a cyclic type hierarchy cannot keep it busy.
const maxSubtypeDepth = 32

// DataTypes decodes extension objects whose data type is not registered with
// ua.RegisterExtensionObject, using the data type definitions the server
// provides. Definitions are read from the server once and cached.
//
// DataTypes is safe for concurrent use.
type DataTypes struct {
	c *Client

	mu sync.Mutex
	// encodings maps the id of an encoding node to its data type.
	encodings map[string]*ua.NodeID
	types     map[string]*ua.DataType
}

// NewDataTypes returns a DataTypes that reads definitions with c.
func NewDataTypes(c *Client) *DataTypes {
	return &DataTypes{
		c:         c,
		encodings: make(map[string]*ua.NodeID),
		types:     make(map[string]*ua.DataType),
	}
}

// Decode decodes the body of an extension object whose data type is not
// registered, using the DataTypeDefinition of its data type and of the data
// types of its fields.
func (d *DataTypes) Decode(ctx context.Context, eo *ua.ExtensionObject) (*ua.Structure, error) {
	body := eo.Body()
	if body == nil {
		return nil, errors.New("extension object has no undecoded body")
	}

	dataType, err := d.encodingDataType(ctx, eo.TypeID.NodeID)
	if err != nil {
		return nil, err
	}
	dt, err := d.DataType(ctx, dataType)
	if err != nil {
		return nil, err
	}
	if dt.Definition == nil {
		return nil, errors.Errorf("data type %s is not a structure", dataType)
	}

	resolve := func(dataType *ua.NodeID) (*ua.DataType, error) {
		return d.DataType(ctx, dataType)
	}
	return ua.DecodeStructure(body, dt.Definition, resolve)
}

// DataType returns how the values of a data type are encoded. It reads the
// DataTypeDefinition attribute of the data type and, for a data type without
// a definition, follows its HasSubtype references up to a built-in type.
// An enumeration is encoded as an Int32.
func (d *DataTypes) DataType(ctx context.Context, dataType *ua.NodeID) (*ua.DataType, error) {
	if dt := builtinDataType(dataType); dt != nil {
		return dt, nil
	}

	key := dataType.String()
	d.mu.Lock()
	dt, ok := d.types[key]
	d.mu.Unlock()
	if ok {
		return dt, nil
	}

	dt, err := d.readDataType(ctx, dataType)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.types[key] = dt
	d.mu.Unlock()
	return dt, nil
}

// encodingDataType returns the data type of an encoding node, the type id of
// an extension object, through its inverse HasEncoding reference.
func (d *DataTypes) encodingDataType(ctx context.Context, encoding *ua.NodeID) (*ua.NodeID, error) {
	key := encoding.String()
	d.mu.Lock()
	dataType, ok := d.encodings[key]
	d.mu.Unlock()
	if ok {
		return dataType, nil
	}

	refs, err := d.c.Node(encoding).References(ctx, id.HasEncoding, ua.BrowseDirectionInverse, ua.NodeClassDataType, false)
	if err != nil {
		return nil, errors.Errorf("browsing encoding %s failed: %w", encoding, err)
	}
	if len(refs) != 1 {
		return nil, errors.Errorf("encoding %s has %d data types, expected 1", encoding, len(refs))
	}
	dataType = refs[0].NodeID.NodeID

	d.mu.Lock()
	d.encodings[key] = dataType
	d.mu.Unlock()
	return dataType, nil
}

func (d *DataTypes) readDataType(ctx context.Context, dataType *ua.NodeID) (*ua.DataType, error) {
	var abstract bool
	current := dataType
	for i := range maxSubtypeDepth {
		if dt := builtinDataType(current); dt != nil {
			// Only an abstract structure type is encoded as an extension
			// object. A concrete one needs its definition.
			if dt.BuiltinType == ua.TypeIDExtensionObject && !abstract {
				return nil, errors.Errorf("server provides no DataTypeDefinition for structure %s", dataType)
			}
			return dt, nil
		}

		values, err := d.c.Node(current).Attributes(ctx, ua.AttributeIDDataTypeDefinition, ua.AttributeIDIsAbstract)
		if err != nil {
			return nil, errors.Errorf("reading data type %s failed: %w", current, err)
		}
		if len(values) != 2 {
			return nil, errors.Errorf("reading data type %s returned %d values, expected 2", current, len(values))
		}
		if i == 0 && values[1].Status == ua.StatusOK && values[1].Value != nil {
			abstract = values[1].Value.Bool()
		}
		if values[0].Status == ua.StatusOK && values[0].Value != nil {
			if eo := values[0].Value.ExtensionObject(); eo != nil {
				switch def := eo.Value.(type) {
				case *ua.StructureDefinition:
					// A field of an abstract structure type holds one of
					// its subtypes, so it is encoded as an extension object
					// and not with the definition of the abstract type.
					if abstract {
						return &ua.DataType{BuiltinType: ua.TypeIDExtensionObject}, nil
					}
					// The definition of a supertype does not describe the
					// fields the concrete type adds.
					if i > 0 {
						return nil, errors.Errorf("server provides no DataTypeDefinition for structure %s", dataType)
					}
					return &ua.DataType{Definition: def}, nil
				case *ua.EnumDefinition:
					return &ua.DataType{BuiltinType: ua.TypeIDInt32}, nil
				}
			}
		}

		// Without a definition the data type is a subtype of a built-in
		// type, like Duration of Double, so continue with its supertype.
		refs, err := d.c.Node(current).References(ctx, id.HasSubtype, ua.BrowseDirectionInverse, ua.NodeClassDataType, false)
		if err != nil {
			return nil, errors.Errorf("browsing data type %s failed: %w", current, err)
		}
		if len(refs) != 1 {
			return nil, errors.Errorf("data type %s has %d supertypes, expected 1", current, len(refs))
		}
		current = refs[0].NodeID.NodeID
	}
	return nil, errors.Errorf("data type %s has more than %d supertypes", dataType, maxSubtypeDepth)
}

// builtinDataType returns how the values of the built-in data types in
// namespace 0 are encoded, and nil for any other data type. Their node ids
// are the type ids. Enumeration is the abstract supertype of all
// enumerations, which are encoded as an Int32.
func builtinDataType(dataType *ua.NodeID) *ua.DataType {
	if dataType.Namespace() != 0 {
		return nil
	}
	switch dataType.Type() {
	case ua.NodeIDTypeTwoByte, ua.NodeIDTypeFourByte, ua.NodeIDTypeNumeric:
	default:
		return nil
	}
	n := dataType.IntID()
	if n == id.Enumeration {
		return &ua.DataType{BuiltinType: ua.TypeIDInt32}
	}
	if n < uint32(ua.TypeIDBoolean) || n > uint32(ua.TypeIDDiagnosticInfo) {
		return nil
	}
	return &ua.DataType{BuiltinType: ua.TypeID(n)}
}
