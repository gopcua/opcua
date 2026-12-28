//go:build conformance

// A CreateSession response whose ServerCertificate carries a certificate
// chain led by the very leaf that secured the channel still connects: the
// binding check compares the leaf that signs, not the bytes of the whole
// field, so a server that answers with its chain where the endpoint
// listed only its leaf - or the reverse - is the same server.
//
// The clause: OPC 10000-4 §5.7.2.2 Table 15, serverCertificate: "For
// SecureChannels that use the ApplicationInstanceCertificate the Client
// shall verify that this Certificate is the same as the one it used to
// create the SecureChannel." The one that created the channel is the leaf
// that signed it, and the field may carry the chain behind that leaf:
// the OpenSecureChannel check this fix reuses compares through
// uapolicy.ParseCertificate, which reads the first - the leaf - of a
// concatenated DER chain (uapolicy/cert_utils.go:39-54), and its
// sameCertificate says so: "A field may carry a chain, leaf first"
// (uasc/secure_channel.go:909-924). No conformance unit covers this: the
// Part 7 UserName Password units score the token the client sends, not
// the certificate it binds the session to.
//
// Neighbouring rows:
// substituted_server_certificate_fails_connect_on_a_secured_channel_test.go
// scores the refusing direction of the same clause - a field whose leaf is
// another certificate - where this row scores the accepting one;
// substituted_server_certificate_fails_connect_on_a_none_channel_test.go
// the same refusal on a channel no signature check covers.
//
// The row runs against a session server whose CreateSession handler the
// harness's pre-Start hook replaces: it answers with the server's own
// certificate followed by an unrelated self-signed one - a chain, leaf
// first - signed with the server's own key, so the signature verifies
// against the chain's leaf. See harness.go.
//
// The row asserts that the handler served the chain, that Connect
// completes, and that the recorded UserNameIdentityToken's Password
// decrypts with the server's key - the leaf's - as rowPass, so the chain
// must not have broken the token encryption either (uapolicy.PublicKey
// reads the leaf as well). It asserts nothing about the chain's order
// tolerance - a chain led by the unrelated certificate is the refusing
// direction, which is the neighbouring row's leaf - about the nonce, or
// about the certificate's trust.
//
// gopcua passes this row today only because nothing compares the response's
// certificate at all: the two substituted-certificate rows log their
// known bugs green beside it. The row is the tripwire for the fix: a
// comparison of the field's bytes instead of its leaf turns it red, which
// is why it carries no knownBug constant.
// The leaf-first chain semantics were verified against
// uapolicy.ParseCertificate itself: a chain of the server's certificate
// followed by an unrelated one parses to the server's leaf, which
// x509.Certificate.Equal reports as the channel's certificate.
//
// node-opcua commit 5d1a2eb (merged 2026-11-30, PR #1920) compares leaves
// explicitly for the same reason - "the server may send its chain in one
// place and its leaf in the other"
// (packages/node-opcua-client/source/private/verify_server_signature.ts)
// - read from source and not run. UA-.NETStandard, open62541 and Eclipse
// Milo were not read.
package session

import (
	"bytes"
	"crypto/rsa"
	"testing"
)

func TestServerCertificateChainLedByTheChannelsLeafConnects(t *testing.T) {
	// The certificate behind the leaf: unrelated to the server, self-signed,
	// second in the chain, so it takes no part in signing or encrypting.
	_, chainTail, why := mintCert("gopcua-conformance-unrelated-chain-tail")
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	arm, teardown := runHostileCreateSessionArm(
		func(s *sessionServer) []byte {
			return append(append([]byte{}, s.cert...), chainTail...)
		},
		func(s *sessionServer) *rsa.PrivateKey { return s.key },
		false)
	t.Cleanup(teardown)
	if arm.setupWhy != "" {
		if arm.fromGopcua {
			t.Errorf("gopcua's own behaviour made this run unscoreable: %s", arm.setupWhy)
		} else {
			t.Fatalf("could not set the test up: %s", arm.setupWhy)
		}
		return
	}

	// The stimulus: the response the client saw was the chain, leaf first.
	want := append(append([]byte{}, arm.server.cert...), chainTail...)
	if !bytes.Equal(arm.served, want) {
		t.Fatalf("could not set the test up: the handler answered with another certificate than the chain led by the server's own")
	}

	switch {
	case isBindingRefusal(arm.connectErr):
		t.Errorf("Connect refused a CreateSession response whose ServerCertificate is a chain led by the very certificate that secured the channel - the binding check must compare the leaf the chain is led by (uapolicy.ParseCertificate), not the bytes of the whole field")
	case arm.connectErr != nil:
		t.Fatalf("could not set the test up: Connect failed with %v, which is neither the session a genuine chain earns nor the Bad_SecurityChecksFailed a substituted certificate draws", arm.connectErr)
	case arm.activate == nil:
		t.Fatalf("could not set the test up: Connect completed but no ActivateSession request arrived within %v", afterConnectBound)
	default:
		tok, why, unscoreable := usernameToken(arm.activate)
		if why != "" {
			if unscoreable {
				t.Errorf("gopcua's own behaviour made this run unscoreable: %s", why)
			} else {
				t.Errorf("%s", why)
			}
			return
		}
		if pw, why := decryptUserNamePassword(arm.server.key, tok); why != "" || pw != rowPass {
			t.Errorf("gopcua's own behaviour made this run unscoreable: the session came up on the chain but the recorded Password %s",
				passwordDecryptsUnder(tok, namedKey{arm.server.key, "the chain's leaf key"}))
			return
		}
		t.Logf("Connect completed on the chain led by the channel's leaf and the Password decrypted with the leaf's key")
	}
}
