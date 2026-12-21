//go:build conformance

// An ExtensionObject whose TypeId names a DataTypeEncoding the decoder does
// not have registered keeps the ByteString body the packet carries - an
// empty one included - and writes the same bytes back once its encoding mask
// is recomputed.
//
// OPC 10000-6 §5.2.2.15: "When a decoder encounters an ExtensionObject it
// shall check if it recognizes the DataTypeEncoding identifier. If it does,
// then it can call the appropriate function to decode the object body. If
// the decoder does not recognize the type, it shall use the Encoding to
// determine if the body is a ByteString or an XmlElement and then decode
// the object body or treat it as opaque data and skip over it." Table 25
// gives the serialized form this row scores at: Encoding "0x01 The body is
// encoded as a ByteString", Length "The length of the object body. The
// length shall be specified if the body is encoded", Body "This field
// contains the raw bytes for ByteString bodies." The Length carries a
// ByteString's length in the frame §5.2.2.7 gives it: "A ByteString is
// encoded as sequence of bytes preceded by its length in bytes. The length
// is encoded as a 32-bit signed integer as described above." and "If the
// length of the byte string is -1 then the byte string is 'null'." A body
// of zero bytes is therefore a body that exists and is empty, and -1 is no
// body at all; an object still holding such a body is serialized under
// Encoding 0x01 with the body's bytes, whatever recomputed its mask. The
// mask recomputation is gopcua's own, and the send paths call it - the
// constructor does, and so does the server before it encodes an event - so
// the row sends every re-encode through it.
//
// The neighbouring rows are
// variant_decodes_unassigned_type_ids_as_bytestrings_test.go, which holds
// the same ground-a-type-the-decoder-does-not-know one structure type over
// for the Variant, keyed on the value a decode yields rather than the bytes
// a re-encode writes; nil_builtin_encodes_as_its_null_value_test.go and
// nil_builtin_field_keeps_stream_framing_test.go, which hold §5.1.2 Table
// 1's null ExtensionObject - "All fields set to default", the
// Encoding-0x00 form - where this row holds Table 25's carried-body form,
// and the Encoding-0x00 packet is one of this row's controls; and the
// datetime and Variant reject rows, which read §5.2.2.5 and the array rules
// of §5.2.2.16 - clauses about other fields of other types.
//
// The row runs against the shared helpers, with no scripted server in this
// package: every decode goes through decodeRecovering into a fresh
// ExtensionObject, and every re-encode through encodeRecovering after the
// object's mask is recomputed. See harness.go.
//
// The row decodes a control and three probes. The control is a registered
// TypeId - the built-in AnonymousIdentityToken, which the ua package this
// row imports registers itself - carrying its own encoded value; it must
// keep decoding into that value, so a change that broke the registered
// path cannot pass this row. The probes carry a TypeId in namespace 2,
// which no built-in registration can collide with: a two-byte body, a
// zero-byte body, and the null length -1. For the two- and zero-byte
// probes the row asserts that the decode consumes exactly the packet, that
// Body() returns the bytes the packet carried - an empty, non-nil slice
// for the zero-byte one, because the Length field said the body exists and
// is empty - that Value stays nil, that the recomputed mask keeps Encoding
// 0x01, and that Encode writes the packet's own bytes back; every packet
// and every expected byte sequence is written out in this file, so the
// row never takes gopcua's own encoding as its yardstick. The null probe
// is decode-side only: nothing is kept, since -1 is no byte string at all.
// Its re-encode is deliberately not scored, because the stacks read for
// this row differ there - UA-.NETStandard turns a null body into "no
// body" on encode, open62541 writes the null length back - and the row
// does not take a side between them. The row also deliberately does not
// score what a registered TypeId does with a zero-byte body: the decoder
// decodes into Value and keeps no bytes there, which is the registered
// path the control guards, not the kept path the probes score, and
// whether an empty structure should yield a value rather than nil is a
// question about that path. No conformance unit covers this behaviour.
//
// The reference stacks read for this row are open62541 v1.4.9's
// ua_types_encoding_binary.c - ExtensionObject_decodeBinaryContent:864,
// whose comment is "Unknown type, just take the binary content" and which
// stores the body as a ByteString an empty one included, and
// ENCODE_BINARY(ExtensionObject):805, which writes the stored bytes back
// with their length - and UA-.NETStandard's BinaryDecoder.cs and
// BinaryEncoder.cs - ReadExtensionObject:1471, which reaches
// ReadBinaryExtensionObject:1694 and reads an unknown type's body as raw
// bytes, and WriteExtensionObject, which writes a ByteString body back
// unchanged and turns a null one into "no body". Eclipse Milo was not read
// for this row.
//
// gopcua passes it since https://github.com/gopcua/opcua/pull/976. Before
// it, a kept body was dropped on re-encode and a zero-byte body was not
// kept at all.

package encoding

import (
	"fmt"
	"testing"

	"github.com/gopcua/opcua/ua"
)

func TestUnknownExtensionObjectKeepsItsBytestringBody(t *testing.T) {
	// The control: a registered TypeId carrying its own encoded value.
	eo := new(ua.ExtensionObject)
	_, err, panicked := decodeRecovering([]byte{
		0x01, 0x00, 0x41, 0x01, // TypeId: four-byte NodeId, ns=0, i=321 (AnonymousIdentityToken binary encoding)
		0x01,                   // Encoding: ByteString body
		0x0d, 0x00, 0x00, 0x00, // Length: 13
		0x09, 0x00, 0x00, 0x00, // PolicyId: string length 9
		'a', 'n', 'o', 'n', 'y', 'm', 'o', 'u', 's', // "anonymous"
	}, eo)
	switch {
	case panicked != "" || err != nil:
		t.Errorf("gopcua's own behaviour made this run unscoreable: the registered "+
			"TypeId i=321 no longer decodes (err %v, panic %q)", err, panicked)
		return
	default:
		tok, ok := eo.Value.(*ua.AnonymousIdentityToken)
		if !ok || tok.PolicyID != "anonymous" || eo.Body() != nil {
			t.Errorf("gopcua's own behaviour made this run unscoreable: the registered "+
				"TypeId i=321 decoded to value %#v and body % x, not to the token it carries",
				eo.Value, eo.Body())
			return
		}
	}

	// The probes: a TypeId no registration answers to, carrying a body
	// each Length field tells the decoder the shape of.
	probes := []struct {
		name   string
		packet []byte
		want   []byte // the body the packet carries; nil when it carries none
		score  bool   // whether the re-encode is scored
	}{
		{
			name: "two-byte body",
			packet: []byte{
				0x01, 0x02, 0x60, 0xea, // TypeId: four-byte NodeId, ns=2, i=60000
				0x01,                   // Encoding: ByteString body
				0x02, 0x00, 0x00, 0x00, // Length: 2
				0xab, 0xcd, // Body
			},
			want:  []byte{0xab, 0xcd},
			score: true,
		},
		{
			name: "zero-byte body",
			packet: []byte{
				0x01, 0x02, 0x60, 0xea, // TypeId: four-byte NodeId, ns=2, i=60000
				0x01,                   // Encoding: ByteString body
				0x00, 0x00, 0x00, 0x00, // Length: 0 - the body exists and is empty
			},
			want:  []byte{},
			score: true,
		},
		{
			name: "null body",
			packet: []byte{
				0x01, 0x02, 0x60, 0xea, // TypeId: four-byte NodeId, ns=2, i=60000
				0x01,                   // Encoding: ByteString body
				0xff, 0xff, 0xff, 0xff, // Length: -1 - no byte string at all
			},
			want:  nil,
			score: false,
		},
	}
	if len(probes) == 0 {
		t.Fatal("the case table is empty - this row would report a pass " +
			"having checked nothing")
	}

	var detail string
	kept := true
	for _, p := range probes {
		eo := new(ua.ExtensionObject)
		n, err, panicked := decodeRecovering(p.packet, eo)
		switch {
		case panicked != "" || err != nil:
			kept = false
			detail += fmt.Sprintf("\n    %-16s the decode panicked (%s) or failed with %v, where "+
				"§5.2.2.15 says the decoder shall accept the packet and use the Encoding to "+
				"determine how to treat the body", p.name, panicked, err)
			continue
		case n != len(p.packet):
			kept = false
			detail += fmt.Sprintf("\n    %-16s consumed %d of %d bytes, where the packet it decoded is "+
				"all the bytes there are", p.name, n, len(p.packet))
			continue
		}

		// What the decode kept: the body the Length field named, and no
		// value - no registration answers to this TypeId.
		got := eo.Body()
		switch {
		case p.want == nil && got != nil:
			kept = false
			detail += fmt.Sprintf("\n    %-16s kept body % x, where the length -1 means no byte string "+
				"at all", p.name, got)
		case p.want != nil && (got == nil || len(got) != len(p.want) || string(got) != string(p.want)):
			kept = false
			note := "where the Length field said the body exists and is empty"
			if len(p.want) > 0 {
				note = "where the body the packet carries is those bytes"
			}
			detail += fmt.Sprintf("\n    %-16s kept body % x, %s", p.name, got, note)
		}
		if eo.Value != nil {
			kept = false
			detail += fmt.Sprintf("\n    %-16s decoded a value of type %T, where no registration "+
				"answers to the TypeId the packet carries", p.name, eo.Value)
		}

		if !p.score {
			detail += fmt.Sprintf("\n    %-16s decoded, keeping no body - its re-encode is not scored",
				p.name)
			continue
		}

		// The mask recomputation a value gets before it is sent, then the
		// re-encode: the bytes must be the packet's own.
		eo.UpdateMask()
		if eo.EncodingMask != ua.ExtensionObjectBinary {
			kept = false
			detail += fmt.Sprintf("\n    %-16s recomputed its mask to %d, where an object that holds a "+
				"ByteString body is serialized under Encoding 0x01", p.name, eo.EncodingMask)
		}
		b, err, panicked := encodeRecovering(eo)
		switch {
		case panicked != "" || err != nil:
			kept = false
			detail += fmt.Sprintf("\n    %-16s the re-encode panicked (%s) or failed with %v, where the "+
				"object holds a body to write", p.name, panicked, err)
		case fmt.Sprintf("% x", b) != fmt.Sprintf("% x", p.packet):
			kept = false
			detail += fmt.Sprintf("\n    %-16s re-encoded as % x, where the bytes it decoded are % x",
				p.name, b, p.packet)
		default:
			detail += fmt.Sprintf("\n    %-16s kept body % x and re-encoded the packet's own bytes",
				p.name, p.want)
		}
	}

	switch {
	case kept:
		t.Logf("a ByteString body of an unregistered type - an empty one included - is kept, " +
			"survives the mask recomputation, and re-encodes as the packet's own bytes")
	default:
		t.Errorf("§5.2.2.15 says a decoder that does not recognize the type shall use the Encoding "+
			"to determine how to treat the body, and Table 25 gives that body a length and the raw "+
			"bytes it carries, so an object holding one writes them back:%s", detail)
	}
}
