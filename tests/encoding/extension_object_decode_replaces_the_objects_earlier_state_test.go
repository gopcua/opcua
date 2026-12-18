//go:build conformance

// Decoding a packet into an ExtensionObject that already holds a value or a
// kept body from an earlier decode leaves it holding only what the new
// packet carries, so the re-encode writes the new packet's bytes and none
// of the earlier one's.
//
// OPC 10000-6 §5.2.2.15 Table 25 gives the serialized forms this row scores
// at: Encoding "0x00 No body is encoded", "0x01 The body is encoded as a
// ByteString", Length "The length of the object body. The length shall be
// specified if the body is encoded", and the clause's decoder paragraph
// says the decoder "shall check if it recognizes the DataTypeEncoding
// identifier" - a check made against the TypeId the packet carries, which
// is what makes a decode the new packet's: an object that still held the
// earlier value would serialize it under the new packet's TypeId, a body
// the new packet never carried and a type id it never named. Whether a
// decode replaces the object's earlier state is gopcua's own contract - no
// clause of Table 25 speaks to a reused destination - so this row scores
// it at its byte-level consequence: the mask recomputed and the object
// re-encoded must produce the new packet's form, and the row writes both
// out in this file rather than taking gopcua's own encoding as its
// yardstick.
//
// The neighbouring rows are
// unknown_extension_object_keeps_its_bytestring_body_test.go, which scores
// the fresh-object path of the same decoder - what a decode keeps of the
// packet in front of it - where this row scores the reused-object path,
// what a decode keeps of the packet before it; and
// nil_builtin_field_keeps_stream_framing_test.go, which scores that a
// message a null ExtensionObject field sits in still parses - a question
// about one packet's framing, where this row is about two packets meeting
// one object.
//
// The row runs against the shared helpers, with no scripted server in this
// package: every decode goes through decodeRecovering into the same
// ExtensionObject twice, and every re-encode through encodeRecovering
// after the object's mask is recomputed. See harness.go.
//
// The row builds the earlier state first: a registered TypeId decoded into
// a value, and an unregistered one that keeps its body - each must come
// out as it was, or gopcua's own behaviour has made the run unscoreable,
// since this row scores what the second decode does to that state and
// cannot score it without it. Each earlier state then decodes a packet
// that carries no value - one with no body at all, and, after the token,
// one with a zero-byte body it keeps, which
// unknown_extension_object_keeps_its_bytestring_body_test.go holds the
// fresh-object half of. The row asserts that the object is left holding
// what the new packet says - Value nil, the body the new Length field
// names - and that the re-encode writes the new packet's own bytes. It
// deliberately does not score the null length -1 packet here, whose
// re-encode the reference stacks read for this row disagree on and which
// that row's header records; nor XML bodies. No conformance unit covers
// this behaviour.
//
// The reference stacks were read for this row only for the bytes the
// re-encode must write, which both agree on for the forms scored here:
// open62541 v1.4.9's ua_types_encoding_binary.c writes the Encoding-0x00
// form and a kept ByteString body's bytes back (ENCODE_BINARY(ExtensionObject):805),
// and UA-.NETStandard's BinaryEncoder.cs WriteExtensionObject does the
// same. Neither stack exposes a decoder that reuses a destination object
// the way the public ExtensionObject.Decode does, so the
// state-replacement contract itself is gopcua's, scored here at its
// consequence on the wire. Eclipse Milo was not read for this row.
//
// gopcua passes it since https://github.com/gopcua/opcua/pull/976. Before
// it, a decode into a reused object kept the object's earlier Value.

package encoding

import (
	"fmt"
	"testing"

	"github.com/gopcua/opcua/ua"
)

func TestExtensionObjectDecodeReplacesTheObjectsEarlierState(t *testing.T) {
	// The packets. The earlier ones build the state the row reuses; the
	// later ones are what the row decodes into it.
	tokenPacket := []byte{
		0x01, 0x00, 0x41, 0x01, // TypeId: four-byte NodeId, ns=0, i=321 (AnonymousIdentityToken binary encoding)
		0x01,                   // Encoding: ByteString body
		0x0d, 0x00, 0x00, 0x00, // Length: 13
		0x09, 0x00, 0x00, 0x00, // PolicyId: string length 9
		'a', 'n', 'o', 'n', 'y', 'm', 'o', 'u', 's', // "anonymous"
	}
	keptBodyPacket := []byte{
		0x01, 0x02, 0x60, 0xea, // TypeId: four-byte NodeId, ns=2, i=60000
		0x01,                   // Encoding: ByteString body
		0x02, 0x00, 0x00, 0x00, // Length: 2
		0xab, 0xcd, // Body
	}
	noBodyPacket := []byte{
		0x01, 0x02, 0x60, 0xea, // TypeId: four-byte NodeId, ns=2, i=60000
		0x00, // Encoding: no body is encoded
	}
	emptyBodyPacket := []byte{
		0x01, 0x02, 0x60, 0xea, // TypeId: four-byte NodeId, ns=2, i=60000
		0x01,                   // Encoding: ByteString body
		0x00, 0x00, 0x00, 0x00, // Length: 0 - the body exists and is empty
	}

	// The probes: the packet that builds the earlier state, the packet the
	// row decodes into it, the body the new packet must leave, and the
	// bytes the re-encode must write - the new packet's own.
	probes := []struct {
		name    string
		earlier []byte
		packet  []byte
		want    []byte // the body the new packet names; nil when it names none
	}{
		{name: "no body after a value", earlier: tokenPacket, packet: noBodyPacket, want: nil},
		{name: "zero-byte body after a value", earlier: tokenPacket, packet: emptyBodyPacket, want: []byte{}},
		{name: "no body after a kept body", earlier: keptBodyPacket, packet: noBodyPacket, want: nil},
	}
	if len(probes) == 0 {
		t.Fatal("the case table is empty - this row would report a pass " +
			"having checked nothing")
	}

	var detail string
	replaced := true
	for _, p := range probes {
		{
			eo := new(ua.ExtensionObject)
			n, err, panicked := decodeRecovering(p.earlier, eo)
			if panicked != "" || err != nil || n != len(p.earlier) {
				t.Errorf("gopcua's own behaviour made this run unscoreable: the earlier packet "+
					"for %s did not decode (n %d, err %v, panic %q)", p.name, n, err, panicked)
				return
			}
			tok, isToken := eo.Value.(*ua.AnonymousIdentityToken)
			switch {
			case isToken && tok.PolicyID == "anonymous":
			case eo.Value == nil && string(eo.Body()) == "\xab\xcd":
			default:
				t.Errorf("gopcua's own behaviour made this run unscoreable: the earlier packet "+
					"for %s decoded to value %#v and body % x, not to the state it carries",
					p.name, eo.Value, eo.Body())
				return
			}

			// The behaviour under test: the second decode.
			n, err, panicked = decodeRecovering(p.packet, eo)
			switch {
			case panicked != "" || err != nil:
				replaced = false
				detail += fmt.Sprintf("\n    %-32s the second decode panicked (%s) or failed with %v",
					p.name, panicked, err)
				continue
			case n != len(p.packet):
				replaced = false
				detail += fmt.Sprintf("\n    %-32s consumed %d of %d bytes, where the packet it decoded is "+
					"all the bytes there are", p.name, n, len(p.packet))
				continue
			}

			got := eo.Body()
			switch {
			case p.want == nil && got != nil:
				replaced = false
				detail += fmt.Sprintf("\n    %-32s kept body % x, where the new packet's Encoding 0x00 "+
					"is no body at all", p.name, got)
			case p.want != nil && (got == nil || len(got) != len(p.want) || string(got) != string(p.want)):
				replaced = false
				note := "where the new packet's Length field said the body exists and is empty"
				if len(p.want) > 0 {
					note = "where the new packet's body is those bytes"
				}
				detail += fmt.Sprintf("\n    %-32s kept body % x, %s", p.name, got, note)
			}
			if eo.Value != nil {
				replaced = false
				detail += fmt.Sprintf("\n    %-32s kept the earlier value of type %T, where the new packet "+
					"carries none", p.name, eo.Value)
			}

			// The re-encode: the new packet's form, and nothing of the
			// earlier one's.
			eo.UpdateMask()
			b, err, panicked := encodeRecovering(eo)
			switch {
			case panicked != "" || err != nil:
				replaced = false
				detail += fmt.Sprintf("\n    %-32s the re-encode panicked (%s) or failed with %v",
					p.name, panicked, err)
			case fmt.Sprintf("% x", b) != fmt.Sprintf("% x", p.packet):
				replaced = false
				detail += fmt.Sprintf("\n    %-32s re-encoded as % x, where the bytes of the packet it "+
					"just decoded are % x", p.name, b, p.packet)
			default:
				detail += fmt.Sprintf("\n    %-32s left only the new packet's state and re-encoded its own bytes",
					p.name)
			}
		}
	}

	switch {
	case replaced:
		t.Logf("a decode into an ExtensionObject holding an earlier value or body leaves it " +
			"with only the new packet's state, and the re-encode writes the new packet's bytes")
	default:
		t.Errorf("a decode is the packet in front of the decoder and not the one before it, so an "+
			"object that already holds a value or a body is left holding what the new packet says, and "+
			"re-encodes in the new packet's form:%s", detail)
	}
}
