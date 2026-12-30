package server

import (
	"testing"

	"github.com/gopcua/opcua/server/attrs"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

// Node.BrowseName, Node.DisplayName and Node.Description answer an empty value
// instead of panicking when the stored attribute has the wrong type.
//
// The test writes the attribute map directly, because Node.SetAttribute
// refuses such a value. An application can still store one, for example a
// BrowseName of the wrong type in the attributes it passes to NewNode.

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

			// Set after construction, because NewVariableNode replaces a DisplayName
			// of the wrong type.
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
