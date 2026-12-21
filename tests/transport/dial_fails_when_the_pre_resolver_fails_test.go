//go:build conformance

// A pre-resolver that fails the lookup fails the dial, and no default
// resolver rescues it: the endpoint names a host the default resolver
// can resolve - so a fallback would connect - the caller configures a
// pre-resolver that fails the lookup, and no connection opens
// anywhere: Dial returns an error, and a peer listening on every local
// address at that port sees nothing.
//
// The clause is OPC 10000-6 §7.1.3 - it presumes a resolution service
// and says nothing about what a client does when the service fails, so
// no OPC UA clause binds this behaviour and no conformance unit covers
// it. What the row scores is the PreResolver hook's error arm: "An error
// fails the dial, and DNS is not tried." (uacp/conn.go:83-84). That the
// failure is terminal is the hook's point: the caller configured a
// resolver of its own, and a silent fallback would open a connection to
// an address the caller's resolver never chose. gopcua passes it since
// #857: Dialer.Dial returns the pre-resolver's error without dialling
// (uacp/conn.go:161-163).
//
// Neighbouring rows: dial_dials_the_address_the_pre_resolver_returned_test.go
// scores the same hook's resolving arm; this row scores its error arm;
// the two share the dialPreResolved helper and nothing else.
// dial_reaches_a_host_name_on_its_next_address_test.go scores the
// default resolver's path - the path a fallback would take here - and
// is this row's wrong arm in reverse: a connection the peer does see.
//
// The row runs against the silent peer from harness.go on the
// wildcard listen - every local address, one free port - so a
// fallback dial reaches the peer whichever address the default
// resolver picks first. See harness.go.
//
// The row asserts that Dial returns an error within unblock and that
// the peer saw no connection. It deliberately asserts nothing about
// the error's wording, and nothing about how the library reached the
// pre-resolver, only that nothing opens after it fails. A connection
// the peer did accept is the wrong arm whatever Dial returned next:
// it proves the library dialled somewhere after the pre-resolver
// failed, which is the fallback the hook forbids.
//
// The row declines when the environment takes the wrong arm out of
// reach: when the default resolver cannot resolve localhost, or when
// the wildcard listen fails. A failed listen is a decline, as in
// every row here.
//
// The arms, in words: a connection the peer accepted - or a header it
// read - is the wrong arm, an ordinary failure, whether Dial returned
// or not; any Dial return with no connection anywhere is scored by its
// error: an error is the fixed arm, and a nil error is an ordinary
// failure. When Dial has not returned within unblock and no connection
// was opened, that is an ordinary failure too.
//
// No reference stack has been read for this behaviour.
package transport

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

type failingPreResolver struct{}

func (failingPreResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return nil, errors.New("the row's pre-resolver failed the lookup on purpose")
}

func TestDialFailsWhenThePreResolverFails(t *testing.T) {
	var resolver net.Resolver
	addrs, err := resolver.LookupIPAddr(context.Background(), "localhost")
	if err != nil {
		t.Fatalf("could not set the test up: resolving localhost: %v", err)
	}
	if len(addrs) == 0 {
		t.Fatalf("could not set the test up: localhost resolved to no address, so a fallback dial could not reach the peer and the wrong arm cannot be constructed")
	}

	peer, teardown, why := startSilentPeer("")
	t.Cleanup(teardown)
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*unblock)
	defer cancel()

	out := dialPreResolved(ctx, "opc.tcp://localhost:"+peer.port(), failingPreResolver{})

	var o dialOutcome
	returned := false
	select {
	case o = <-out:
		returned = true
	case <-time.After(unblock):
		select {
		case o = <-out:
			returned = true
		default:
		}
	}
	var connected bool
	select {
	case <-peer.accepted:
		connected = true
	default:
	}
	if peer.readHeader() != "" {
		connected = true
	}

	switch {
	case connected:
		t.Errorf("a connection reached the listener on %s after the pre-resolver failed the lookup, so the dial was rescued by a path the pre-resolver was configured to replace", peer.addr())
	case !returned:
		t.Errorf("Dial was still blocked %v after the pre-resolver failed, with no connection anywhere", unblock)
	case o.err == nil:
		t.Errorf("Dial returned a nil error with no connection anywhere - the pre-resolver failed the lookup, so there is nothing such a return could come from")
	default:
		t.Logf("Dial returned %v and no connection was opened", o.err)
	}
}
