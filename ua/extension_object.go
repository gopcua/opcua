// Copyright 2018-2020 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package ua

import (
	"github.com/gopcua/opcua/debug"
	"github.com/gopcua/opcua/id"
)

// eotypes contains all known extension objects.
var eotypes = NewTypeRegistry()

// RegisterExtensionObject registers a new extension object type.
// It panics if the type or the id is already registered.
func RegisterExtensionObject(typeID *NodeID, v interface{}) {
	if err := eotypes.Register(typeID, v); err != nil {
		panic("Extension object " + err.Error())
	}
}

// These flags define the value type of an ExtensionObject.
// They cannot be combined.
const (
	ExtensionObjectEmpty  = 0
	ExtensionObjectBinary = 1
	ExtensionObjectXML    = 2
)

// ExtensionObject is encoded as sequence of bytes prefixed by the NodeId of its DataTypeEncoding
// and the number of bytes encoded.
//
// Specification: Part 6, 5.2.2.15
type ExtensionObject struct {
	EncodingMask uint8
	TypeID       *ExpandedNodeID
	Value        interface{}

	// body is the undecoded binary body of an extension object whose type
	// is not registered. It is empty when the body was decoded into Value.
	// It is a string so that ExtensionObject stays comparable.
	body string
	// hasBody is set when body holds such a body, which can be empty.
	hasBody bool
}

func NewExtensionObject(value interface{}) *ExtensionObject {
	e := &ExtensionObject{
		TypeID: ExtensionObjectTypeID(value),
		Value:  value,
	}
	e.UpdateMask()
	return e
}

// Body returns the undecoded binary body of an extension object whose type
// is not registered with RegisterExtensionObject, so that it can be decoded
// by the caller. The bytes are the encoded structure without the type id,
// encoding mask and length prefix; an empty body is an empty, non-nil slice.
// It returns nil for an extension object that was decoded into Value, for
// an empty extension object, and for a null or XML body. It returns a copy,
// so changing it does not change what Encode writes.
func (e *ExtensionObject) Body() []byte {
	if !e.hasBody {
		return nil
	}
	return []byte(e.body)
}

func (e *ExtensionObject) Decode(b []byte) (int, error) {
	return e.decode(b, 0)
}

// decode implements nestedDecoder.
func (e *ExtensionObject) decode(b []byte, depth int) (int, error) {
	buf := newBuffer(b, depth)
	e.Value = nil
	e.body = ""
	e.hasBody = false
	e.TypeID = new(ExpandedNodeID)
	buf.ReadStruct(e.TypeID)

	e.EncodingMask = buf.ReadByte()
	if e.EncodingMask == ExtensionObjectEmpty {
		return buf.Pos(), buf.Error()
	}

	length := buf.ReadUint32()
	if length == 0 || length == 0xffffffff || buf.Error() != nil {
		// Keep the empty body of a type that is not registered, as below.
		// has does not instantiate the type, which panics for a type
		// registered by value.
		if length == 0 && buf.Error() == nil && e.EncodingMask != ExtensionObjectXML && !eotypes.has(e.TypeID.NodeID) {
			e.hasBody = true
		}
		return buf.Pos(), buf.Error()
	}

	// the body is what the extension object holds, so it nests at the same
	// depth instead of starting a new decode.
	body := newBuffer(buf.ReadN(int(length)), buf.depth)
	if buf.Error() != nil {
		return buf.Pos(), buf.Error()
	}

	// An XML body is the UTF-8 XmlElement itself: the Length above is its
	// length prefix (OPC 10000-6 §5.2.2.15), so it has no second one.
	if e.EncodingMask == ExtensionObjectXML {
		x := XMLElement(body.Bytes())
		e.Value = &x
		return buf.Pos(), buf.Error()
	}

	typeID := e.TypeID.NodeID
	e.Value = eotypes.New(typeID)
	if e.Value == nil {
		debug.Printf("ua: unknown extension object %s", typeID)
		// Keep the body so the caller can decode it. Converting to a string
		// copies the bytes, so it does not alias the input.
		e.body = string(body.Bytes())
		e.hasBody = true
		return buf.Pos(), buf.Error()
	}

	body.ReadStruct(e.Value)
	return buf.Pos(), body.Error()
}

func (e *ExtensionObject) Encode() ([]byte, error) {
	buf := NewBuffer(nil)
	if e == nil {
		e = &ExtensionObject{TypeID: NewTwoByteExpandedNodeID(0), EncodingMask: ExtensionObjectEmpty}
	}
	buf.WriteStruct(e.TypeID)
	buf.WriteByte(e.EncodingMask)
	if e.EncodingMask == ExtensionObjectEmpty {
		return buf.Bytes(), buf.Error()
	}

	body := NewBuffer(nil)
	if x, ok := e.Value.(*XMLElement); ok && e.EncodingMask == ExtensionObjectXML {
		// The Length is the XmlElement's own length prefix (see decode).
		if x != nil {
			body.Write([]byte(*x))
		}
	} else if e.Value == nil && e.hasBody {
		// Write the undecoded body back unchanged.
		body.Write([]byte(e.body))
	} else {
		body.WriteStruct(e.Value)
	}
	if body.Error() != nil {
		return nil, body.Error()
	}
	buf.WriteUint32(uint32(body.Len()))
	buf.Write(body.Bytes())
	return buf.Bytes(), buf.Error()
}

func (e *ExtensionObject) UpdateMask() {
	if e.Value == nil && e.hasBody {
		e.EncodingMask = ExtensionObjectBinary
	} else if e.Value == nil {
		e.EncodingMask = ExtensionObjectEmpty
	} else if _, ok := e.Value.(*XMLElement); ok {
		e.EncodingMask = ExtensionObjectXML
	} else {
		e.EncodingMask = ExtensionObjectBinary
	}
}

func ExtensionObjectTypeID(v interface{}) *ExpandedNodeID {
	switch v.(type) {
	case *AnonymousIdentityToken:
		return NewFourByteExpandedNodeID(0, id.AnonymousIdentityToken_Encoding_DefaultBinary)
	case *UserNameIdentityToken:
		return NewFourByteExpandedNodeID(0, id.UserNameIdentityToken_Encoding_DefaultBinary)
	case *X509IdentityToken:
		return NewFourByteExpandedNodeID(0, id.X509IdentityToken_Encoding_DefaultBinary)
	case *IssuedIdentityToken:
		return NewFourByteExpandedNodeID(0, id.IssuedIdentityToken_Encoding_DefaultBinary)
	case *ServerStatusDataType:
		return NewFourByteExpandedNodeID(0, id.ServerStatusDataType_Encoding_DefaultBinary)
	default:
		if id := eotypes.Lookup(v); id != nil {
			return &ExpandedNodeID{NodeID: id}
		}
		return NewTwoByteExpandedNodeID(0)
	}
}
