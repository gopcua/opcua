package server

import (
	"testing"

	"github.com/gopcua/opcua/server/attrs"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

// Node.BrowseName, Node.DisplayName and Node.Description survive a stored
// attribute value of the wrong type: each answers its own zero value
// instead of panicking the server.
//
// The three accessors read the attribute map and assert the stored value's
// Go type unchecked: BrowseName v.Value().(*ua.QualifiedName) at
// server/node.go:214, DisplayName v.Value().(*ua.LocalizedText) at
// server/node.go:226, Description v.Value().(*ua.LocalizedText) at
// server/node.go:242. The Write service stores client-supplied values
// unvalidated (Node.SetAttribute, server/node.go:192, whose TODO says
// "probably need to do some type checking here"), so a wrong-typed value
// reaches the map today. The fix this row is written for refuses such
// writes on the wire and adds a type switch to each accessor, mirroring
// the pattern Node.DataType already has (server/node.go:274-281), whose
// default arm answers ua.NewTwoByteExpandedNodeID(0) - a safe zero value -
// instead of asserting. This row pins that same depth for the other three
// accessors: the wire refusal is scored over the wire in
// tests/server/wrong_typed_attribute_write_is_refused_and_not_stored_test.go,
// and this row holds the accessors themselves.
//
// The value here is planted straight into the attribute map, not written
// through SetAttribute: the fix's write refusal is one layer up, and the
// guard must hold for every other way a wrong-typed value can already sit
// in the map - a hand-built Attributes map passed to NewNode (the public
// constructor; tests/go/server.go builds nodes that way), a direct map
// write by application code holding a Node, or a value stored before the
// fix landed. Planting after NewVariableNode also keeps sanitize() out of
// the way: sanitize calls DisplayName() itself, and a wrong-typed
// DisplayName planted through the constructor would panic there before
// this row ever reached the accessor. Measured on this tree, each of the
// three wrong-typed cases panics in "interface conversion: interface {}
// is string, not *ua.QualifiedName" (and *ua.LocalizedText), the same
// assertion the client accessors die on.
//
// TODO(oss-baseline) closed: the zero value the accessors answer for a
// wrong-typed stored value is a Go API decision and stands as pinned -
// &ua.QualifiedName{} and &ua.LocalizedText{}, the values each accessor
// already answers for a missing attribute (its own nil guard), the
// mirror of DataType's default arm (server/node.go:274-281). An error
// return would change their signatures and is not pinned.
//
// Deliberately not scored here: a stored DataValue carrying no Variant at
// all. Its guard v == nil || v.Value.Value() == nil dereferences the nil
// *ua.Variant before the fix's type switch is reached, and it panics on
// this tree too (measured: nil pointer dereference) - one layer earlier
// than the type this row scores, and a shape the fix's review should take
// with the switch, not this row.
//
// The three well-typed controls are green on this tree and stay green:
// they prove the scored arms red for the type and not for the map.

func TestNodeAccessorsSurviveAWrongTypedAttribute(t *testing.T) {
	cases := []struct {
		name   string
		attr   ua.AttributeID
		val    *ua.DataValue
		want   any
		scored bool
	}{
		// The scored arms: a wrong-typed stored value answers the
		// accessor's zero value, not a panic.
		{"BrowseName wrong type", ua.AttributeIDBrowseName,
			DataValueFromValue("not a QualifiedName"), &ua.QualifiedName{}, true},
		{"DisplayName wrong type", ua.AttributeIDDisplayName,
			DataValueFromValue("not a LocalizedText"), &ua.LocalizedText{}, true},
		{"Description wrong type", ua.AttributeIDDescription,
			DataValueFromValue(int32(7)), &ua.LocalizedText{}, true},

		// The controls: a well-typed stored value passes through, on
		// this tree as after the fix.
		{"BrowseName well-typed", ua.AttributeIDBrowseName,
			DataValueFromValue(attrs.BrowseName("temperature")), attrs.BrowseName("temperature"), false},
		{"DisplayName well-typed", ua.AttributeIDDisplayName,
			DataValueFromValue(attrs.DisplayName("temperature", "")), attrs.DisplayName("temperature", ""), false},
		// attrs has no Description helper; DisplayName is its LocalizedText
		// constructor, and Description's type is LocalizedText.
		{"Description well-typed", ua.AttributeIDDescription,
			DataValueFromValue(attrs.DisplayName("a description", "")), attrs.DisplayName("a description", ""), false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			n := NewVariableNode(ua.NewNumericNodeID(1, 100), "temperature", int32(7))

			// Planted after construction, per the header: sanitize()
			// runs inside NewVariableNode and would call DisplayName()
			// itself on a wrong-typed value planted through the
			// constructor.
			n.attr[tc.attr] = tc.val

			var got any
			panicked, panicVal := func() (panicked bool, v any) {
				defer func() { v = recover(); panicked = v != nil }()
				switch tc.attr {
				case ua.AttributeIDBrowseName:
					got = n.BrowseName()
				case ua.AttributeIDDisplayName:
					got = n.DisplayName()
				case ua.AttributeIDDescription:
					got = n.Description()
				}
				return
			}()

			if !tc.scored {
				require.False(t, panicked,
					"a well-typed stored value must reach the caller without a panic")
				require.Equal(t, tc.want, got,
					"the well-typed stored value must pass through")
				return
			}

			switch {
			case panicked:
				t.Errorf("Node's %s accessor panicked on a wrong-typed stored value "+
					"instead of answering its zero value: %v", tc.attr, panicVal)
			default:
				require.Equal(t, tc.want, got,
					"the accessor must answer its own zero value for a wrong-typed stored attribute")
			}
		})
	}
}
