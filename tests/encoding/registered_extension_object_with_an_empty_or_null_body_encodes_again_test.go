//go:build conformance

// An ExtensionObject of a registered type whose body is empty, or has the
// null length -1, either fails to decode or decodes into an object that
// encodes again to the bytes that went in. It never decodes into an object
// that cannot be encoded.
//
// OPC 10000-6 §5.2.2.15:
// "When a decoder encounters an ExtensionObject it shall check if it
// recognizes the DataTypeEncoding identifier. If it does, then it can call
// the appropriate function to decode the object body."
// https://reference.opcfoundation.org/Core/Part6/v105/docs/5.2.2.15
//
// No conformance unit covers this: Part 7's units are service units, and
// this is a Part 6 mapping obligation.
//
// An empty body is a value only of a structure without fields, and -1 is
// no body at all, so the clause does not say what such an object decodes
// into. The row accepts both answers the reference stacks give: a decode
// error, or an object that keeps what it read. gopcua passes it since
// GHSA-93wx-mv22-h8hr; before it, the decoder returned early for both lengths
// with Value nil and the mask still saying a body is encoded, and encoding
// that object panicked (reflect.ValueOf(nil).Type()).
//
// The nearest row is unrecognized_extension_object_encodes_again_test.go,
// which scores the same round trip for a type no registry holds. This row
// scores a type the registry does hold.
//
// The row runs against the shared helpers: the decode goes through
// decodeRecovering and the encode through encodeRecovering, which turn a
// panic into a value the row reports. See harness.go.
//
// The packets are literal bytes: Table 25's shape with the TypeId of
// AnonymousIdentityToken's binary encoding (i=321), which gopcua registers
// and which has a field, mask 0x01, and a Length of 0 or -1. The row does
// not score which of the two answers a decoder gives, nor what Value or
// Body() hold.
//
// The reference stack, as read and not run: open62541 at
// 7a81b6ab8777597ca996a6988813c2599ae4111b takes the error arm for both
// packets. src/ua_types_encoding_binary.c ExtensionObject_decodeBinaryContent
// (lines 1003-1037) reads the Length as an unsigned 32-bit value, so -1
// fails the check at line 1029, and runs the type's decoder on an empty
// body, which fails for a type with fields.

package encoding

import (
	"bytes"
	"testing"

	"github.com/gopcua/opcua/ua"
)

func TestRegisteredExtensionObjectWithAnEmptyOrNullBodyEncodesAgain(t *testing.T) {
	for _, c := range []struct {
		name   string
		packet []byte
	}{
		{"empty body", []byte{
			0x01, 0x00, 0x41, 0x01, // TypeId: i=321, AnonymousIdentityToken
			0x01,                   // Encoding: ByteString body
			0x00, 0x00, 0x00, 0x00, // Length: 0
		}},
		{"null body", []byte{
			0x01, 0x00, 0x41, 0x01, // TypeId: i=321, AnonymousIdentityToken
			0x01,                   // Encoding: ByteString body
			0xff, 0xff, 0xff, 0xff, // Length: -1
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := new(ua.ExtensionObject)
			_, err, panicked := decodeRecovering(c.packet, e)
			switch {
			case panicked != "":
				t.Errorf("decoding the packet panicked (%s)", panicked)
				return
			case err != nil:
				t.Logf("the packet failed to decode: %v", err)
				return
			}

			out, err, panicked := encodeRecovering(e)
			switch {
			case panicked != "":
				t.Errorf("the packet decoded without an error, and encoding the object panicked (%s)", panicked)
			case err != nil:
				t.Errorf("the packet decoded without an error, and encoding the object failed: %v", err)
			case !bytes.Equal(out, c.packet):
				t.Errorf("the object encoded to % x where % x went in", out, c.packet)
			default:
				t.Logf("the packet decoded, and the %d bytes that went in came back out", len(out))
			}
		})
	}
}
