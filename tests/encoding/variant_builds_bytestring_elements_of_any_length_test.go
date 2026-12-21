//go:build conformance

// An array of ByteStrings whose elements differ in length builds from the
// Go value an application holds and encodes each element with a length of
// its own; the lengths of the elements are not dimensions of the array.
//
// OPC 10000-6 §5.2.2.16, Table 26, Value: "If the array bit is set in the
// encoding mask, then each element in the array is encoded sequentially."
// The same clause's array fields: "Multi-dimensional arrays are encoded
// as a one-dimensional array and this field specifies the total number of
// elements", "The length of each dimension encoded as a sequence of Int32
// values". And §5.2.2.7: "A ByteString is encoded as sequence of bytes
// preceded by its length in bytes. The length is encoded as a 32-bit
// signed integer as described above. If the length of the byte string is
// -1 then the byte string is 'null'." Each element of an array of
// ByteStrings is a ByteString with a length of its own, so the elements
// of such an array have no length to share, and the dimensions of a
// multi-dimensional one come from the shape of the array, never from the
// lengths of the ByteStrings in it.
//
// The neighbouring rows are
// variant_encodes_the_elements_of_a_bytestring_array_test.go, which holds
// the encode side of these same elements for values that come off the
// wire, and the three decode-side reject rows,
// variant_rejects_an_array_length_that_is_not_a_count_test.go,
// variant_rejects_more_dimensions_than_the_message_can_hold_test.go and
// variant_rejects_dimensions_inconsistent_with_the_array_length_test.go,
// which read §5.2.2.16's array fields and each stop before the elements
// those fields frame. What separates this row from the encode-side
// neighbour is the path in: its packets come off the wire because the
// constructor refused these values, and this row is that missing half -
// the Go value an application holds reaching the Variant, which is the
// route by which a client writes one.
//
// The row runs against the shared helpers, with no scripted server in
// this package: each value is offered to ua.NewVariant directly - the
// behaviour under test is the constructor's, and MustVariant would turn
// the unfixed library's error into a panic that ends the whole run - and
// the encoding of what it accepts goes through encodeRecovering, which
// turns a panic in the encode into a value the case reports. See harness.go.
//
// What the row asserts is that each value builds and encodes to the
// literal bytes written out below - mask, array length, one Int32 length
// and body per element, and, for the two-dimensional value, the trailing
// dimension count and dimensions - so nothing here measures gopcua
// against itself. The control asserts the other side of the boundary: a
// ragged slice whose inner slices are not ByteStrings still refuses to
// build, because its dimensions cannot multiply to a total §5.2.2.16
// could frame, and a fix that stopped checking balance altogether would
// put a message no decoder can read on the wire; the row requires the
// refusal to stay an error, not a panic, and names no error, since the
// clauses name none. What the row deliberately does not assert: the Go
// value the constructor kept - the unit table in ua/variant_test.go
// holds the shapes it covers; ByteArray, which stays Byte[] - the same
// unit table holds it; and the decode half, which the reject rows hold.
//
// The byte sequences asserted here follow the encoding the neighbouring
// encode-side row pinned against two reference stacks' encoders -
// open62541's Array_encodeBinary reaching String_encodeBinary per
// ByteString element, and UA-.NETStandard's WriteByteStringArray calling
// WriteByteString per element, named with their lines in that row's
// header - both of which write one Int32 length and body per element for
// these shapes. No stack was read freshly for this row, and the
// constructor half of the behaviour - a Go value into a Variant - is
// gopcua's own API, which no other stack shares. A known-good stack
// passes the wire half of this row; gopcua refused to build these values
// at all, "unbalanced multi-dimensional array", until the sliceDim fix
// landed.

package encoding

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/gopcua/opcua/ua"
)

func TestVariantBuildsByteStringElementsOfAnyLength(t *testing.T) {
	// mask 0x8f is ByteString | array values, and the four bytes behind
	// it are the array length §5.2.2.16 defines. mask 0xcf adds the
	// array dimensions bit, whose trailing count and Int32s the
	// two-dimensional value carries. The expected bytes are written out
	// in each case, so the yardstick is the wire, not gopcua's own
	// decode half.
	values := []struct {
		name string
		val  interface{}
		want []byte
	}{
		{
			name: "a one-dimensional array whose elements differ in length",
			val:  [][]byte{{0x00, 0x01}, {0x09}},
			want: []byte{
				0x8f,                   // ByteString | array values
				0x02, 0x00, 0x00, 0x00, // array length
				0x02, 0x00, 0x00, 0x00, 0x00, 0x01, // {0x00, 0x01}
				0x01, 0x00, 0x00, 0x00, 0x09, // {0x09}
			},
		},
		{
			name: "a two-dimensional array whose ByteString elements differ in length",
			val: [][][]byte{
				{{0x01}, {0x02, 0x03}},
				{{0x04, 0x05, 0x06}, {}},
			},
			want: []byte{
				0xcf,                   // ByteString | array values | array dimensions
				0x04, 0x00, 0x00, 0x00, // array length
				0x01, 0x00, 0x00, 0x00, 0x01, // {0x01}
				0x02, 0x00, 0x00, 0x00, 0x02, 0x03, // {0x02, 0x03}
				0x03, 0x00, 0x00, 0x00, 0x04, 0x05, 0x06, // {0x04, 0x05, 0x06}
				0x00, 0x00, 0x00, 0x00, // the empty ByteString, length 0
				0x02, 0x00, 0x00, 0x00, // array dimensions length
				0x02, 0x00, 0x00, 0x00, // dimension 0
				0x02, 0x00, 0x00, 0x00, // dimension 1
			},
		},
	}

	var detail string
	builds := true
	for _, c := range values {
		va, err := ua.NewVariant(c.val)
		ok := true
		var outcome string
		switch {
		case err != nil:
			ok = false
			outcome = fmt.Sprintf("NewVariant failed with %v, where the elements "+
				"are ByteString values with lengths of their own, not a second "+
				"array dimension", err)
		default:
			got, encErr, encPanic := encodeRecovering(va)
			switch {
			case encPanic != "":
				ok = false
				outcome = fmt.Sprintf("panicked (%s), where §5.2.2.16 encodes each "+
					"element sequentially", encPanic)
			case encErr != nil:
				ok = false
				outcome = fmt.Sprintf("Encode failed with %v, where §5.2.2.16 "+
					"encodes each element sequentially", encErr)
			case !bytes.Equal(got, c.want):
				ok = false
				outcome = fmt.Sprintf("encoded as % x, where the wire has it % x",
					got, c.want)
			default:
				outcome = fmt.Sprintf("encoded as % x, as the wire has it", got)
			}
		}
		if !ok {
			builds = false
		}
		detail += fmt.Sprintf("\n    %-56s %s", c.name, outcome)
	}

	// The control: the balance rule a ByteString element must not be
	// mistaken for still governs the slices that really are dimensions.
	// A ragged array of Int32 has no dimensions whose product is a total
	// §5.2.2.16 could frame, so the constructor must keep refusing it -
	// Int32 rather than Int, whose slices the constructor's own type gate
	// already refuses before the balance rule is reached.
	_, raggedErr := ua.NewVariant([][]int32{{1, 1}, {2, 2, 2}, {3}})
	controlOK := true
	var controlOutcome string
	switch {
	case raggedErr != nil:
		controlOutcome = fmt.Sprintf("refused with %v, as it must", raggedErr)
	default:
		controlOK = false
		controlOutcome = "built, where its dimensions cannot multiply to a total"
	}

	switch {
	case builds && controlOK:
		t.Logf("an array of ByteStrings builds from elements of any length and "+
			"encodes each with a length of its own, and slices that are really "+
			"dimensions still have to balance:%s\n    %-56s %s", detail,
			"a ragged [][]int32", controlOutcome)
	case !builds && !controlOK:
		t.Errorf("§5.2.2.16 encodes an array's elements sequentially and §5.2.2.7 "+
			"gives every ByteString a length of its own, so the elements of a "+
			"ByteString array need not match, and a slice that really is a "+
			"dimension still has to balance; neither holds:%s\n    %-56s %s",
			detail, "a ragged [][]int32", controlOutcome)
	case !builds:
		t.Errorf("§5.2.2.16 encodes an array's elements sequentially and §5.2.2.7 "+
			"gives every ByteString a length of its own, so the elements of a "+
			"ByteString array need not match:%s", detail)
	default:
		t.Errorf("a slice whose inner slices are not ByteStrings has no dimensions "+
			"whose product is a total §5.2.2.16 could frame, so it must keep "+
			"refusing to build:\n    %-56s %s", "a ragged [][]int32", controlOutcome)
	}
}
