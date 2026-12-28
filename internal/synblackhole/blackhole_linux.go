//go:build linux

package synblackhole

import (
	"net"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// SynBlackhole is a loopback TCP endpoint whose SYNs go unanswered: a
// listener with a backlog of one, filled with connections the test holds
// open, so the kernel drops further SYNs instead of answering or
// refusing them. A dial to it waits in the kernel's SYN retry instead of
// completing or failing, which models a ServerURI that neither accepts
// nor refuses the reverse dial.
type SynBlackhole struct {
	fd      int
	fillers []net.Conn
}

// NewSynBlackhole builds the blackhole on a loopback port and registers
// its teardown on t. It fatals t when the kernel it runs on answers or
// refuses the dials instead of dropping the SYNs: the stimulus the
// caller scores cannot be built there.
func NewSynBlackhole(t *testing.T) *SynBlackhole {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	require.NoError(t, err, "could not set the test up: opening the blackhole socket")
	_ = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
	require.NoError(t, syscall.Bind(fd, &syscall.SockaddrInet4{Port: 0, Addr: [4]byte{127, 0, 0, 1}}))
	require.NoError(t, syscall.Listen(fd, 1))
	b := &SynBlackhole{fd: fd}
	t.Cleanup(b.close)

	// fill the backlog until a dial stops completing; the fillers stay open,
	// or their slots free and the endpoint answers again
	for i := 0; i < 32; i++ {
		c, err := net.DialTimeout("tcp", b.Addr(), 250*time.Millisecond)
		if err != nil {
			break
		}
		b.fillers = append(b.fillers, c)
	}
	require.Less(t, len(b.fillers), 32,
		"could not set the test up: %d dials in a row all connected to %s, so this kernel answers every SYN and the test cannot build a non-accepting ServerURI", len(b.fillers), b.Addr())

	// control: a further dial must hang - not connect, not be refused
	probeStart := time.Now()
	probe, err := net.DialTimeout("tcp", b.Addr(), 400*time.Millisecond)
	if err == nil {
		probe.Close()
		t.Fatalf("could not set the test up: a dial to the blackhole %s completed after %d fillers", b.Addr(), len(b.fillers))
	}
	var probeErr net.Error
	require.ErrorAs(t, err, &probeErr)
	require.True(t, probeErr.Timeout(),
		"could not set the test up: a dial to the blackhole %s failed in %s instead of hanging (%v), so this kernel does not drop the SYNs the test needs dropped", b.Addr(), time.Since(probeStart), err)
	t.Logf("syn blackhole %s: dials hang after %d fillers (probe timed out after %s)", b.Addr(), len(b.fillers), time.Since(probeStart))
	return b
}

// Addr is the loopback address the blackhole listens on.
func (b *SynBlackhole) Addr() string {
	lsa, err := syscall.Getsockname(b.fd)
	if err != nil {
		return "unknown"
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(lsa.(*syscall.SockaddrInet4).Port))
}

func (b *SynBlackhole) close() {
	for _, c := range b.fillers {
		_ = c.Close()
	}
	if b.fd >= 0 {
		_ = syscall.Close(b.fd)
		b.fd = -1
	}
}
