//go:build conformance

// A CreateSession response whose ServerCertificate is a different
// certificate than the one that secured the channel fails the Connect on
// a Basic256Sha256 SignAndEncrypt channel, and the client sends no
// ActivateSession request - even though the response's ServerSignature
// verifies, because the hostile server signed it with the very key of the
// certificate it substituted.
//
// The clauses: OPC 10000-4 §5.5.1: "A Client shall verify that: ...
// 2. The Server Certificate returned in CreateSession response is the
// same as the Certificate used to create the SecureChannel. ...
// If the Client detects that one of the above requirements is not
// fulfilled, then the Client shall close the SecureChannel and report an
// error." And OPC 10000-4 §5.7.2.2 Table 15, serverCertificate: "A Server
// shall prove possession by using the private key to sign the Nonce
// provided by the Client in the request. For SecureChannels that use the
// ApplicationInstanceCertificate the Client shall verify that this
// Certificate is the same as the one it used to create the SecureChannel."
// No conformance unit covers this: the Part 7 UserName Password units
// score the token the client sends, not the certificate it binds the
// session to.
//
// Neighbouring rows:
// substituted_server_certificate_fails_connect_on_a_none_channel_test.go
// scores the same clause where no signature exists to check and the
// substitution rides an on-path middle;
// unverified_server_signature_fails_connect_test.go scores the
// ServerSignature check whose stimulus is a signature that does not
// verify, where this row's verifies;
// server_certificate_chain_led_by_the_channels_leaf_connects_test.go
// scores the chain the same binding check must still accept. The
// ApplicationUri and endpoint-list items of §5.5.1's list have no rows.
//
// The row runs against three servers, each with its CreateSession handler
// replaced through the harness's pre-Start hook: one answers with the
// server's own certificate, signed with the server's own key (the
// genuine-certificate control); one answers with the attacker's certificate
// and a ServerSignature no SecurityPolicy produces (the garbage-signature
// control, the refusal the signature check alone already earns); one
// answers with the attacker's certificate, signed with the attacker's own
// key (the scored arm). See harness.go.
//
// The row asserts that each handler served the certificate the arm asked
// for, that the genuine-certificate control connects with the Password
// decrypting with the server's key only - so a fix that refuses everything
// fails it - that the garbage-signature control's Connect fails with no
// ActivateSession request, and, for the scored arm, that no ActivateSession
// request is sent and the refusal is the Bad_SecurityChecksFailed of
// §5.5.1's "report an error". The row asserts nothing about which check
// refused the garbage signature - the signature check runs before the
// binding check at HEAD (client.go:921-926), and a fix may order them as it
// pleases - about the refusal's wording beyond its status, or about the
// certificate's trust: §7.40.2.1's "ensure it is trusted" is a separate,
// not-yet-scheduled hardening, not this fix. A scored run that ends with
// neither the ActivateSession request nor the refusal declines: it
// cannot be scored.
//
// Declared exception: node-opcua 2.187.19+5d1a2eb refuses under
// BadCertificateInvalid, so it would fail the status arm; gopcua's fix
// answers Bad_SecurityChecksFailed, which OPC 10000-4 Table 16
// (CreateSession's own result codes) lists - Bad_CertificateInvalid is
// absent from that table. UA-.NETStandard, open62541 and Eclipse Milo
// were not read.
package session

import (
	"bytes"
	"crypto/rsa"
	"testing"

	"github.com/gopcua/opcua/ua"
)

func TestSubstitutedServerCertificateFailsConnectOnASecuredChannel(t *testing.T) {
	attackerKey, attackerCert, why := mintCert("gopcua-conformance-hostile-server")
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	// The genuine-certificate control: the handler answers exactly the way
	// the in-tree one does. It has to connect, or the scored arm's refusal
	// says nothing about the clause.
	genuine, teardown := runHostileCreateSessionArm(
		func(s *sessionServer) []byte { return s.cert },
		func(s *sessionServer) *rsa.PrivateKey { return s.key },
		false)
	t.Cleanup(teardown)
	if genuine.setupWhy != "" {
		if genuine.fromGopcua {
			t.Errorf("gopcua's own behaviour made this run unscoreable: %s", genuine.setupWhy)
		} else {
			t.Fatalf("could not set the test up: %s", genuine.setupWhy)
		}
		return
	}
	if !bytes.Equal(genuine.served, genuine.server.cert) {
		t.Fatalf("could not set the test up: the control's handler answered with another certificate than the server's own")
	}

	switch {
	case isBindingRefusal(genuine.connectErr):
		t.Errorf("Connect refused a CreateSession response whose ServerCertificate is the very certificate that secured the channel - the binding check must not refuse the genuine one")
	case genuine.activate == nil:
		t.Fatalf("could not set the test up: the genuine-certificate control's Connect returned %v and no ActivateSession request arrived within %v", genuine.connectErr, afterConnectBound)
	default:
		tok, why, unscoreable := usernameToken(genuine.activate)
		if why != "" {
			if unscoreable {
				t.Errorf("gopcua's own behaviour made this run unscoreable: %s", why)
			} else {
				t.Errorf("%s", why)
			}
			return
		}
		if pw, why := decryptUserNamePassword(genuine.server.key, tok); why != "" || pw != rowPass {
			t.Errorf("gopcua's own behaviour made this run unscoreable: the genuine-certificate control's Password %s",
				passwordDecryptsUnder(tok, namedKey{genuine.server.key, "the server's key"}))
			return
		}
		if _, why := decryptUserNamePassword(attackerKey, tok); why == "" {
			t.Errorf("the genuine-certificate control's Password decrypts with the attacker's key too, although the response carried the genuine certificate")
			return
		}
		t.Logf("the genuine-certificate control connected and the Password decrypted with the server's key only")
	}

	// The garbage-signature control: the refusal the signature check alone
	// already earns, today and after the fix. It keeps a fix that drops the
	// signature check - the only defence at HEAD - from passing unnoticed.
	garbage, teardown := runHostileCreateSessionArm(
		func(s *sessionServer) []byte { return attackerCert },
		func(s *sessionServer) *rsa.PrivateKey { return attackerKey },
		true)
	t.Cleanup(teardown)
	if garbage.setupWhy != "" {
		if garbage.fromGopcua {
			t.Errorf("gopcua's own behaviour made this run unscoreable: %s", garbage.setupWhy)
		} else {
			t.Fatalf("could not set the test up: %s", garbage.setupWhy)
		}
		return
	}
	if !bytes.Equal(garbage.served, attackerCert) {
		t.Fatalf("could not set the test up: the garbage-signature control's handler answered with another certificate than the attacker's")
	}

	switch {
	case garbage.activate != nil:
		t.Errorf("the client sent an ActivateSession request although the CreateSession response carried a ServerSignature no SecurityPolicy produces - the check that runs first must refuse it (Connect: %v)", garbage.connectErr)
	case garbage.connectErr != nil:
		t.Logf("the garbage ServerSignature was refused: %v", garbage.connectErr)
	default:
		t.Fatalf("could not set the test up: the garbage-signature control's Connect completed without an ActivateSession request arriving")
	}

	// The scored arm: the attacker's certificate, signed by the attacker's
	// key. The signature verifies, so only the binding check can refuse.
	scored, teardown := runHostileCreateSessionArm(
		func(s *sessionServer) []byte { return attackerCert },
		func(s *sessionServer) *rsa.PrivateKey { return attackerKey },
		false)
	t.Cleanup(teardown)
	if scored.setupWhy != "" {
		if scored.fromGopcua {
			t.Errorf("gopcua's own behaviour made this run unscoreable: %s", scored.setupWhy)
		} else {
			t.Fatalf("could not set the test up: %s", scored.setupWhy)
		}
		return
	}
	if !bytes.Equal(scored.served, attackerCert) {
		t.Fatalf("could not set the test up: the scored arm's handler answered with another certificate than the attacker's, so the client never saw a substituted certificate")
	}

	var tok *ua.UserNameIdentityToken
	if scored.activate != nil {
		var why string
		var unscoreable bool
		tok, why, unscoreable = usernameToken(scored.activate)
		if why != "" {
			if unscoreable {
				t.Errorf("gopcua's own behaviour made this run unscoreable: %s", why)
			} else {
				t.Errorf("%s", why)
			}
			return
		}
	}

	switch {
	case tok != nil:
		t.Errorf("Connect stood up a session on a CreateSession response whose ServerCertificate is not the certificate that secured the channel, although its ServerSignature verifies against the certificate it carries, and the recorded UserNameIdentityToken's Password %s - OPC 10000-4 §5.5.1 item 2 requires the client to close the SecureChannel and report an error instead",
			passwordDecryptsUnder(tok,
				namedKey{attackerKey, "the attacker's key"},
				namedKey{scored.server.key, "the genuine server's key"}))
	case isBindingRefusal(scored.connectErr):
		t.Logf("Connect refused the self-consistent substituted certificate with %v and sent no ActivateSession request, where the genuine-certificate control above connected", scored.connectErr)
	default:
		t.Fatalf("could not set the test up: the scored run left no ActivateSession request to read and no Bad_SecurityChecksFailed refusal to score (Connect returned %v)", scored.connectErr)
	}
}
