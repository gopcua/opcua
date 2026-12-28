package server

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gopcua/opcua/ua"
)

// A repeated AuthenticationToken would silently replace the earlier live
// session in the broker map - last write wins - and orphan it, though it
// was never closed: a victim holding the earlier token would be re-bound
// to the newest session without any error or log. That is exactly the
// confusion OPC 10000-4 §5.7.2.2 Table 15 forbids for the
// AuthenticationToken: it "shall not be reused in a way that the Client
// or the Server has a chance of confusing them with a previous or
// existing Session." No conformance unit covers this.
//
// Neighbouring tests: session_token_is_a_bytestring_of_at_least_32_bytes_test.go
// pins the token's shape NewSession mints and
// no_two_live_sessions_share_a_token_test.go pins the distinctness among
// live sessions the mint's retry guarantees; this test pins the width of
// the token space itself: no repeat anywhere in a 300000-draw sample,
// including of tokens whose holders are long closed, where the retry
// cannot help.
//
// The test runs against the session broker directly, in-package: it calls
// newSessionBroker(nil).NewSession() in a bounded birthday loop - no
// server is started, nothing goes on the wire. Each session is closed
// right after it is minted: only the orphaning demonstration this row
// began as needed the first holder of a repeated token live, and 300000
// live sessions peak near 1 GB of heap (measured: 991 MB on amd64) -
// too heavy for the 386 CI job.
//
// The row's history: it began as the demonstration half of the advisory
// verification (server/zz_gopcuaghsa6wrc_entropy_test.go, retired by the
// fix) - on the defect's own mechanics, mint until the global math/rand
// source repeated a token within 300000 draws, which a 2^31 space does
// near draw 58000, and the broker map kept only the newest session. The
// fix (GHSA-6wrc-2rvm-v2fw entropy half, Linear ENG-9133, v0.9.6) mints
// a 32-byte crypto/rand ByteString NodeID under the broker lock until it
// is unique among the live sessions, so the collision the demonstration
// fed on is unreachable: a repeat within the 300000-draw bound has
// probability about 300000^2/2^257 = 4e-67, and the row now asserts
// that no-collision outcome, closing each session as it goes.

func TestSessionTokenCollisionOrphansTheEarlierSession(t *testing.T) {
	const birthdayBound = 300000

	sb := newSessionBroker(nil)
	seen := make(map[string]int, birthdayBound)
	var first, second int
	var tok *ua.NodeID
	collided := false
	for i := 0; i < birthdayBound && !collided; i++ {
		s := sb.NewSession()
		require.NotNil(t, s.AuthTokenID, "a minted session carries no AuthenticationToken")
		key := s.AuthTokenID.String()
		if f, ok := seen[key]; ok {
			first, second, tok, collided = f, i, s.AuthTokenID, true
			break
		}
		seen[key] = i
		sb.Close(s.AuthTokenID)
	}

	switch {
	case collided:
		t.Errorf("OPC 10000-4 §5.7.2.2 Table 15 forbids an AuthenticationToken that Client or Server could confuse with an existing Session: "+
			"tokens minted at #%d and #%d repeated (%s)", first, second, tok)
	default:
		t.Logf("no two of %d minted sessions shared a token", birthdayBound)
	}
}
