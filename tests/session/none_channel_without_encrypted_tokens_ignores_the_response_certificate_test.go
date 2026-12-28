//go:build conformance

// A CreateSession response whose ServerCertificate is not the certificate
// that secured the channel still connects on a channel whose security
// policy is None and whose identity policy requires no encryption: the
// client ignores the certificate and stands the session up. Two shapes
// score the same behaviour: a response carrying a substituted certificate,
// signed with the substituted certificate's own key - the harsher shape,
// a certificate that is present and different - and one carrying no
// certificate at all, which is the shape open62541 answers CreateSession
// with on exactly such a channel, a None endpoint whose selected identity
// policy is anonymous. A binding check that refuses whenever the channel's
// certificate is known fails both, and with the empty shape it fails
// Connect against an honest open62541 server - refusing there adds no
// security, for attackers add certificates, they do not remove them.
//
// The clause: OPC 10000-4 §5.7.2.2 Table 15, serverCertificate: "For
// SecureChannels that use the ApplicationInstanceCertificate the Client
// shall verify that this Certificate is the same as the one it used to
// create the SecureChannel. ... If the securityPolicyUri is None and none
// of the UserTokenPolicies requires encryption, the Client shall ignore
// the ApplicationInstanceCertificate." The row's endpoint carries one
// anonymous policy whose SecurityPolicyURI is None, on a None channel,
// so none of its UserTokenPolicies requires encryption and the sentence
// after the period governs. What is not at stake is a password: no policy
// requires encryption, so there is none to protect, and the
// ServerSignature check this channel never runs is inert on None anyway.
//
// Neighbouring rows:
// substituted_server_certificate_fails_connect_on_a_none_channel_test.go
// scores the refusal this row's exception must not lift: the same None
// channel, but its one UserTokenPolicy names Basic256Sha256, so a policy
// requires encryption and the certificate is not ignored;
// substituted_server_certificate_fails_connect_on_a_secured_channel_test.go
// scores the same refusal where the channel is secured;
// server_certificate_chain_led_by_the_channels_leaf_connects_test.go
// scores the accepting side the leaf comparison keeps. This row is the
// control those refusals stand against: it pins the boundary Table 15's
// None sentence draws between the None channels that ignore the
// certificate and those that may not.
//
// The row runs against the stock in-tree server - no handler is replaced
// - reached through the substituting proxy the None-channel row owns
// (substituted_server_certificate_fails_connect_on_a_none_channel_test.go):
// a loopback TCP middle that relays every frame and, in the rewriting
// arms, rewrites the CreateSession response in flight. The endpoint's
// UserIdentityTokens is replaced with one anonymous policy naming None,
// because the stock None endpoint lists username policies naming
// Basic128Rsa15 and Basic256Sha256 beside its own anonymous policy
// (server/server.go:413-448). Three arms: the passthrough control, the
// same proxy changing nothing, which has to connect; the substituted
// shape, the response's ServerCertificate replaced with the attacker's
// certificate and its ServerSignature with one the attacker's key makes
// over the client's own certificate and nonce; and the empty shape, the
// ServerCertificate replaced with nothing - open62541's shape. See
// harness.go.
//
// The row asserts that each rewriting arm's proxy rewrote the
// CreateSession response (the stimulus), and scores the session half
// completing - Dial, CreateSession, ActivateSession, the calls Connect
// makes and returns the errors of unchanged (client.go Connect) - and the
// ActivateSession request the server records: the request carries
// an AnonymousIdentityToken naming the row's policy, so the client really
// selected the no-encryption identity. A Bad_SecurityChecksFailed refusal
// is the misbehaviour the exception exists to prevent: Table 15's None
// sentence is a demand to ignore, not a licence to refuse. The row asserts
// nothing about the refusal's wording beyond its status, about the
// certificate the passthrough control carried, or about the channel after
// the session half returns. A rewriting arm that ends with neither the
// completed session half nor the refusal declines: it cannot be scored.
//
// open62541 answers CreateSession with an empty certificate on such
// channels - the row's empty shape is that behaviour, reported by the
// GHSA-75p6-j3mx-j9jw interop review and not run here. node-opcua
// 2.187.19+5d1a2eb skips the certificate check on every SecurityMode None
// channel (packages/node-opcua-client/source/private/verify_server_signature.ts;
// skips SecurityMode None), so it passes this row while failing the
// None-channel substitution row: the pair pins the boundary. UA-.NETStandard
// and Eclipse Milo were not read.
package session

import (
	"context"
	"crypto/rsa"
	"fmt"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uasc"
)

// noneChannelAnonymousPolicyID is the PolicyID of the one anonymous
// policy the row offers on the None endpoint. Its SecurityPolicyURI is
// None, so the identity it selects requires no encryption: the row's
// premise is Table 15's None sentence.
const noneChannelAnonymousPolicyID = "anonymous_none"

func TestNoneChannelWithoutEncryptedTokensIgnoresTheResponseCertificate(t *testing.T) {
	attackerKey, attackerCert, why := mintCert("gopcua-conformance-none-channel-attacker")
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	// The passthrough control: the same proxy, the same server, the same
	// endpoint rewrite, no rewriting. Its session half has to complete,
	// or the rewriting arms' outcome says nothing about the clause.
	passthrough, teardown := runNoneChannelAnonymousArm(false, nil, nil)
	t.Cleanup(teardown)
	if passthrough.setupWhy != "" {
		if passthrough.fromGopcua {
			t.Errorf("gopcua's own behaviour made this run unscoreable: %s", passthrough.setupWhy)
		} else {
			t.Fatalf("could not set the test up: %s", passthrough.setupWhy)
		}
		return
	}
	if passthrough.rewrote {
		t.Fatalf("could not set the test up: the passthrough control's proxy rewrote a CreateSession response")
	}

	switch {
	case isBindingRefusal(passthrough.connectErr):
		t.Errorf("the client refused a CreateSession response the proxy handed over untouched, whose ServerCertificate is the certificate that secured the channel - the binding check must not refuse the genuine one")
		return
	case passthrough.connectErr != nil || passthrough.activate == nil:
		t.Fatalf("could not set the test up: the passthrough control's session half returned %v and no ActivateSession request arrived within %v", passthrough.connectErr, afterConnectBound)
	}
	switch tok, why, unscoreable := anonymousToken(passthrough.activate); {
	case why != "":
		if unscoreable {
			t.Errorf("gopcua's own behaviour made this run unscoreable: the passthrough control's ActivateSession request %s", why)
		} else {
			t.Errorf("the passthrough control's ActivateSession request %s", why)
		}
		return
	case tok.PolicyID != noneChannelAnonymousPolicyID:
		t.Errorf("the passthrough control connected, but its ActivateSession request named the policy %q, not the row's %q", tok.PolicyID, noneChannelAnonymousPolicyID)
		return
	}
	t.Logf("the passthrough control completed its session half with the anonymous identity")

	// The substituted shape: the harsher test, a certificate that is
	// present and different, self-consistently signed with its own key.
	substituted, teardown := runNoneChannelAnonymousArm(true, attackerCert, attackerKey)
	t.Cleanup(teardown)
	if substituted.setupWhy != "" {
		if substituted.fromGopcua {
			t.Errorf("gopcua's own behaviour made this run unscoreable: %s", substituted.setupWhy)
		} else {
			t.Fatalf("could not set the test up: %s", substituted.setupWhy)
		}
		return
	}
	if !substituted.rewrote {
		t.Fatalf("could not set the test up: the proxy rewrote no CreateSession response, so the client never saw a substituted certificate")
	}
	scoreNoneChannelAnonymousArm(t, substituted, "whose ServerCertificate the proxy substituted")

	// The empty shape: open62541's, a response that carries no certificate
	// at all, where the refusal would break the honest server.
	empty, teardown := runNoneChannelAnonymousArm(true, nil, attackerKey)
	t.Cleanup(teardown)
	if empty.setupWhy != "" {
		if empty.fromGopcua {
			t.Errorf("gopcua's own behaviour made this run unscoreable: %s", empty.setupWhy)
		} else {
			t.Fatalf("could not set the test up: %s", empty.setupWhy)
		}
		return
	}
	if !empty.rewrote {
		t.Fatalf("could not set the test up: the proxy rewrote no CreateSession response, so the client never saw an emptied certificate")
	}
	scoreNoneChannelAnonymousArm(t, empty, "whose ServerCertificate the proxy emptied")
}

// scoreNoneChannelAnonymousArm scores one rewriting arm: the stimulus was
// served (the caller checked), so a Bad_SecurityChecksFailed refusal is
// the misbehaviour the exception exists to prevent, the session half
// completing with the recorded anonymous ActivateSession request is the
// behaviour Table 15 demands, and anything else declines. shape names the
// certificate the proxy answered with, for the failure and the decline.
func scoreNoneChannelAnonymousArm(t *testing.T, arm noneChannelAnonymousRun, shape string) {
	t.Helper()
	switch {
	case isBindingRefusal(arm.connectErr):
		t.Errorf("the client refused a CreateSession response %s on a None channel whose one UserTokenPolicy requires no encryption - OPC 10000-4 §5.7.2.2 Table 15: \"If the securityPolicyUri is None and none of the UserTokenPolicies requires encryption, the Client shall ignore the ApplicationInstanceCertificate.\" (session half: %v)", shape, arm.connectErr)
	case arm.connectErr != nil:
		t.Fatalf("could not set the test up: the arm %s left a session half that returned %v - neither the session Table 15 demands nor a Bad_SecurityChecksFailed refusal to score", shape, arm.connectErr)
	case arm.activate == nil:
		t.Fatalf("could not set the test up: the arm %s completed its session half but no ActivateSession request arrived within %v", shape, afterConnectBound)
	default:
		tok, why, unscoreable := anonymousToken(arm.activate)
		switch {
		case why != "":
			if unscoreable {
				t.Errorf("gopcua's own behaviour made this run unscoreable: the arm %s sent an ActivateSession request that %s", shape, why)
			} else {
				t.Errorf("the arm %s sent an ActivateSession request that %s", shape, why)
			}
		case tok.PolicyID != noneChannelAnonymousPolicyID:
			t.Errorf("the arm %s connected, but its ActivateSession request named the policy %q, not the row's %q", shape, tok.PolicyID, noneChannelAnonymousPolicyID)
		default:
			t.Logf("the arm %s completed its session half with the anonymous identity: the certificate was ignored per Table 15", shape)
		}
	}
}

// noneChannelAnonymousRun is what one run against the None-channel proxy
// left to score: the session-half error (nil when Dial, CreateSession and
// ActivateSession all completed), the
// ActivateSession request the server recorded (nil when none arrived
// within afterConnectBound of the session half returning), and whether the proxy
// rewrote a CreateSession response. setupWhy is "" or the reason a stage
// failed, and fromGopcua reports whether gopcua caused it.
type noneChannelAnonymousRun struct {
	connectErr error
	activate   *ua.ActivateSessionRequest
	rewrote    bool
	setupWhy   string
	fromGopcua bool
}

// runNoneChannelAnonymousArm starts a stock session server, fetches its
// None endpoint and replaces its UserIdentityTokens with one anonymous
// policy naming None (the stock None endpoint lists username policies
// requiring encryption beside its own, and the row's premise is that none
// of the endpoint's UserTokenPolicies does), stands the None-channel
// row's substituting proxy - rewriting the CreateSession response in
// flight to responseCert, signed by signKey, when rewrite is set;
// responseCert nil empties the certificate, open62541's shape - between
// the client and that server, and drives an anonymous client's session
// half through the proxy. It returns the run to score; the caller owns the
// teardown, which is non-nil even when a stage failed.
func runNoneChannelAnonymousArm(rewrite bool, responseCert []byte, signKey *rsa.PrivateKey) (run noneChannelAnonymousRun, teardown func()) {
	s, sTeardown, why := startSessionServer()
	teardown = sTeardown
	if why != "" {
		run.setupWhy = why
		return run, teardown
	}

	ep, why, fromGopcua := s.endpoint(ua.SecurityPolicyURINone, ua.MessageSecurityModeNone)
	if why != "" {
		run.setupWhy, run.fromGopcua = why, fromGopcua
		return run, teardown
	}
	ep = withUsernameTokens(ep, &ua.UserTokenPolicy{
		PolicyID:          noneChannelAnonymousPolicyID,
		TokenType:         ua.UserTokenTypeAnonymous,
		SecurityPolicyURI: ua.SecurityPolicyURINone,
	})

	proxy, pTeardown, why := startSubstitutingProxy(s.url, signKey, responseCert, rewrite)
	if why != "" {
		run.setupWhy = why
		return run, teardown
	}
	teardown = func() {
		pTeardown()
		sTeardown()
	}

	waitConnect, why, fromGopcua := launchAnonymousSessionClient(proxy.url(), ep)
	if why != "" {
		run.setupWhy, run.fromGopcua = why, fromGopcua
		return run, teardown
	}
	var returned bool
	run.connectErr, returned = waitConnect()
	if !returned {
		run.setupWhy = fmt.Sprintf("the session half did not return within %v", connectBound)
		return run, teardown
	}
	run.rewrote = proxy.rewroteResponse()

	// No ActivateSession request within the bound would leave the arm
	// unscoreable, so the reason awaitActivateSession returns is not a
	// decline here.
	run.activate, _ = s.awaitActivateSession(afterConnectBound)
	return run, teardown
}

// launchAnonymousSessionClient builds a client with SecurityFromEndpoint(ep)
// for the Anonymous token and drives its session half - Dial, then the
// client's own CreateSession and ActivateSession, never Connect - against
// url in the background, under a context bounded by connectBound. The
// session half is the flow the clause governs: Table 15's decision is the
// client's own, on the CreateSession response, and the ActivateSession
// request that acceptance produces is the presence the row scores, so
// nothing the row asserts depends on the namespace bookkeeping Connect
// does after the session half (Connect runs these same two calls and
// returns their errors unchanged, client.go Connect). It stays off
// Connect's post-activation UpdateNamespaces browse for the same reason
// launchHostileSessionClient does (harness.go): the fixture's replacement
// ActivateSession handler answers Good without the broker's own
// activation bookkeeping, so with the dispatcher's session gate live
// (server/service_handlers.go) the browse would be faulted with
// Bad_SessionNotActivated - a gate answer the row asserts nothing about,
// on a request the clause says nothing about either. waitConnect blocks
// until the session half returns and reports its error, or reports that
// it is still running connectBound after the call; a row calls it before
// tearing the server down. why is "" or the reason the client or its
// session config could not be built, and fromGopcua reports whether
// opcua.NewClient, not the fixture, failed.
func launchAnonymousSessionClient(url string, ep *ua.EndpointDescription) (waitConnect func() (error, bool), why string, fromGopcua bool) {
	key, cert, why := mintCert("gopcua-conformance-session-client")
	if why != "" {
		return func() (error, bool) { return nil, true }, why, false
	}

	cfg, why := anonymousSessionConfig(ep)
	if why != "" {
		return func() (error, bool) { return nil, true }, why, false
	}

	client, err := opcua.NewClient(url,
		opcua.PrivateKey(key),
		opcua.Certificate(cert),
		opcua.SecurityFromEndpoint(ep, ua.UserTokenTypeAnonymous),
		opcua.AutoReconnect(false),
	)
	if err != nil {
		return func() (error, bool) { return nil, true }, fmt.Sprintf("build the client: %v", err), true
	}

	ctx, cancel := context.WithTimeout(context.Background(), connectBound)
	connectErr := make(chan error, 1)
	go func() {
		connectErr <- func() error {
			if err := client.Dial(ctx); err != nil {
				return err
			}
			s, err := client.CreateSession(ctx, cfg)
			if err != nil {
				return err
			}
			return client.ActivateSession(ctx, s)
		}()
		_ = client.Close(context.Background())
		cancel()
	}()
	return func() (error, bool) {
		select {
		case err := <-connectErr:
			return err, true
		case <-time.After(connectBound):
			return nil, false
		}
	}, "", false
}

// anonymousSessionConfig returns the SessionConfig an Anonymous client
// drives CreateSession and ActivateSession with: the same one
// SecurityFromEndpoint builds inside the client (config.go), assembled
// here piece for piece - the endpoint's anonymous token policy, and the
// ClientDescription a CreateSessionRequest cannot travel without (the
// codec writes a nil one as no bytes at all, where the server decodes the
// struct in full, so a request without it closes the connection). It
// mirrors usernameSessionConfig (harness.go).
func anonymousSessionConfig(ep *ua.EndpointDescription) (*uasc.SessionConfig, string) {
	var token *ua.UserTokenPolicy
	for _, t := range ep.UserIdentityTokens {
		if t.TokenType == ua.UserTokenTypeAnonymous {
			token = t
			break
		}
	}
	if token == nil {
		return nil, "the endpoint advertises no anonymous token policy"
	}
	authPolicy := token.SecurityPolicyURI
	if authPolicy == "" {
		authPolicy = ep.SecurityPolicyURI
	}
	cfg := opcua.DefaultSessionConfig()
	cfg.UserIdentityToken = &ua.AnonymousIdentityToken{PolicyID: token.PolicyID}
	cfg.AuthPolicyURI = authPolicy
	return cfg, ""
}

// anonymousToken returns the request's AnonymousIdentityToken, or the
// reason there is none. unscoreable reports that the token could not be
// read at all; otherwise the token decoded as another type, which is a
// plain failure. It mirrors usernameToken (harness.go).
func anonymousToken(req *ua.ActivateSessionRequest) (tok *ua.AnonymousIdentityToken, why string, unscoreable bool) {
	if req.UserIdentityToken == nil {
		return nil, "the ActivateSession request carries no UserIdentityToken at all", true
	}
	tok, ok := req.UserIdentityToken.Value.(*ua.AnonymousIdentityToken)
	if ok {
		return tok, "", false
	}
	if req.UserIdentityToken.Value == nil {
		return nil, "the server's decoder left the UserIdentityToken untyped", true
	}
	return nil, fmt.Sprintf("carried a %T, not the AnonymousIdentityToken the client was configured to send",
		req.UserIdentityToken.Value), false
}
