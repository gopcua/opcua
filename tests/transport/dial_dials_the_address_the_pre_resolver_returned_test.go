//go:build conformance

// A host the caller's pre-resolver translates is dialed at the address
// it returns: the endpoint names a host the default resolver cannot
// resolve, the caller configures a pre-resolver that translates it to
// the peer's address, and Dial opens the connection there - a HEL arrives
// at the peer.
//
// The clause is OPC 10000-6 §7.1.3, "If the EndpointUrl specifies a
// domain name then the initiator requires access to a domain name
// resolution service" - it presumes a resolution service and says
// nothing about which service resolves the name, so no OPC UA clause
// binds this behaviour and no conformance unit covers it. What the row
// scores is the PreResolver hook's own contract: "LookupIPAddr returns
// the addresses to dial, in order" (uacp/conn.go:82). gopcua passes it
// since #857: Dialer.Dial asks the pre-resolver for the endpoint's host
// (uacp/conn.go:160) and dials the addresses it returns, in order
// (uacp/conn.go:168-174).
//
// Neighbouring rows: dial_fails_when_the_pre_resolver_fails_test.go
// scores the same hook's error arm - what Dial does when the
// pre-resolver fails the lookup - where this row scores its resolving
// arm; the two share the dialPreResolved helper and nothing else.
// dial_reaches_a_host_name_on_its_next_address_test.go scores the same
// question - which address of a name Dial reaches a peer on - on the
// default resolver's path, where this row scores the caller-configured
// path over it. The two handshake rows score what Dial does after the
// peer has the connection; this row scores where the connection opens.
//
// The row runs against the silent peer from harness.go on 127.0.0.1,
// driven through uacp.Dialer.Dial on its own goroutine by the shared
// dialPreResolved helper, with a translating pre-resolver the row owns
// that answers only for the row's host. See harness.go.
//
// The row asserts that a HEL arrives at the peer within unblock of the
// dial. It deliberately asserts nothing about the EndpointURL the HEL
// carries and nothing about what Dial returns: the silent peer never
// acknowledges, so a library that dials the right address still blocks
// in Handshake after its HEL, and only the HEL's arrival is the score.
// It also does not score that the default resolver went unconsulted:
// the row cannot see whether the library also asked it, only where the
// connection opened.
//
// The row declines, and does not score, when the environment takes the
// behaviour out of reach: when the default resolver resolves the row's
// host, or when looking the host up fails with anything but a
// no-such-host answer. A failed listen is a decline, as in every row
// here.
//
// The arms, in words: a HEL seen at the peer at any point before the
// verdict is the fixed arm, whatever Dial returned; before scoring any
// arm other than the fixed one, the row re-checks the peer's HEL signal
// without blocking, so a HEL that raced a Dial error is still the
// fixed arm; any Dial return with no HEL arrived is an ordinary
// failure; when no HEL arrives within unblock and Dial has not
// returned, that is an ordinary failure too, with the message saying
// still blocked when the peer read no header, and saying what the peer
// did read when a connection reached the listener but did not send a
// HEL.
//
// No reference stack has been read for this behaviour.
package transport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"
)

const preResolvedHost = "preresolver-row-host"

// translatingPreResolver answers for one host with one address, and
// fails any other host it is asked for, so the library cannot hand it
// the endpoint URL, the host with its port, or another name and still
// pass the row.
type translatingPreResolver struct {
	host string
	ip   string
}

func (m *translatingPreResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	if host != m.host {
		return nil, fmt.Errorf("asked for %q, not %q", host, m.host)
	}
	return []net.IPAddr{{IP: net.ParseIP(m.ip)}}, nil
}

func TestDialDialsTheAddressThePreResolverReturned(t *testing.T) {
	var resolver net.Resolver
	_, err := resolver.LookupIPAddr(context.Background(), preResolvedHost)
	if err == nil {
		t.Fatalf("could not set the test up: the default resolver resolves %q, so a HEL at the peer would not be evidence about the pre-resolver", preResolvedHost)
	}
	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) || !dnsErr.IsNotFound {
		t.Fatalf("could not set the test up: looking %q up failed with %v, not a no-such-host answer", preResolvedHost, err)
	}

	peer, teardown, why := startSilentPeer("127.0.0.1")
	t.Cleanup(teardown)
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	peerHost, _, _ := net.SplitHostPort(peer.addr())
	pr := &translatingPreResolver{host: preResolvedHost, ip: peerHost}

	ctx, cancel := context.WithTimeout(context.Background(), 2*unblock)
	defer cancel()

	out := dialPreResolved(ctx, "opc.tcp://"+preResolvedHost+":"+peer.port(), pr)

	var o dialOutcome
	returned := false
	hello := false
	select {
	case <-peer.hello:
		hello = true
	case o = <-out:
		returned = true
	case <-time.After(unblock):
		select {
		case o = <-out:
			returned = true
		default:
		}
	}
	select {
	case <-peer.hello:
		hello = true
	default:
	}
	if peer.readHeader() == "HELF" {
		hello = true
	}

	switch {
	case hello:
		t.Logf("a HEL arrived at the listener on %s", peer.addr())
	case !returned:
		if hdr := peer.readHeader(); hdr != "" {
			t.Errorf("a connection reached the listener on %s but its first message header was %q, not HELF", peer.addr(), hdr)
		} else {
			t.Errorf("no HEL arrived at the listener on %s and Dial was still blocked %v after the dial", peer.addr(), unblock)
		}
	case o.err != nil:
		t.Errorf("Dial returned %v and no HEL arrived at the listener on %s", o.err, peer.addr())
	default:
		t.Errorf("Dial returned a nil error and no HEL arrived at the listener on %s - the silent peer never acknowledges, so such a return cannot come from a dial that reached it", peer.addr())
	}
}
