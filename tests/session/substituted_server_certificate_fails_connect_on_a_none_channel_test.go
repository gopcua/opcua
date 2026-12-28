//go:build conformance

// A CreateSession response whose ServerCertificate is not the certificate
// that secured the channel fails the Connect on a channel whose security
// policy is None, and the client sends no ActivateSession request: no
// UserName password is encrypted to the substituted certificate.
//
// The clauses: OPC 10000-4 §5.5.1: "A Client shall verify that: ...
// 2. The Server Certificate returned in CreateSession response is the
// same as the Certificate used to create the SecureChannel. ...
// If the Client detects that one of the above requirements is not
// fulfilled, then the Client shall close the SecureChannel and report an
// error." And OPC 10000-4 §5.7.2.2 Table 15, serverCertificate: "For
// SecureChannels that use the ApplicationInstanceCertificate the Client
// shall verify that this Certificate is the same as the one it used to
// create the SecureChannel. ... If the securityPolicyUri is None and none
// of the UserTokenPolicies requires encryption, the Client shall ignore
// the ApplicationInstanceCertificate." The row's channel is None, but its
// one UserTokenPolicy requires encryption, so that sentence does not lift
// the requirement. What is at stake is OPC 10000-4 §7.40.2.1: "Clients
// shall validate the Server Certificate and ensure it is trusted before
// sending a UserIdentityToken encrypted with the Certificate." No
// conformance unit covers this: the Part 7 UserName Password units score
// the token the client sends, not the certificate it binds the session to.
//
// Neighbouring rows:
// substituted_server_certificate_fails_connect_on_a_secured_channel_test.go
// scores the same clause where the channel is secured and the hostile
// server answers itself; this row is the channel no signature check
// covers, where the substitution rides an on-path middle between the
// client and a stock server. unverified_server_signature_fails_connect_test.go
// scores the ServerSignature check this channel never runs;
// server_certificate_chain_led_by_the_channels_leaf_connects_test.go
// scores the chain the binding check must still accept. The ApplicationUri
// and endpoint-list items of §5.5.1's list have no rows.
//
// The row runs against the stock in-tree server - no handler is replaced -
// reached through a proxy this row owns: a loopback TCP middle that
// relays every frame and, in the scored run, rewrites the CreateSession
// response in flight, replacing its ServerCertificate with the attacker's
// certificate and its ServerSignature with one the attacker's key makes
// over the client's own certificate and nonce, so the response is
// self-consistent with the certificate it carries. The client fetches the
// endpoint and its certificate from the real server, not through the
// proxy, as the documented pattern does, and the endpoint's
// UserIdentityTokens is replaced with one USERNAME policy naming
// Basic256Sha256, because the server lists none on a None endpoint
// (server/server.go:415). The control runs the same proxy in passthrough
// mode. See harness.go.
//
// The row asserts that the proxy rewrote the response (the stimulus), and
// scores the ActivateSession request the server records: sent means the
// client stood up a session on the substituted certificate, and the row
// then names which key decrypts the Password - the attacker's, for the
// misbehaviour the advisory measured. Not sent plus a
// Bad_SecurityChecksFailed refusal is the behaviour the clause requires.
// The control asserts the passthrough proxy connects and the Password
// decrypts with the server's key only. The row asserts nothing about the
// refusal's wording beyond its status, about the certificate's trust -
// §7.40.2.1's "ensure it is trusted" is a separate, not-yet-scheduled
// hardening, not this fix - or
// about the channel after the refusal. A run that ends with neither the
// ActivateSession request nor the refusal declines: it cannot be scored.
//
// node-opcua would fail this row: 2.187.19+5d1a2eb checks the CreateSession
// certificate only when the channel's SecurityMode is not None
// (packages/node-opcua-client/source/private/verify_server_signature.ts;
// skips SecurityMode None), so it would send the password to the
// substituted certificate - the row's declared exception, kept because
// Table 15 excepts only channels whose UserTokenPolicies need no
// encryption, and because a client that fakes the outcome by refusing
// every None-channel session fails the passthrough control. UA-.NETStandard,
// open62541 and Eclipse Milo were not read.
package session

import (
	"crypto/rsa"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uapolicy"
)

// noneChannelUsernamePolicyID is the PolicyID of the one USERNAME policy
// the row offers on the None endpoint. It names Basic256Sha256, so the
// client must encrypt the password: the row's premise is a None channel
// whose UserTokenPolicy requires encryption.
const noneChannelUsernamePolicyID = "username_basic256sha256"

func TestSubstitutedServerCertificateFailsConnectOnANoneChannel(t *testing.T) {
	attackerKey, attackerCert, why := mintCert("gopcua-conformance-on-path-attacker")
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	// The passthrough control: the same proxy, the same server, the same
	// endpoint rewrite, no substitution. It has to connect, or the scored
	// run's outcome says nothing about the clause.
	control, teardown := runNoneChannelArm(false, attackerKey, attackerCert)
	t.Cleanup(teardown)
	if control.setupWhy != "" {
		if control.fromGopcua {
			t.Errorf("gopcua's own behaviour made this run unscoreable: %s", control.setupWhy)
		} else {
			t.Fatalf("could not set the test up: %s", control.setupWhy)
		}
		return
	}

	switch {
	case isBindingRefusal(control.connectErr):
		t.Errorf("Connect refused a CreateSession response the proxy handed over untouched, whose ServerCertificate is the certificate that secured the channel - the binding check must not refuse the genuine one")
	case control.activate == nil:
		t.Fatalf("could not set the test up: the passthrough control's Connect returned %v and no ActivateSession request arrived within %v", control.connectErr, afterConnectBound)
	default:
		tok, why, unscoreable := usernameToken(control.activate)
		if why != "" {
			if unscoreable {
				t.Errorf("gopcua's own behaviour made this run unscoreable: %s", why)
			} else {
				t.Errorf("%s", why)
			}
			return
		}
		if pw, why := decryptUserNamePassword(control.serverKey, tok); why != "" || pw != rowPass {
			t.Errorf("gopcua's own behaviour made this run unscoreable: the passthrough control's Password %s", passwordDecryptsUnder(tok, namedKey{control.serverKey, "the server's key"}))
			return
		}
		if _, why := decryptUserNamePassword(attackerKey, tok); why == "" {
			t.Errorf("the passthrough control's Password decrypts with the attacker's key too, although the response carried the genuine certificate")
			return
		}
		t.Logf("the passthrough control connected and the Password decrypted with the server's key only")
	}

	// The scored run: the proxy substitutes the response's certificate.
	run, teardown := runNoneChannelArm(true, attackerKey, attackerCert)
	t.Cleanup(teardown)
	if run.setupWhy != "" {
		if run.fromGopcua {
			t.Errorf("gopcua's own behaviour made this run unscoreable: %s", run.setupWhy)
		} else {
			t.Fatalf("could not set the test up: %s", run.setupWhy)
		}
		return
	}

	// The stimulus: the client must have been handed a rewritten response,
	// or the refusal the row scores never had a cause.
	if !run.rewrote {
		t.Fatalf("could not set the test up: the proxy rewrote no CreateSession response, so the client never saw a substituted certificate")
	}

	var tok *ua.UserNameIdentityToken
	if run.activate != nil {
		var why string
		var unscoreable bool
		tok, why, unscoreable = usernameToken(run.activate)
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
		t.Errorf("Connect stood up a session on a None channel against a CreateSession response whose ServerCertificate the proxy substituted, and the recorded UserNameIdentityToken's Password %s - OPC 10000-4 §5.5.1 item 2 requires the client to close the SecureChannel and report an error instead",
			passwordDecryptsUnder(tok,
				namedKey{attackerKey, "the attacker's key"},
				namedKey{run.serverKey, "the genuine server's key"}))
	case isBindingRefusal(run.connectErr):
		t.Logf("Connect refused the substituted certificate with %v and sent no ActivateSession request, where the passthrough control above connected", run.connectErr)
	default:
		t.Fatalf("could not set the test up: the scored run left no ActivateSession request to read and no Bad_SecurityChecksFailed refusal to score (Connect returned %v)", run.connectErr)
	}
}

// noneChannelRun is what one run against the None-channel proxy left to
// score: the Connect error (nil when Connect completed), the
// ActivateSession request the server recorded (nil when none arrived
// within afterConnectBound of Connect returning), the server's key, and
// whether the proxy rewrote a CreateSession response. setupWhy is "" or the
// reason a stage failed, and fromGopcua reports whether gopcua caused it.
type noneChannelRun struct {
	connectErr error
	activate   *ua.ActivateSessionRequest
	serverKey  *rsa.PrivateKey
	rewrote    bool
	setupWhy   string
	fromGopcua bool
}

// runNoneChannelArm starts a stock session server, fetches its None
// endpoint and replaces its UserIdentityTokens with the one USERNAME
// policy naming Basic256Sha256 (the server lists none on a None endpoint),
// stands a substituting proxy - rewriting CreateSession responses when
// rewrite is set - between the client and that server, and connects a
// UserName client through the proxy. It returns the run to score; the
// caller owns the teardown, which is non-nil even when a stage failed.
func runNoneChannelArm(rewrite bool, attackerKey *rsa.PrivateKey, attackerCert []byte) (run noneChannelRun, teardown func()) {
	s, sTeardown, why := startSessionServer()
	teardown = sTeardown
	if why != "" {
		run.setupWhy = why
		return run, teardown
	}
	run.serverKey = s.key

	ep, why, fromGopcua := s.endpoint(ua.SecurityPolicyURINone, ua.MessageSecurityModeNone)
	if why != "" {
		run.setupWhy, run.fromGopcua = why, fromGopcua
		return run, teardown
	}
	ep = withUsernameTokens(ep, &ua.UserTokenPolicy{
		PolicyID:          noneChannelUsernamePolicyID,
		TokenType:         ua.UserTokenTypeUserName,
		SecurityPolicyURI: ua.SecurityPolicyURIBasic256Sha256,
	})

	proxy, pTeardown, why := startSubstitutingProxy(s.url, attackerKey, attackerCert, rewrite)
	if why != "" {
		run.setupWhy = why
		return run, teardown
	}
	teardown = func() {
		pTeardown()
		sTeardown()
	}

	waitConnect, why, fromGopcua := launchSessionClient(proxy.url(), ep, rowUser, rowPass)
	if why != "" {
		run.setupWhy, run.fromGopcua = why, fromGopcua
		return run, teardown
	}
	var returned bool
	run.connectErr, returned = waitConnect()
	if !returned {
		run.setupWhy = fmt.Sprintf("Connect did not return within %v", connectBound)
		return run, teardown
	}
	run.rewrote = proxy.rewroteResponse()

	// No ActivateSession request within the bound is the outcome the fix
	// produces; the verdict switch declines an absence it cannot score, so
	// the reason awaitActivateSession returns is not a decline here.
	run.activate, _ = s.awaitActivateSession(afterConnectBound)
	return run, teardown
}

// substitutingProxy is a loopback TCP middle this row stands between the
// client and the stock in-tree server. The channel's policy is None, so
// every MSG body it relays is plaintext and it reads them all: it
// reassembles each message, remembers the certificate and nonce of the
// client's CreateSession request, and in rewrite mode replaces the
// ServerCertificate of the CreateSession response with the attacker's
// certificate and its ServerSignature with one the attacker's key makes
// over that same certificate and nonce, so the response it hands the
// client is self-consistent: the signature belongs to the certificate it
// carries, and only the certificate is not the server's own. In
// passthrough mode it changes nothing.
type substitutingProxy struct {
	ln       net.Listener
	upstream string

	attackerKey  *rsa.PrivateKey
	attackerCert []byte
	rewrite      bool

	mu          sync.Mutex
	clientCert  []byte
	clientNonce []byte
	rewrote     bool
}

// startSubstitutingProxy listens on a loopback ephemeral port and relays
// every connection to upstream, an opc.tcp URL, rewriting CreateSession
// responses when rewrite is set. It returns the proxy and the teardown
// that closes its listener, or the reason it could not start.
func startSubstitutingProxy(upstream string, attackerKey *rsa.PrivateKey, attackerCert []byte, rewrite bool) (p *substitutingProxy, teardown func(), why string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, func() {}, fmt.Sprintf("proxy listen: %v", err)
	}
	p = &substitutingProxy{
		ln:           ln,
		upstream:     strings.TrimPrefix(upstream, "opc.tcp://"),
		attackerKey:  attackerKey,
		attackerCert: attackerCert,
		rewrite:      rewrite,
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(conn)
		}
	}()
	return p, func() { _ = ln.Close() }, ""
}

// url is the address the row points the client at instead of the server's.
func (p *substitutingProxy) url() string {
	return "opc.tcp://" + p.ln.Addr().String()
}

// rewroteResponse reports whether the proxy rewrote a CreateSession
// response. The row declines without it: a run where no substitution
// happened cannot score the binding check.
func (p *substitutingProxy) rewroteResponse() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rewrote
}

func (p *substitutingProxy) serve(client net.Conn) {
	up, err := net.Dial("tcp", p.upstream)
	if err != nil {
		_ = client.Close()
		return
	}
	go func() {
		// The server-to-client direction: the CreateSession response
		// the proxy may rewrite.
		p.pump(client, up, false)
		_ = up.Close()
	}()
	// The client-to-server direction: the CreateSession request whose
	// credentials the proxy records.
	p.pump(up, client, true)
	_ = client.Close()
}

// pump relays complete messages from src to dst. fromClient marks the
// client-to-server direction, in which the CreateSession request's
// credentials are recorded; the server-to-client direction rewrites the
// CreateSession response when the proxy is in rewrite mode.
func (p *substitutingProxy) pump(dst io.Writer, src io.Reader, fromClient bool) {
	pending := map[uint32]*msgAssembly{}
	for {
		raw, err := readFrame(src)
		if err != nil {
			return
		}
		if len(raw) < 24 || string(raw[:3]) != "MSG" {
			if err := writeAll(dst, raw); err != nil {
				return
			}
			continue
		}
		chunkType := raw[3]
		reqID := binary.LittleEndian.Uint32(raw[20:24])
		a := pending[reqID]
		if a == nil {
			a = &msgAssembly{}
			pending[reqID] = a
		}
		a.frames = append(a.frames, raw)
		a.body = append(a.body, raw[24:]...)
		if chunkType != 'F' && chunkType != 'A' {
			continue
		}
		delete(pending, reqID)
		p.handleMessage(dst, a, fromClient)
	}
}

// handleMessage scores nothing: it records the CreateSession request's
// credentials, rewrites the CreateSession response in rewrite mode, and
// writes the message on, untouched when it decodes as anything else.
func (p *substitutingProxy) handleMessage(dst io.Writer, a *msgAssembly, fromClient bool) {
	typeID, v, err := ua.DecodeService(a.body)
	if err != nil {
		p.writeFrames(dst, a)
		return
	}
	if fromClient {
		if req, ok := v.(*ua.CreateSessionRequest); ok {
			p.mu.Lock()
			p.clientCert = append([]byte{}, req.ClientCertificate...)
			p.clientNonce = append([]byte{}, req.ClientNonce...)
			p.mu.Unlock()
		}
		p.writeFrames(dst, a)
		return
	}
	res, ok := v.(*ua.CreateSessionResponse)
	if !ok {
		p.writeFrames(dst, a)
		return
	}
	if !p.rewrite {
		p.writeFrames(dst, a)
		return
	}

	p.mu.Lock()
	clientCert := append([]byte{}, p.clientCert...)
	clientNonce := append([]byte{}, p.clientNonce...)
	p.mu.Unlock()

	// A signature made with the substituted certificate's own key, over
	// the same data the client verifies: a client that checked only the
	// signature would accept the response.
	enc, err := uapolicy.Asymmetric(ua.SecurityPolicyURIBasic256Sha256, p.attackerKey, &p.attackerKey.PublicKey)
	if err != nil {
		return
	}
	sig, err := enc.Signature(append(clientCert, clientNonce...))
	if err != nil {
		return
	}
	res.ServerCertificate = p.attackerCert
	res.ServerSignature = &ua.SignatureData{
		Algorithm: enc.SignatureURI(),
		Signature: sig,
	}
	p.mu.Lock()
	p.rewrote = true
	p.mu.Unlock()

	// The rewritten response is one chunk: the CreateSession response of
	// the stock server on a None channel is small, and the client
	// reassembles the message from whatever chunks it gets.
	p.writeEncoded(dst, a.frames[0], typeID, res)
}

func (p *substitutingProxy) writeFrames(dst io.Writer, a *msgAssembly) {
	for _, f := range a.frames {
		if err := writeAll(dst, f); err != nil {
			return
		}
	}
}

func (p *substitutingProxy) writeEncoded(dst io.Writer, first []byte, typeID *ua.ExpandedNodeID, svc interface{}) {
	body := ua.NewBuffer(nil)
	body.WriteStruct(typeID)
	body.WriteStruct(svc)
	out := make([]byte, 24, 24+body.Len())
	copy(out, first[:24])
	out[3] = 'F'
	binary.LittleEndian.PutUint32(out[4:8], uint32(24+body.Len()))
	out = append(out, body.Bytes()...)
	_ = writeAll(dst, out)
}

// msgAssembly buffers the frames and concatenated body of one multi-chunk
// message.
type msgAssembly struct {
	frames [][]byte
	body   []byte
}

// readFrame reads one transport frame: the 8-byte header and the
// MessageSize bytes it announces.
func readFrame(r io.Reader) ([]byte, error) {
	hdr := make([]byte, 8)
	if _, err := io.ReadFull(r, hdr); err != nil {
		return nil, err
	}
	size := binary.LittleEndian.Uint32(hdr[4:8])
	if size < 8 {
		return nil, fmt.Errorf("bad frame size %d", size)
	}
	buf := make([]byte, int(size)-8)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return append(hdr, buf...), nil
}

// writeAll writes b to w in one Write call, reporting its error.
func writeAll(w io.Writer, b []byte) error {
	_, err := w.Write(b)
	return err
}
