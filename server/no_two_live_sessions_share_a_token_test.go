package server

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// No two live sessions share an AuthenticationToken: a token handed out
// twice lets a request land in another client's session, which is exactly
// the confusion OPC 10000-4 §5.7.2.2 Table 15 forbids for the
// AuthenticationToken: it "shall not be reused in a way that the Client or
// the Server has a chance of confusing them with a previous or existing
// Session." No conformance unit covers this.
//
// Neighbouring tests: session_token_is_a_bytestring_of_at_least_32_bytes_test.go
// pins the token's shape and
// session_token_collision_orphans_the_earlier_session_test.go demonstrates
// what a collision does; this test pins the invariant the fix builds in and
// nothing else.
//
// The test runs against the session broker directly, in-package: it calls
// newSessionBroker(nil).NewSession() in a bounded loop - no server is
// started, nothing goes on the wire.
//
// The test pins the fix's invariant (GHSA-6wrc-2rvm-v2fw entropy half,
// Linear ENG-9133, fixed for v0.9.6): NewSession mints the token under the
// broker lock and re-mints until it is unique among the live sessions, so
// no two live sessions can share a token by construction. Before that fix
// (uint32(mrand.Int31()), a 31-bit space) the test held only
// probabilistically: 1000 draws repeated a token with probability about
// 1000^2/2^33 = 2.3e-4, and gopcua passed it anyway, measured by this
// test, which is why the test carries no knownBug constant.
//
// The test mints 1000 sessions into one broker, all live, and requires
// every token to be distinct. It deliberately does not score the token's
// shape (the ByteString test) or the no-repeat bound (the collision test),
// and it does not mint concurrently: the fix holds the
// broker lock across the mint, so the guarantee does not depend on the
// test's scheduling.

func TestNoTwoLiveSessionsShareAToken(t *testing.T) {
	const mints = 1000

	sb := newSessionBroker(nil)
	seen := make(map[string]int, mints)
	var repeat string
	for i := 0; i < mints; i++ {
		tok := sb.NewSession().AuthTokenID
		require.NotNil(t, tok, "a minted session carries no AuthenticationToken")
		key := tok.String()
		if _, ok := seen[key]; ok {
			repeat = fmt.Sprintf("token %s minted at #%d repeats mint #%d", key, i, seen[key])
			break
		}
		seen[key] = i
	}
	require.Empty(t, repeat,
		"OPC 10000-4 §5.7.2.2 Table 15 forbids an AuthenticationToken that Client or Server could confuse with an existing Session; %s", repeat)
	t.Logf("%d sessions minted, %d distinct tokens", mints, len(seen))
}
