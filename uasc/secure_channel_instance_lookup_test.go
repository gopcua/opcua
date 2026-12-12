package uasc

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestGetInstancesBySecureChannelIDReturnsACopy verifies that the slice
// a chunk's instances are looked up in is the caller's own copy: a
// renewal appends the new instance under the instances lock from its
// own goroutine (scheduleRenewal, OPC 10000-4 §5.6.2.1: "Clients should
// request a new SecurityToken after 75 % of its lifetime has
// elapsed."), while the caller iterates the returned slice outside the
// lock (verifyAndDecrypt). Returning the bucket's own slice hands the
// caller storage a renewal appends to while it iterates, a data race
// the -race detector reports; this test pins the copy the comment on
// the lookup already promises, which is the part a single-threaded run
// can check. A different race-free fix, such as the caller iterating
// the bucket under instancesMu, would fail this test.
func TestGetInstancesBySecureChannelIDReturnsACopy(t *testing.T) {
	sc := &SecureChannel{instances: map[uint32][]*channelInstance{
		1: {
			{secureChannelID: 1, securityTokenID: 2},
			{secureChannelID: 1, securityTokenID: 3},
		},
	}}

	got := sc.getInstancesBySecureChannelID(1)
	require.Len(t, got, 2)
	require.Same(t, sc.instances[1][0], got[0])
	require.Same(t, sc.instances[1][1], got[1])

	require.NotEqual(t,
		reflect.ValueOf(sc.instances[1]).Pointer(),
		reflect.ValueOf(got).Pointer(),
		"the returned slice must not share the bucket's backing array: a renewal appends to the bucket while the caller iterates the copy")

	require.Empty(t, sc.getInstancesBySecureChannelID(2), "an unknown channel id has no instances")
}
