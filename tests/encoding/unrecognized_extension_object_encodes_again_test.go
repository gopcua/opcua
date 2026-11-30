//go:build conformance

// An ExtensionObject whose DataTypeEncoding the decoder does not recognize
// decodes without an error and encodes again without a crash, and the bytes
// that went in are the bytes that come out.
//
// OPC 10000-6 §5.2.2.15:
// "When a decoder encounters an ExtensionObject it shall check if it
// recognizes the DataTypeEncoding identifier. If it does, then it can call
// the appropriate function to decode the object body. If the decoder does not
// recognize the type, it shall use the Encoding to determine if the body is a
// ByteString or an XmlElement and then decode the object body or treat it as
// opaque data and skip over it."
// https://reference.opcfoundation.org/Core/Part6/v105/docs/5.2.2.15
//
// No conformance unit covers this: Part 7's units are service units, and
// this is a Part 6 mapping obligation.
//
// Both arms of the clause's last sentence keep the body on the object - a
// decoder that "decode[s] the object body" holds it as the ByteString the
// Encoding byte says it is, and one that treats it "as opaque data" holds
// it as bytes. gopcua's decoder takes neither arm: it skips the body in the
// stream - which the clause permits, and this row does not score - and then
// drops it, leaving Value nil with the EncodingMask still saying a ByteString
// body is encoded. Table 25 of the same clause says "The length shall be
// specified if the body is encoded", so the object the decoder produced is
// one its own encoder cannot emit: ua.Encode on it panics
// (reflect.ValueOf(nil).Type()), and the panic takes the process with it.
// That is the defect this row scores, on the encode side.
//
// The nearest row is nil_builtin_encodes_as_its_null_value_test.go, which
// encodes a nil *ExtensionObject and requires the null bytes. This row
// starts from the wire instead: an ExtensionObject that does carry a body,
// whose type no registry holds, as the decoder hands it to the
// application.
//
// The row runs against the shared helpers, with no scripted server in this
// package: the decode goes through decodeRecovering and the encode through
// encodeRecovering, which turn a panic into a value the row reports instead
// of losing the rest of the binary to it. See harness.go.
//
// The row rests on literal bytes written out below, not on a round trip with
// itself: the packet is Table 25's shape with a TypeId no registry holds
// (ns=2;i=1234), mask 0x01 and an eight-byte body. It decodes the packet,
// then encodes the object the decode produced, and requires the same bytes
// back. A fix may hold the body opaque or decode it as a ByteString - both
// clause arms encode to these bytes - and a fix that only stops the panic,
// by encoding an unrecognized object as the null ExtensionObject the clause
// defines ("TypeId set to 'i=0' and the Encoding set to 0"), stays red on
// the byte arm: the object's own mask said a body was encoded. The row does
// not score whether the decoder copies the body or aliases the input buffer.
//
// The reference stack, as read and not run: open62541 at
// 59f556e9920d76e8ecc6567b890003b54561d447 passes.
// src/ua_types_encoding_binary.c ExtensionObject_decodeBinaryContent (lines
// 1008-1012) keeps an unknown type's TypeId and reads the body as a
// ByteString into UA_EXTENSIONOBJECT_ENCODED_BYTESTRING, and
// ExtensionObject_encodeBinary (lines 942-961) writes that TypeId, the
// encoding byte and the ByteString back, with the NodeId in its FourByte
// form (line 655) - the 17 bytes below.

package encoding

import (
	"bytes"
	"testing"

	"github.com/gopcua/opcua/ua"
)

func TestUnrecognizedExtensionObjectEncodesAgain(t *testing.T) {
	// knownBug records that gopcua does not do this yet; the text is logged
	// in place of a failure. ../README.md says when to delete it. It names no
	// pull request because the constant is deleted by whoever merges the fix.
	const knownBug = "the decoder drops the body of an ExtensionObject whose type it does not recognize, and the encoder panics on the object the decoder leaves behind"

	// Table 25's ExtensionObject: a FourByte NodeId naming ns=2;i=1234 (no
	// registry holds it), Encoding 0x01 (the body is a ByteString), Length
	// 8, and an eight-byte body.
	packet := []byte{
		// TypeId
		0x01, 0x02, 0xd2, 0x04,
		// Encoding: ByteString body
		0x01,
		// Length
		0x08, 0x00, 0x00, 0x00,
		// Body
		0x2a, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	}

	e := new(ua.ExtensionObject)
	n, err, panicked := decodeRecovering(packet, e)
	switch {
	case panicked != "":
		t.Errorf("gopcua's own behaviour made this run unscoreable: decoding the packet panicked (%s)", panicked)
		return
	case err != nil:
		t.Errorf("gopcua's own behaviour made this run unscoreable: decoding the packet failed: %v", err)
		return
	case n != len(packet):
		t.Errorf("gopcua's own behaviour made this run unscoreable: decode consumed %d of %d bytes", n, len(packet))
		return
	case e.EncodingMask != ua.ExtensionObjectBinary:
		t.Errorf("gopcua's own behaviour made this run unscoreable: the packet's Encoding byte says a ByteString body is encoded, and the decoded object's mask is %d", e.EncodingMask)
		return
	}

	out, err, panicked := encodeRecovering(e)

	switch {
	case panicked != "" && knownBug != "":
		t.Logf("known bug: %s (encoding the object its own decoder produced panicked (%s))", knownBug, panicked)
	case panicked != "":
		t.Errorf("encoding an ExtensionObject whose type the decoder does not recognize panicked (%s)", panicked)
	case err != nil && knownBug != "":
		t.Logf("known bug: %s (encoding the object its own decoder produced failed: %v)", knownBug, err)
	case err != nil:
		t.Errorf("encoding an ExtensionObject whose type the decoder does not recognize failed: %v", err)
	case !bytes.Equal(out, packet) && knownBug != "":
		t.Logf("known bug: %s (it encoded % x where % x went in)", knownBug, out, packet)
	case !bytes.Equal(out, packet):
		t.Errorf("the ExtensionObject encoded to % x where % x went in: an object whose mask says a body is encoded lost that body", out, packet)
	case knownBug != "":
		t.Errorf("this now passes (the object encoded to the %d bytes it decoded from) - delete the knownBug constant, every arm that reads it, and anything only those arms used, in the commit that fixed it", len(out))
	default:
		t.Logf("an ExtensionObject whose type the decoder does not recognize decoded and encoded again, and the %d bytes that went in came back out", len(out))
	}
}
