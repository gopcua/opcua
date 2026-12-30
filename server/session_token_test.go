package server

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gopcua/opcua/ua"
)

// OPC 10000-4 §7.35 asks for a random ByteString of at least 32 bytes.
func TestSessionTokenIsAByteStringOfAtLeast32Bytes(t *testing.T) {
	sb := newSessionBroker(nil)
	for range 8 {
		tok := sb.NewSession().AuthTokenID
		require.Equal(t, ua.NodeIDTypeByteString, tok.Type())

		// StringID returns the bytes of a ByteString NodeID as base64.
		b, err := base64.StdEncoding.DecodeString(tok.StringID())
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(b), 32)
	}
}

// 300000 tokens are enough to find a repeat if tokens have only 31 random
// bits. Each session is closed right away, because NewSession never repeats the
// token of an open session.
func TestSessionTokensDoNotRepeat(t *testing.T) {
	const n = 300_000

	sb := newSessionBroker(nil)
	seen := make(map[string]bool, n)
	for range n {
		tok := sb.NewSession().AuthTokenID
		key := tok.String()
		require.False(t, seen[key], "token %s repeats", key)
		seen[key] = true
		require.NoError(t, sb.Close(tok))
	}
}
