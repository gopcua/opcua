//go:build conformance

// Discovery answers without a session and ignores the
// AuthenticationToken when one is provided: the gate that guards every
// session service leaves the discovery services alone, token or no
// token.
//
// The clause: OPC 10000-4 §5.5.2.2 Table 3, the FindServers
// parameters:
//
//	"The authenticationToken is always null. The authenticationToken
//	 shall be ignored if it is provided."
//
// A session gate that faulted a discovery request for its token would
// break both halves of that rule: the null token of an honest
// sessionless client, and a token some client sent anyway, which the
// server is told to ignore. The GetEndpoints arms carry the citation of
// their own: OPC 10000-4 §5.5.4.2 Table 5, whose requestHeader rule is
// word-for-word Table 3's. No conformance unit covers this.
//
// Neighbouring rows:
// read_with_an_unknown_token_answers_bad_session_id_invalid_test.go
// scores the other side of the gate's line: the session services that
// must fault the same token this row's discovery requests carry;
// create_session_and_activate_session_stay_reachable_without_a_session_
// test.go holds the other exemption, the session services the gate must
// not fault.
//
// The row runs against the in-tree gopcua server of the shared fixture
// in harness.go, over the row's own sessionless client brought up by
// dialSessionless - a client that has opened the channel and created no
// session, which is what discovery is for. The null-token requests go
// through the client's own GetEndpoints and FindServers, which send the
// null token a sessionless client's Client.Send injects; the
// provided-token requests pick the header's AuthenticationToken through
// serviceAnswer, because no client method lets the caller choose it.
// See harness.go.
//
// The row asserts that GetEndpoints and FindServers answer Good with a
// null token and with the unknown token the session-gated rows fault:
// discovery is reachable without a session, and the token it carries
// does not change the answer. It deliberately does not assert the
// content of the answers beyond the endpoints and servers being
// non-empty: the row scores the gate's exemption, not what the
// discovery handlers return. gopcua passes it, measured by this row,
// which is why the row carries no knownBug constant - the row is the
// guard that a fix for the gated rows does not buy the gate too broad a
// reach.
//
// No reference stack has been read for this behaviour; what one would
// mean here - another server answering discovery with a token it was
// told to ignore - is in README.md.

package server

import (
	"context"
	"fmt"
	"testing"

	"github.com/gopcua/opcua/ua"
)

func TestDiscoveryIgnoresTheAuthenticationToken(t *testing.T) {
	h, teardown, why := startServerAndClient()
	defer teardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	c, cTeardown, why := dialSessionless(h.endpoint)
	defer cTeardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	ctx, cancel := context.WithTimeout(context.Background(), respond)
	defer cancel()

	// The null-token half: the client's own methods, which send the null
	// token a sessionless client's Client.Send injects.
	eps, err := c.GetEndpoints(ctx)
	var problems []string
	if err != nil {
		problems = append(problems, fmt.Sprintf("GetEndpoints with a null token did not "+
			"answer Good: %v", err))
	} else if len(eps.Endpoints) == 0 {
		problems = append(problems, "GetEndpoints with a null token answered Good but "+
			"carried no endpoints")
	}

	servers, err := c.FindServers(ctx)
	if err != nil {
		problems = append(problems, fmt.Sprintf("FindServers with a null token did not "+
			"answer Good: %v", err))
	} else if len(servers.Servers) == 0 {
		problems = append(problems, "FindServers with a null token answered Good but "+
			"carried no servers")
	}

	// The provided-token half: the same requests with a token the server
	// was told to ignore.
	status, _, awhy := serviceAnswer(c, &ua.GetEndpointsRequest{EndpointURL: h.endpoint}, unknownToken)
	if awhy != "" {
		problems = append(problems, fmt.Sprintf("GetEndpoints with the token the server "+
			"was told to ignore got no answer the client could see: %s", awhy))
	} else if status != ua.StatusOK {
		problems = append(problems, fmt.Sprintf("GetEndpoints with the token the server "+
			"was told to ignore was answered with %v, not Good", status))
	}

	status, _, awhy = serviceAnswer(c, &ua.FindServersRequest{EndpointURL: h.endpoint}, unknownToken)
	if awhy != "" {
		problems = append(problems, fmt.Sprintf("FindServers with the token the server "+
			"was told to ignore got no answer the client could see: %s", awhy))
	} else if status != ua.StatusOK {
		problems = append(problems, fmt.Sprintf("FindServers with the token the server "+
			"was told to ignore was answered with %v, not Good", status))
	}

	var detail string
	for _, p := range problems {
		detail += "\n    " + p
	}
	switch {
	case len(problems) > 0:
		t.Errorf("OPC 10000-4 §5.5.2.2 says discovery's authenticationToken is always "+
			"null and shall be ignored if it is provided, so a sessionless client's "+
			"discovery works and a provided token changes nothing:%s", detail)
	default:
		t.Log("GetEndpoints and FindServers answered Good with the null token and with " +
			"the token the server was told to ignore")
	}
}
