// Copyright 2018-2020 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package ua

import (
	"io"

	"github.com/gopcua/opcua/debug"
	"github.com/gopcua/opcua/errors"
	"github.com/gopcua/opcua/id"
)

// eotypes contains all known extension objects.
var eotypes = NewTypeRegistry()

// RegisterExtensionObject registers a new extension object type. v must be a
// pointer to the type, such as new(T). It panics if v is not, or if the id is
// already registered as a different type.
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

	// body is a body that Decode kept instead of decoding it into Value:
	// the body of a type that is not registered, an empty XML body, or an
	// empty body of a registered type with fields. It is a string so that
	// ExtensionObject stays comparable.
	body     string
	bodyKind bodyKind
}

// bodyKind says what Decode found in place of a value.
type bodyKind uint8

const (
	noBody   bodyKind = iota
	keptBody          // body holds the body, which can be empty
	nullBody          // the body had the null length, -1
)

func NewExtensionObject(value interface{}) *ExtensionObject {
	e := &ExtensionObject{
		TypeID: ExtensionObjectTypeID(value),
		Value:  value,
	}
	e.UpdateMask()
	return e
}

// Body returns the body of an extension object that Decode did not decode
// into Value, so that it can be decoded by the caller: the body of a type
// that is not registered with RegisterExtensionObject, an empty XML body, or
// an empty body of a registered type with fields. The bytes are the encoded
// structure without the type id, encoding mask and length prefix; an empty
// body is an empty, non-nil slice. It returns nil for an extension object
// that was decoded into Value, for an empty extension object, and for a body
// with the null length. It returns a copy, so changing it does not change
// what Encode writes.
func (e *ExtensionObject) Body() []byte {
	if e.bodyKind != keptBody {
		return nil
	}
	return []byte(e.body)
}

// Decode decodes an extension object from b and returns the number of bytes
// read. Every object it returns without an error can be encoded again: the
// body is decoded into Value, or kept as it was read. A kept body and a null
// body encode to the bytes they were decoded from. A body decoded into Value
// encodes as Value does, so bytes after the structure are not kept.
func (e *ExtensionObject) Decode(b []byte) (int, error) {
	return e.decode(b, 0)
}

// decode implements nestedDecoder.
func (e *ExtensionObject) decode(b []byte, depth int) (int, error) {
	buf := newBuffer(b, depth)
	e.Value = nil
	e.body = ""
	e.bodyKind = noBody
	e.TypeID = new(ExpandedNodeID)
	buf.ReadStruct(e.TypeID)

	e.EncodingMask = buf.ReadByte()
	if e.EncodingMask == ExtensionObjectEmpty {
		return buf.Pos(), buf.Error()
	}
	if e.EncodingMask != ExtensionObjectBinary && e.EncodingMask != ExtensionObjectXML {
		return buf.Pos(), errors.Errorf("invalid extension object encoding %d: %w", e.EncodingMask, StatusBadDecodingError)
	}

	length := buf.ReadUint32()
	if length == null {
		e.bodyKind = nullBody
		return buf.Pos(), nil
	}

	// the body is what the extension object holds, so it nests at the same
	// depth instead of starting a new decode.
	body := newBuffer(buf.ReadN(int(length)), buf.depth)
	if buf.Error() != nil {
		return buf.Pos(), buf.Error()
	}

	if e.EncodingMask == ExtensionObjectXML {
		if length == 0 {
			e.bodyKind = keptBody
			return buf.Pos(), nil
		}
		e.Value = new(XMLElement)
		body.ReadStruct(e.Value)
		return buf.Pos(), body.Error()
	}

	typeID := e.TypeID.NodeID
	v := eotypes.New(typeID)
	if v == nil {
		debug.Printf("ua: unknown extension object %s", typeID)
		// Keep the body so the caller can decode it. Converting to a string
		// copies the bytes, so it does not alias the input.
		e.body = string(body.Bytes())
		e.bodyKind = keptBody
		return buf.Pos(), buf.Error()
	}

	body.ReadStruct(v)
	if length == 0 && errors.Is(body.Error(), io.ErrUnexpectedEOF) {
		// An empty body is a value only of a type without fields. For a
		// type with fields, keep the body, like the body of a type that is
		// not registered.
		e.bodyKind = keptBody
		return buf.Pos(), nil
	}
	e.Value = v
	return buf.Pos(), body.Error()
}

// Encode encodes the extension object. It returns an error for an object
// whose encoding mask says it has a body but that has no Value and no body
// kept by Decode.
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
	switch {
	case e.Value != nil:
		body.WriteStruct(e.Value)
	case e.bodyKind == nullBody:
		buf.WriteUint32(null)
		return buf.Bytes(), buf.Error()
	case e.bodyKind == keptBody:
		// Write the undecoded body back unchanged.
		body.Write([]byte(e.body))
	default:
		return nil, errors.Errorf("extension object %s with encoding %d has no value", e.TypeID, e.EncodingMask)
	}
	if body.Error() != nil {
		return nil, body.Error()
	}
	buf.WriteUint32(uint32(body.Len()))
	buf.Write(body.Bytes())
	return buf.Bytes(), buf.Error()
}

func (e *ExtensionObject) UpdateMask() {
	_, xml := e.Value.(*XMLElement)
	switch {
	case e.Value == nil && e.bodyKind != noBody:
		// Decode set the mask of a kept or null body.
	case e.Value == nil:
		e.EncodingMask = ExtensionObjectEmpty
	case xml:
		e.EncodingMask = ExtensionObjectXML
	default:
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
