package opcua

import (
	"context"
	"testing"

	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

// The five typed Node attribute accessors - BrowseName, Description,
// DisplayName, AccessLevel and UserAccessLevel - answer an error when the
// Read result they read carries a Variant that is null or of the wrong
// type, instead of panicking on the caller's goroutine. They already return
// (T, error), so hardening them changes no signature.
//
// Each accessor takes the Variant from Node.Attribute (node.go:115) and
// then asserts its Go type with an unchecked type assertion: BrowseName
// v.Value().(*ua.QualifiedName) at node.go:48, Description and DisplayName
// v.Value().(*ua.LocalizedText) at node.go:57 and node.go:66, AccessLevel
// and UserAccessLevel v.Value().(uint8) at node.go:77 and node.go:96. A
// Read answer is data from the wire, and a server that is buggy or
// malformed can answer Good with no Variant at all (a DataValue carrying
// only the status) or with a Variant of any type it likes - the same
// position the result-count guards were written for: OPC 10000-4 §5.11.2.2
// sizes Read's results, but nothing on the wire promises the typed shape
// each accessor then asserts unchecked. Measured on this tree, every one
// of the ten malformed shapes below panics: the null Variant in a nil
// pointer dereference - Variant.Value (ua/variant.go:117) reads m.value on
// the nil *Variant Attribute handed it - and each wrong type in
// "interface conversion: interface {} is string, not *ua.QualifiedName"
// (and *ua.LocalizedText, and "is int32, not uint8"). A server the caller
// did not choose thereby ends the caller's process; the fix this row is
// written for turns each panic into the error the accessors already
// return.
//
// This is the second half of the class the library has already published
// once: GHSA-j7fm-9qq8-2q35, the result-count checks - checkResultCount
// (client.go:1492) and its rows in node_test.go
// (TestNodeAttributeRejectsWrongReadResults and neighbours) turned a panic
// over a malformed Read answer's length into Bad_UnknownResponse. Those
// rows harden the answer's length; this one hardens its value.
//
// TODO(oss-baseline) closed: the exact error value the accessors return
// for a malformed answer stays the fix's choice. The suggestion, recorded
// for the fix's review: per-arm ua.StatusBadTypeMismatch for a wrong-typed
// Variant, ua.StatusBadUnknownResponse for a null Variant, matching the
// GHSA-j7fm-9qq8-2q35 result-count family; open62541's client answers
// BadTypeMismatch for wrong-typed scalars (ua_client_highlevel.c). This
// row pins only that an error is returned and no panic escapes, and
// deliberately pins nothing about the T returned beside it; the fix's
// review should tighten these arms once it has picked the value.
//
// The five well-typed controls are green on this tree and stay green: they
// prove the scored arms red for the variant's type and not for the read
// path itself.

func TestNodeAccessorsRejectAMalformedReadAnswer(t *testing.T) {
	ctx := context.Background()

	// oneGoodAnswer answers the accessor's single Read with dv as its only
	// result, under status Good.
	oneGoodAnswer := func(dv *ua.DataValue) *ua.ReadResponse {
		return &ua.ReadResponse{
			ResponseHeader: &ua.ResponseHeader{},
			Results:        []*ua.DataValue{dv},
		}
	}

	newNode := func(dv *ua.DataValue) *Node {
		return NewNode(ua.NewNumericNodeID(0, id.Server_ServerStatus), &readStubClient{read: oneGoodAnswer(dv)})
	}

	// nullVariant is a Good answer that carries no Variant at all; a server
	// encoding only the DataValue's status sends this shape.
	nullVariant := &ua.DataValue{Status: ua.StatusOK}

	cases := []struct {
		name    string
		dv      *ua.DataValue
		call    func(*Node) (any, error)
		want    any
		wantErr bool
	}{
		// The scored arms: a Good answer whose Variant is null or of the
		// wrong type must come back as an error.
		{"BrowseName null variant", nullVariant,
			func(n *Node) (any, error) { return n.BrowseName(ctx) }, nil, true},
		{"BrowseName wrong type", &ua.DataValue{Status: ua.StatusOK, Value: ua.MustVariant("not a QualifiedName")},
			func(n *Node) (any, error) { return n.BrowseName(ctx) }, nil, true},
		{"Description null variant", nullVariant,
			func(n *Node) (any, error) { return n.Description(ctx) }, nil, true},
		{"Description wrong type", &ua.DataValue{Status: ua.StatusOK, Value: ua.MustVariant("not a LocalizedText")},
			func(n *Node) (any, error) { return n.Description(ctx) }, nil, true},
		{"DisplayName null variant", nullVariant,
			func(n *Node) (any, error) { return n.DisplayName(ctx) }, nil, true},
		{"DisplayName wrong type", &ua.DataValue{Status: ua.StatusOK, Value: ua.MustVariant("not a LocalizedText")},
			func(n *Node) (any, error) { return n.DisplayName(ctx) }, nil, true},
		{"AccessLevel null variant", nullVariant,
			func(n *Node) (any, error) { return n.AccessLevel(ctx) }, nil, true},
		{"AccessLevel wrong type", &ua.DataValue{Status: ua.StatusOK, Value: ua.MustVariant(int32(7))},
			func(n *Node) (any, error) { return n.AccessLevel(ctx) }, nil, true},
		{"UserAccessLevel null variant", nullVariant,
			func(n *Node) (any, error) { return n.UserAccessLevel(ctx) }, nil, true},
		{"UserAccessLevel wrong type", &ua.DataValue{Status: ua.StatusOK, Value: ua.MustVariant(int32(7))},
			func(n *Node) (any, error) { return n.UserAccessLevel(ctx) }, nil, true},

		// The controls: the same read path under a well-typed answer
		// returns the value and no error, on this tree as after the fix.
		{"BrowseName well-typed", &ua.DataValue{Status: ua.StatusOK, Value: ua.MustVariant(&ua.QualifiedName{NamespaceIndex: 2, Name: "ServerStatus"})},
			func(n *Node) (any, error) { return n.BrowseName(ctx) }, &ua.QualifiedName{NamespaceIndex: 2, Name: "ServerStatus"}, false},
		{"Description well-typed", &ua.DataValue{Status: ua.StatusOK, Value: ua.MustVariant(&ua.LocalizedText{Text: "the server status"})},
			func(n *Node) (any, error) { return n.Description(ctx) }, &ua.LocalizedText{Text: "the server status"}, false},
		{"DisplayName well-typed", &ua.DataValue{Status: ua.StatusOK, Value: ua.MustVariant(&ua.LocalizedText{Text: "ServerStatus"})},
			func(n *Node) (any, error) { return n.DisplayName(ctx) }, &ua.LocalizedText{Text: "ServerStatus"}, false},
		{"AccessLevel well-typed", &ua.DataValue{Status: ua.StatusOK, Value: ua.MustVariant(uint8(ua.AccessLevelTypeCurrentRead))},
			func(n *Node) (any, error) { return n.AccessLevel(ctx) }, ua.AccessLevelType(ua.AccessLevelTypeCurrentRead), false},
		{"UserAccessLevel well-typed", &ua.DataValue{Status: ua.StatusOK, Value: ua.MustVariant(uint8(ua.AccessLevelTypeCurrentRead | ua.AccessLevelTypeCurrentWrite))},
			func(n *Node) (any, error) { return n.UserAccessLevel(ctx) }, ua.AccessLevelType(ua.AccessLevelTypeCurrentRead | ua.AccessLevelTypeCurrentWrite), false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			n := newNode(tc.dv)

			var got any
			var err error
			panicked, panicVal := func() (panicked bool, v any) {
				defer func() { v = recover(); panicked = v != nil }()
				got, err = tc.call(n)
				return
			}()

			if !tc.wantErr {
				require.False(t, panicked,
					"a well-typed Read answer must reach the caller without a panic")
				require.NoError(t, err, "a well-typed Read answer must not error")
				require.Equal(t, tc.want, got, "the well-typed answer's value must pass through")
				return
			}

			switch {
			case panicked:
				t.Errorf("%s must come back as an error, not a panic on the caller's "+
					"goroutine: %v", tc.name, panicVal)
			default:
				require.Error(t, err, "a malformed Read answer must come back as an error")
			}
		})
	}
}
