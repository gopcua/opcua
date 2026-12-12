//go:build conformance

// A Variant holding an array of ByteStrings encodes every element of the
// array behind its array length, a null element as the null ByteString,
// and a scalar ByteString stays one ByteString.
//
// OPC 10000-6 §5.2.2.16, Table 26, Value: "If the array bit is set in the
// encoding mask, then each element in the array is encoded sequentially."
// Each element of an array of ByteStrings is a ByteString, and §5.2.2.7
// gives it a length of its own: "A ByteString is encoded as sequence of
// bytes preceded by its length in bytes. The length is encoded as a
// 32-bit signed integer as described above. If the length of the byte
// string is -1 then the byte string is 'null'." So behind the mask 0x8f
// and the Int32 array length stands one Int32 length and body per
// element, -1 for a null one - and behind mask 0x0f, with no array bit,
// stands exactly one of them.
//
// The neighbouring rows are
// variant_rejects_an_array_length_that_is_not_a_count_test.go,
// variant_rejects_more_dimensions_than_the_message_can_hold_test.go and
// variant_rejects_dimensions_inconsistent_with_the_array_length_test.go:
// all three read §5.2.2.16's array fields on the decode side - the
// length, the dimension count, the dimensions - and each stops before
// the elements those fields frame. This row is the encode side of the
// elements themselves, for the one built-in type whose Go representation
// is a slice, which is what let an encoder mistake the element for the
// array around it. The nil-value rows, among them
// nil_builtin_encodes_as_its_null_value_test.go, read §5.1.2 Table 1 and
// cover a null built-in in isolation; the null ByteString element below
// sits inside an array instead, framed by the other elements.
//
// The row runs against the shared helpers, with no scripted server in
// this package: each packet is decoded by decodeVariantRecovering and
// the Variant it produces is encoded back by encodeRecovering, which
// turns a panic in either half into a value the case reports. The
// scalar control is built with ua.MustVariant instead, so that one value
// reaches the encoder without gopcua's decoder on its path. See harness.go.
//
// What the row asserts is that each packet decodes and re-encodes to the
// same literal bytes, written out below, so the packet - not gopcua's
// own decode half - is the yardstick. What it deliberately does not
// assert: the Go value the decoder produced - the unit table in
// ua/variant_test.go holds that; that ua.NewVariant builds these values
// - it rejects an array whose ByteString elements differ in length or
// contain a nil, so the packets here come off the wire, which is how a
// client meets such a value; and multi-dimensional arrays, which the
// same unit table covers. The scalar control pins the other edge of the
// fix this row rides on: a scalar []byte must keep encoding as one
// ByteString rather than come apart into an array of Bytes, which is the
// fix a regression to the other side of this defect's coin would make.
//
// The byte sequences asserted here were checked against two reference
// stacks' encoders, both of which write them for these values:
// open62541's ua_types_encoding_binary.c (master) takes
// Variant_encodeBinary's array arm to Array_encodeBinary:1168, whose
// Array_encodeBinaryComplex loop at :482 encodes each element, a
// ByteString element through String_encodeBinary, registered for the
// ByteString type at :1787 - an Int32 length then the bytes, -1 for
// null; UA-.NETStandard's BinaryEncoder.cs (master,
// src/Opc.Ua.Types/Encoders/) takes WriteArrayVariantValue's
// BuiltInType.ByteString arm to WriteByteStringArray:1369, which writes
// the array length then calls WriteByteString:610 per element - again
// an Int32 length then the bytes, -1 for null. A known-good stack
// passes this row; gopcua wrote the mask, the array length and nothing
// behind it, with no error, until the fix to Variant.encode landed.

package encoding

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/gopcua/opcua/ua"
)

func TestVariantEncodesTheElementsOfAByteStringArray(t *testing.T) {
	// gopcua did not do this until the fix to Variant.encode that landed
	// with this row; it passes since.

	// mask 0x8f is ByteString | array values, and the four bytes behind
	// it are the array length §5.2.2.16 defines. Each packet's bytes are
	// both the input and the expected output, so nothing here measures
	// gopcua against itself.
	packets := []struct {
		name string
		b    []byte
	}{
		{
			name: "two elements of different lengths",
			b: []byte{
				0x8f,                   // ByteString | array values
				0x02, 0x00, 0x00, 0x00, // array length
				0x01, 0x00, 0x00, 0x00, 'a', // "a"
				0x02, 0x00, 0x00, 0x00, 'b', 'c', // "bc"
			},
		},
		{
			name: "a null element",
			b: []byte{
				0x8f,
				0x02, 0x00, 0x00, 0x00,
				0x01, 0x00, 0x00, 0x00, 'a',
				0xff, 0xff, 0xff, 0xff, // null ByteString, §5.2.2.7's -1
			},
		},
		{
			name: "an empty array",
			b: []byte{
				0x8f,
				0x00, 0x00, 0x00, 0x00,
			},
		},
		{
			name: "the null array",
			b: []byte{
				0x8f,
				0xff, 0xff, 0xff, 0xff,
			},
		},
	}

	var detail string
	encodes := true
	for _, p := range packets {
		v, err, panicked := decodeVariantRecovering(p.b)
		if err != nil || panicked != "" {
			t.Errorf("gopcua's own behaviour made this run unscoreable: decoding %s "+
				"failed (err %v, panic %q)", p.name, err, panicked)
			return
		}
		got, encErr, encPanic := encodeRecovering(v)
		ok := true
		var outcome string
		switch {
		case encPanic != "":
			ok = false
			outcome = fmt.Sprintf("panicked (%s), where §5.2.2.16 encodes each "+
				"element sequentially", encPanic)
		case encErr != nil:
			ok = false
			outcome = fmt.Sprintf("failed with %v, where §5.2.2.16 encodes each "+
				"element sequentially", encErr)
		case !bytes.Equal(got, p.b):
			ok = false
			outcome = fmt.Sprintf("encoded as % x, where the packet is % x", got, p.b)
		default:
			outcome = fmt.Sprintf("encoded as % x, as the packet has it", got)
		}
		if !ok {
			encodes = false
		}
		detail += fmt.Sprintf("\n    %-32s %s", p.name, outcome)
	}

	// The control: a scalar ByteString is a []byte too, so the fix that
	// sends an array of them down the element path must not take the
	// scalar with it. Built with MustVariant rather than off the wire,
	// so the decoder has no part in producing it.
	const scalarWant = "\x0f" + // ByteString, no array bit
		"\x03\x00\x00\x00" + // ByteString length
		"\x01\x02\x03" // the bytes
	scalarGot, scalarErr, scalarPanic := encodeRecovering(ua.MustVariant([]byte{0x01, 0x02, 0x03}))
	scalarOK := true
	var scalarOutcome string
	switch {
	case scalarPanic != "":
		scalarOK = false
		scalarOutcome = fmt.Sprintf("panicked (%s), where §5.2.2.7 encodes one "+
			"length and one body for a scalar ByteString", scalarPanic)
	case scalarErr != nil:
		scalarOK = false
		scalarOutcome = fmt.Sprintf("failed with %v, where §5.2.2.7 encodes one "+
			"length and one body for a scalar ByteString", scalarErr)
	case !bytes.Equal(scalarGot, []byte(scalarWant)):
		scalarOK = false
		scalarOutcome = fmt.Sprintf("encoded as % x, where §5.2.2.7 makes it % x",
			scalarGot, []byte(scalarWant))
	default:
		scalarOutcome = fmt.Sprintf("encoded as % x, as §5.2.2.7 makes it", scalarGot)
	}

	switch {
	case encodes && scalarOK:
		t.Logf("an array of ByteStrings encodes its elements, and a scalar ByteString "+
			"stays one ByteString:%s\n    %-32s %s", detail, "scalar ByteString", scalarOutcome)
	case !encodes && !scalarOK:
		t.Errorf("§5.2.2.16 has an array bit set encode each element sequentially, and "+
			"§5.2.2.7 gives every ByteString - element or scalar - a length of its own; "+
			"neither holds:%s\n    %-32s %s", detail, "scalar ByteString", scalarOutcome)
	case !encodes:
		t.Errorf("§5.2.2.16 has an array bit set encode each element sequentially, and "+
			"§5.2.2.7 gives every ByteString element a length of its own:%s", detail)
	default:
		t.Errorf("§5.2.2.7 gives a scalar ByteString one length and one body, not an "+
			"array of them:\n    %-32s %s", "scalar ByteString", scalarOutcome)
	}
}
