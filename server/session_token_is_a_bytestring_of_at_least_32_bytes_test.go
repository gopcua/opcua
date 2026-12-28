package server

import (
	"encoding/base64"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gopcua/opcua/ua"
)

// The server mints every session's AuthenticationToken as a ByteString
// NodeID whose identifier is at least 32 bytes of randomness.
//
// The clause: OPC 10000-4 §7.35 (SessionAuthenticationToken): "In some
// cases, the application and the Communication Stack cannot exchange
// information at runtime... In these cases the application shall create a
// random ByteString value that is at least 32 bytes long. This value shall
// be kept secret..." (first ellipsis in the original), and "they should
// always treat the SessionAuthenticationToken as secret information". No
// conformance unit covers this.
//
// §7.35's ByteString form is the branch for a stack that "cannot exchange
// information at runtime"; the UInt32 form requires sender verification
// via SecureChannelId/Certificate, which this broker does not do.
//
// Neighbouring tests: no_two_live_sessions_share_a_token_test.go pins the
// distinctness among live sessions the mint's retry guarantees, and
// session_token_collision_orphans_the_earlier_session_test.go pins the
// no-repeat bound the mint's 32-byte token space carries; this test pins
// the minted token's shape only.
//
// The test runs against the session broker directly, in-package: it calls
// newSessionBroker(nil).NewSession() and reads the minted AuthenticationToken
// - no server is started, nothing goes on the wire.
//
// NewSession mints the AuthenticationToken as a 32-byte crypto/rand
// ByteString NodeID under the broker lock until unique (the entropy half
// of GHSA-6wrc-2rvm-v2fw, Linear ENG-9133, fixed for v0.9.6); the token
// stays opaque to clients.
//
// The test asserts the shape §7.35 mandates for the minted value: the type
// is ByteString and the identifier is at least 32 bytes (read through
// StringID, which base64-encodes a ByteString identifier,
// ua/node_id.go:250). It deliberately does not score the randomness of the
// bytes - a draw cannot be told from a non-random one by looking at it -
// nor the namespace, which §7.35 does not constrain, nor the token's
// secrecy in logs and responses (see the known follow-up below).
//
// The GUID question is closed: a GUID NodeID does not satisfy §7.35's
// ByteString branch (16 bytes, not a ByteString), and the UInt32 form
// requires sender verification, which this broker does not do, so the
// ByteString choice is the only spec-supported opaque-secret form
// for this broker. The three reference stacks' shapes - open62541 a
// 16-byte GUID from its crypto DRBG, UA-.NETStandard a 32-byte
// ByteString, node-opcua a 16-byte ByteString - put this test's demand
// with .NET's and above the others; nothing on the wire asserts the
// type, so the superset is safe.
//
// Known follow-up (tracked internally): the broker's failed-lookup
// warnings log the token when a custom logger is configured
// (server/session_broker.go:64,79) - the echo of §7.35's "they should
// always treat the SessionAuthenticationToken as secret information".
// That echo is not scored here: the entropy fix changed nothing else,
// so a test against it would stay red.

func TestSessionTokenIsAByteStringOfAtLeast32Bytes(t *testing.T) {
	const mints = 8

	sb := newSessionBroker(nil)
	var notByteString, tooShort int
	var example string
	for i := 0; i < mints; i++ {
		tok := sb.NewSession().AuthTokenID
		require.NotNil(t, tok, "a minted session carries no AuthenticationToken")
		if tok.Type() != ua.NodeIDTypeByteString {
			notByteString++
			if example == "" {
				example = tok.String()
			}
			continue
		}
		// StringID of a ByteString NodeID is the base64 of its identifier,
		// so the identifier length is the decoded length. A token that
		// does not decode counts as too short, so the test cannot pass on
		// an undecodable identifier.
		raw, err := base64.StdEncoding.DecodeString(tok.StringID())
		if err != nil || len(raw) < 32 {
			tooShort++
			if example == "" {
				example = fmt.Sprintf("%s (%d decodable bytes)", tok, len(raw))
			}
			continue
		}
	}
	conforms := notByteString == 0 && tooShort == 0

	switch {
	case !conforms:
		t.Errorf("OPC 10000-4 §7.35 requires a minted AuthenticationToken to be a random ByteString value of at least 32 bytes; "+
			"of %d minted sessions %d carried a non-ByteString token and %d a ByteString shorter than 32 bytes, e.g. %s",
			mints, notByteString, tooShort, example)
	default:
		t.Log("every minted AuthenticationToken was a ByteString NodeID of at least 32 bytes")
	}
}
