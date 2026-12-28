// Package synblackhole holds the ReverseHello fixtures the uacp and
// server packages' tests share: the frame builder that encodes a
// ReverseHello the way the tests need it on the wire, the goroutine-stack
// filter the pending-dial tests read their evidence through, and - on
// Linux, whose backlog overflow drops SYNs - the loopback endpoint whose
// dials neither complete nor fail. Two test packages call it, so it
// lives here, at the module root's internal/, importable by both. It
// imports ua and not uacp, so the uacp package's own in-package tests can
// import it without an import cycle, and it frames through the same
// ua.Buffer primitives uacp's own ReverseHello.Encode and Header.Encode
// write with. The helpers keep the self-validation and decline logic they
// were written with: NewSynBlackhole fatals the test when the kernel it
// runs on answers every SYN, because the stimulus the caller scores
// cannot be built there.
package synblackhole

import (
	"encoding/binary"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gopcua/opcua/ua"
)

// ReverseHelloFrame encodes a ReverseHello with a body the server can
// decode: the 8-byte UACP header - "RHE", a final chunk, the message
// size - and the body, two UA Strings encoded the way uacp's own
// ReverseHello.Encode encodes them. The header is written the way
// uacp.Header.Encode writes it, through the same bytes; it is written
// here rather than through uacp.Header so this package does not import
// uacp, which would be an import cycle for the uacp tests.
func ReverseHelloFrame(t *testing.T, serverURI, endpointURL string) []byte {
	t.Helper()
	body := ua.NewBuffer(nil)
	body.WriteString(serverURI)
	body.WriteString(endpointURL)
	require.NoError(t, body.Error())
	frame := make([]byte, 8, 8+body.Len())
	copy(frame, "RHEF")
	binary.LittleEndian.PutUint32(frame[4:], uint32(8+body.Len()))
	return append(frame, body.Bytes()...)
}

// StacksWith returns the blocks of every goroutine whose stack contains
// all the given frames.
func StacksWith(frames ...string) []string {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	var out []string
	for _, g := range strings.Split(string(buf[:n]), "\n\n") {
		in := true
		for _, f := range frames {
			if !strings.Contains(g, f) {
				in = false
				break
			}
		}
		if in {
			out = append(out, g)
		}
	}
	return out
}
