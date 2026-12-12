//go:build conformance

// A Variant whose encoding mask carries a built-in type id in the range the
// specification has not assigned - 26 through 31 - decodes as a ByteString,
// and a type id above 31 is rejected.
//
// OPC 10000-6 §5.2.2.16 Variant: "The built-in Type Ids 26 through 31 are
// not currently assigned but may be used in the future. Decoders shall
// accept these IDs, assume the Value contains a ByteString or an array of
// ByteStrings and pass both onto the application. Encoders shall not use
// these IDs." A type id greater than 31 is invalid; that rule is gopcua's
// own, and the clause says nothing about ids above the unassigned range.
// The clause gives the decoder a value to hand back and the encoder a
// prohibition, and the two together decide what re-encoding a decoded
// packet may do: the decoded Variant carries the ByteString type id 15
// rather than the id on the wire, so re-encoding it uses the id an encoder
// is allowed to use and never writes 26 through 31.
// This row requires that choice - the value the packet carried, kept, and
// re-encoded under 15 - rather than leaving it open, because a decoder that
// kept the wire id and an encoder that copied it would hand back bytes the
// clause forbids an encoder to write, and a round trip would be the easier
// for hiding it.
//
// The neighbouring rows are
// variant_rejects_an_array_length_that_is_not_a_count_test.go, which is the
// array-length field of the same structure, and
// variant_rejects_dimensions_inconsistent_with_the_array_length_test.go,
// which is the relation between the dimensions and that length; this row is
// the type-id field of the encoding mask, and its array probes travel the
// fields those two rows keep honest. The three are neighbours of each other
// and of nothing else in this directory but
// variant_rejects_more_dimensions_than_the_message_can_hold_test.go,
// which is the remaining Variant row here: the datetime rows read §5.2.2.5
// and the three nil-value rows,
// reference_description_with_nil_fields_encodes_test.go among them, read
// §5.1.2 Table 1 - clauses about other types. gopcua did not do any of this
// until the change that carries this row; it passes since.
//
// The row runs against the shared helpers, with no scripted server in this
// package: every decode goes through decodeVariantRecovering and the
// re-encode through encodeRecovering. See harness.go.
//
// The row decodes a control and three probes. The control - the assigned
// ByteString id 15 carrying the same value as the first probe - must keep
// decoding, so a fix that broke the assigned id cannot pass. The probes are
// a scalar under id 26, a scalar under id 31 - both ends of the unassigned
// range - and an array of four ByteStrings under id 30 with dimensions
// [2, 2], which walks the array-length and dimension fields the neighbouring
// rows own, in the shape a fixed decoder must still walk. Each probe's value
// is asserted against the bytes written out in the packet, and the id-26
// probe's Variant is then re-encoded and the bytes compared to the literal
// ByteString packet: the row does not take gopcua's own encoding as a
// yardstick anywhere, so a decoder and encoder that agreed on the wire id 26
// could not pass it. The array probe is decoded but not re-encoded: a decoded
// array of ByteStrings currently re-encodes without its elements, a separate
// bug on main that will be fixed in its own change. The row also decodes ids
// 32 and 63 and requires an error, not a panic; it deliberately does not
// require a particular status for them - gopcua calls the packet invalid,
// the clause names no error for it, and the detail line reports what the
// decoder raised. It does not cover every id in the range: 26 and 31 are the
// ends, and the array probe's id is arbitrary within it.
//
// No reference stack was read for this row; the packets and the re-encoded
// bytes are written out in this file, from §5.2.2.16's own rule and the
// ByteString encoding §5.2.2.17 defines for the values.

package encoding

import (
	"fmt"
	"testing"

	"github.com/gopcua/opcua/ua"
)

func TestVariantDecodesUnassignedTypeIDsAsByteStrings(t *testing.T) {
	// The control: the assigned ByteString id 15 carrying "abc". It decodes
	// today and the row requires it to keep decoding, so a fix that broke
	// the assigned id cannot pass.
	control, err, panicked := decodeVariantRecovering([]byte{
		0x0f,                                  // variant encoding mask: ByteString
		0x03, 0x00, 0x00, 0x00, 'a', 'b', 'c', // bytestring "abc"
	})
	switch {
	case panicked != "" || err != nil:
		t.Errorf("gopcua's own behaviour made this run unscoreable: the assigned "+
			"ByteString id 15 no longer decodes (err %v, panic %q)", err, panicked)
		return
	default:
		if got, ok := control.Value().([]byte); !ok || string(got) != "abc" {
			t.Errorf("gopcua's own behaviour made this run unscoreable: the assigned "+
				"ByteString id 15 decoded to %#v rather than to the bytestring it carries",
				control.Value())
			return
		}
	}

	// The probes: unassigned ids at both ends of the range and an array with
	// dimensions in the middle of it, each carrying literal values.
	probes := []struct {
		name   string
		packet []byte
		want   interface{}
	}{
		{
			"type id 26 scalar",
			[]byte{
				0x1a,                                  // variant encoding mask: type id 26
				0x03, 0x00, 0x00, 0x00, 'a', 'b', 'c', // bytestring "abc"
			},
			[]byte("abc"),
		},
		{
			"type id 31 scalar",
			[]byte{
				0x1f,                             // variant encoding mask: type id 31
				0x02, 0x00, 0x00, 0x00, 'x', 'y', // bytestring "xy"
			},
			[]byte("xy"),
		},
		{
			"type id 30 array with dimensions",
			[]byte{
				0xde,                   // variant encoding mask: type id 30 | array values | array dimensions
				0x04, 0x00, 0x00, 0x00, // array length
				0x01, 0x00, 0x00, 0x00, 'a', // bytestring "a"
				0x01, 0x00, 0x00, 0x00, 'b', // bytestring "b"
				0x01, 0x00, 0x00, 0x00, 'c', // bytestring "c"
				0x01, 0x00, 0x00, 0x00, 'd', // bytestring "d"
				0x02, 0x00, 0x00, 0x00, // array dimensions length
				0x02, 0x00, 0x00, 0x00, // dimension 1: 2
				0x02, 0x00, 0x00, 0x00, // dimension 2: 2
			},
			[][][]byte{
				{[]byte("a"), []byte("b")},
				{[]byte("c"), []byte("d")},
			},
		},
	}

	// decoded keeps the id-26 Variant for the re-encode below; the other
	// probes only need their verdict.
	decoded := make(map[string]*ua.Variant)
	var detail string
	accepted := true
	for _, p := range probes {
		v, err, panicked := decodeVariantRecovering(p.packet)
		decoded[p.name] = v
		switch {
		case panicked != "":
			accepted = false
			detail += fmt.Sprintf("\n    %-32s panicked (%s), where §5.2.2.16 says the "+
				"decoder shall accept the id and assume a ByteString", p.name, panicked)
		case err != nil:
			accepted = false
			detail += fmt.Sprintf("\n    %-32s rejected with %v, where §5.2.2.16 says "+
				"the decoder shall accept the id and assume a ByteString", p.name, err)
		case v.Type() != ua.TypeIDByteString:
			accepted = false
			detail += fmt.Sprintf("\n    %-32s decoded to type id %d rather than the "+
				"ByteString the clause tells the decoder to assume", p.name, v.Type())
		default:
			got, want := fmt.Sprintf("%x", v.Value()), fmt.Sprintf("%x", p.want)
			if got != want {
				accepted = false
				detail += fmt.Sprintf("\n    %-32s decoded to %s rather than the value "+
					"the packet carries, %s", p.name, got, want)
			} else {
				detail += fmt.Sprintf("\n    %-32s decoded to %x as a ByteString", p.name, p.want)
			}
		}
	}

	// The re-encode: the id-26 Variant must encode to the ByteString packet
	// for the same value, not to a packet that writes the id it arrived
	// under. The expected bytes are written out here; gopcua's own encoding
	// is not its own yardstick.
	var reencoded string
	v := decoded["type id 26 scalar"]
	b, err, panicked := encodeRecovering(v)
	switch {
	case panicked != "" || err != nil:
		accepted = false
		reencoded = fmt.Sprintf("failed (err %v, panic %q)", err, panicked)
	default:
		reencoded = fmt.Sprintf("% x", b)
		want := []byte{0x0f, 0x03, 0x00, 0x00, 0x00, 'a', 'b', 'c'}
		if fmt.Sprintf("% x", b) != fmt.Sprintf("% x", want) {
			accepted = false
			reencoded += fmt.Sprintf(", where an encoder shall not write ids 26 through "+
				"31, so the bytes for the same value under the assigned id are % x", want)
		}
	}

	// The invalid ids: 32 is the first id above the range, 63 the most the
	// six type-id bits can hold. Each must come back rejected, not decoded,
	// not panicked.
	for _, id := range []byte{0x20, 0x3f} {
		_, err, panicked := decodeVariantRecovering([]byte{id})
		switch {
		case panicked != "":
			accepted = false
			detail += fmt.Sprintf("\n    mask %02x                             panicked (%s), where "+
				"gopcua calls the id invalid and a decoder must not crash on it", id, panicked)
		case err == nil:
			accepted = false
			detail += fmt.Sprintf("\n    mask %02x                             decoded, where "+
				"gopcua rejects ids above 31 as invalid", id)
		default:
			detail += fmt.Sprintf("\n    mask %02x                             rejected with %v",
				id, err)
		}
	}

	const (
		// accepts is the clause's requirement for the unassigned range, in
		// the words the failure arms below share.
		accepts = "§5.2.2.16 says a decoder shall accept type ids 26 through 31 " +
			"and assume the value is a ByteString or an array of ByteStrings"
		// rejects is gopcua's own rule for the ids above the range; the
		// clause does not name one.
		rejects = "gopcua rejects any type id greater than 31 as invalid"
	)
	switch {
	case accepted:
		t.Logf("type ids 26 through 31 decode as ByteStrings and re-encode " +
			"under the assigned id, and ids above 31 are rejected")
	default:
		t.Errorf("%s, and %s, and the id-26 probe re-encodes to %s:%s",
			accepts, rejects, reencoded, detail)
	}
}
