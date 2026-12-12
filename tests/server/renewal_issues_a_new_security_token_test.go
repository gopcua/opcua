//go:build conformance

// A renewal of a secure channel issues a new security token: the OPN
// response of a RENEW carries a TokenId no other token of the channel
// carries and the same SecureChannelId as before, and the previous
// token keeps working inside its grace window.
//
// The clauses: OPC 10000-4 §5.6.2.2 - SecurityTokenRequestType RENEW
// asks the Server to renew an existing SecurityToken, and the Server
// shall return a new SecurityToken for the channel, whose TokenId is
// its unique identifier (OPC 10000-6 §6.7.2.3: "A unique identifier for
// the SecureChannel SecurityToken used to secure the Message. This
// identifier is returned by the Server in an OpenSecureChannel response
// Message."). OPC 10000-4 §5.6.2.2: a RENEW "creates a new SecurityToken
// for an existing SecureChannel", and the tokenId is "A unique identifier
// for a single SecurityToken within the channel."
// OPC 10000-6 §6.7.3/§6.7.4: the old token stays valid after a renewal
// until the first message secured with the new one, and for a 25 % of
// the token lifetime grace window on top (the same window the client's
// scheduleExpiration keeps), so a message the client sends under the
// previous token inside that window must still be accepted and
// answered. A server that answers a RENEW with the token the channel
// already has breaks the first clause; a server that overwrites the
// old token's keys with the new ones breaks the second - under a real
// security policy the old token's messages then fail verification, and
// the channel dies with them.
//
// Neighbouring rows: client_keeps_working_across_token_renewals_test.go
// runs both real halves and scores the pair's liveness across
// renewals with a real gopcua client, which can neither choose when to
// renew nor read the TokenIds off the wire nor send under a token it
// has already replaced - the three things this row must do, so it
// drives the server with a scripted client of its own at the UASC
// level; the write-half rows (setvalue_on_a_subscribed_tag_returns_test.go,
// setattribute_on_a_subscribed_tag_returns_test.go) score the server's
// call graph inside one token's life, where this row scores its
// token lifecycle across several; ../securechannel's rows hold the
// client's own single-token obligations against a scripted peer.
//
// The row runs against the in-tree gopcua server started by the row's
// own runRenewalArm on an ephemeral port - the shared fixture's shape
// in harness.go, but with the security policies this row must vary -
// and against the row's own scripted client built from the exported
// uacp, uasc and uapolicy packages: it dials the transport, sends OPN
// Issue and two OPN RENEWs on command, decodes each response's
// ChannelSecurityToken off the wire, and sends a GetEndpoints request
// under the previous token inside its grace window. It runs in two
// arms that differ only in the security policy they speak:
// SecurityPolicy None, where the OPN exchange is plaintext and the
// row scores the TokenIds the wire carries, and Basic256Sha256 in mode
// Sign, where the row itself performs the §6.7.2.5 framing - the OPN
// chunks signed and encrypted with the asymmetric algorithms, the MSG
// chunks signed with the token's derived keys - so the previous
// token's message scores cryptographically: it verifies only if the
// server kept the previous token's keys. Mode Sign rather than
// SignAndEncrypt because a signature is the least crypto that makes
// the token's identity load-bearing. See harness.go.
//
// The row asserts that the two RENEWs answer with TokenIds distinct
// from each other and from the ISSUE's, that the SecureChannelId
// stays the channel's own, and that a GetEndpoints under the previous
// token inside its grace window is answered - a response chunk that
// arrives and verifies under the arm's keys. It deliberately asserts
// nothing about the endpoints the answer carries: the behaviour scored
// is the token lifecycle, not discovery, and a ServiceFault answer
// would still count as acceptance, since it arrives signed with the
// active token's keys. Under SecurityPolicy None the old-token
// acceptance is dispatch liveness only - the None algorithms verify
// every chunk of the channel whatever its TokenId - so the None arm
// scores the TokenIds and the Sign arm scores the grace window. It
// declines, and does not score, when the environment fails its half -
// no free port, a certificate that would not mint - and scores as
// gopcua's failure a pair whose own halves could not come up, the
// server that would not start and the transport that would not dial,
// per the split client_keeps_working_across_token_renewals_test.go
// set; a step of the scripted exchange that fails is gopcua's failure
// too, scored with its reason. No knownBug constant stands: the row
// passes as the fix stands.
//
// No reference stack has been read for this behaviour. The caveat the
// package README carries for the fourth row holds here with full
// force: the scripted client is built from gopcua's own codecs, so a
// bug symmetric on both halves of the wire is invisible to it. What
// the row holds from outside gopcua's agreement with itself is the
// token lifecycle the wire shows - TokenIds minted per renewal, keys
// kept per token - and the crypto framing it performs is Part 6
// §6.7.2.5's, transcribed in the row.
package server

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/binary"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/gopcua/opcua/uapolicy"
	"github.com/gopcua/opcua/uasc"
)

const (
	// renewalTokenLifetime is the token lifetime the row's scripted
	// client asks for, in milliseconds. The expiration timer the server
	// schedules truncates to whole seconds (uasc/secure_channel.go,
	// scheduleExpiration), so the tokens live 75s - far beyond the
	// row's run, with both grace windows open the whole time.
	renewalTokenLifetime = uint32(60000)

	// renewalResponseBound bounds each chunk the scripted client waits
	// for. The server is loopback and in-process; this is not a timing
	// assumption for a healthy exchange, it releases one whose response
	// was dropped and bounds the wait that would otherwise hang.
	renewalResponseBound = 5 * time.Second
)

// TestRenewalIssuesANewSecurityToken scores the row: a RENEW answers
// with a new TokenId on the same SecureChannelId, and the previous
// token still carries messages inside its grace window. Each arm runs
// in its own subtest, so its teardown runs - deferred, per the
// harness's convention - before the next arm starts.
func TestRenewalIssuesANewSecurityToken(t *testing.T) {
	arms := []struct {
		name   string
		policy string
		mode   ua.MessageSecurityMode
		secure bool
	}{
		{name: "SecurityPolicy_None", policy: ua.SecurityPolicyURINone, mode: ua.MessageSecurityModeNone},
		{name: "Basic256Sha256_Sign", policy: ua.SecurityPolicyURIBasic256Sha256, mode: ua.MessageSecurityModeSign, secure: true},
	}

	for _, arm := range arms {
		t.Run(arm.name, func(t *testing.T) {
			o, teardown := runRenewalArm(arm.name, arm.policy, arm.mode, arm.secure)
			defer teardown()
			if o.setupWhy != "" {
				if o.setupFromGopcua {
					t.Errorf("gopcua's own behaviour made this run unscoreable: %s", o.setupWhy)
				} else {
					t.Fatalf("could not set the test up: %s", o.setupWhy)
				}
				return
			}

			seen := map[uint32]bool{}
			for i, id := range o.tokenIDs {
				if seen[id] {
					t.Errorf("the %s OPN answered with TokenId %d, which an earlier token of the same channel already carries; a renewal shall return a new SecurityToken (OPC 10000-4 §5.6.2.2)",
						renewalStepName(i), id)
				}
				seen[id] = true
			}
			for i := 1; i < len(o.channelIDs); i++ {
				if o.channelIDs[i] != o.channelIDs[0] {
					t.Errorf("the %s OPN answered with SecureChannelId %d, want %d: a renewed token keeps the channel's SecureChannelId (OPC 10000-4 §5.6.2.2)",
						renewalStepName(i), o.channelIDs[i], o.channelIDs[0])
				}
			}
			for _, a := range o.answers {
				if a.why != "" {
					t.Errorf("the GetEndpoints sent under token %d inside its grace window %s", a.underTokenID, a.why)
				}
			}
			for _, f := range o.fails {
				t.Errorf("%s", f)
			}
		})
	}
}

// renewalStepName names the OPN exchange i: 0 is the ISSUE, 1 and 2 the
// RENEWs.
func renewalStepName(i int) string {
	switch i {
	case 0:
		return "ISSUE"
	case 1:
		return "first RENEW"
	case 2:
		return "second RENEW"
	}
	return "later RENEW"
}

// renewalAnswer is one GetEndpoints the arm's client sent under the
// token with the id it names: "" when the server answered it, or the
// reason it was not answered.
type renewalAnswer struct {
	underTokenID uint32
	why          string
}

// renewalOutcome is what one arm's run left within the row's reach: the
// TokenIds and SecureChannelIds the three OPN responses carried, the
// answers to the GetEndpoints the arm sent under previous tokens, the
// failures of the scripted exchange itself, and the reason the run
// cannot be scored - "" when it can - with which side caused it, per
// the split the fourth row set.
type renewalOutcome struct {
	tokenIDs        []uint32
	channelIDs      []uint32
	answers         []renewalAnswer
	fails           []string
	setupWhy        string
	setupFromGopcua bool
}

// runRenewalArm runs one arm end to end: it brings the in-tree server
// up on an ephemeral port under the arm's security policy, connects
// the row's scripted client to it over the wire, opens the channel,
// renews it twice and sends a GetEndpoints under each previous token
// inside its grace window. It returns what the arm's run left to score
// and a teardown for everything that came up; it returns plain values,
// and the row turns a non-empty reason into the failure or the
// decline. A stage that fails leaves the harness partly up: teardown
// is non-nil for whatever came up, and the row still owns calling it.
func runRenewalArm(name, policy string, mode ua.MessageSecurityMode, secure bool) (o renewalOutcome, teardown func()) {
	o = renewalOutcome{
		tokenIDs:   []uint32{},
		channelIDs: []uint32{},
		answers:    []renewalAnswer{},
		fails:      []string{},
	}
	teardown = func() {}

	port, why := freePort()
	if why != "" {
		o.setupWhy = why
		return o, teardown
	}

	opts := []server.Option{
		server.EnableSecurity("None", ua.MessageSecurityModeNone),
		server.EnableAuthMode(ua.UserTokenTypeAnonymous),
		server.EndPoint("127.0.0.1", port),
	}
	var serverCert []byte
	if secure {
		serverKey, cert, why := mintArmCert("gopcua-conformance-renewal-server")
		if why != "" {
			o.setupWhy = why
			return o, teardown
		}
		serverCert = cert
		opts = append(opts,
			server.Certificate(serverCert),
			server.PrivateKey(serverKey),
			server.EnableSecurity(policy, mode),
		)
	}

	var clientKey *rsa.PrivateKey
	var clientCert []byte
	if secure {
		clientKey, clientCert, why = mintArmCert("gopcua-conformance-renewal-client")
		if why != "" {
			o.setupWhy = why
			return o, teardown
		}
	}

	srv := server.New(opts...)
	_ = server.NewMapNamespace(srv, nsName)

	ctx := context.Background()
	if err := srv.Start(ctx); err != nil {
		// The server is the library under test, so a start failure is
		// gopcua's behaviour, per the split the fourth row set.
		o.setupWhy = fmt.Sprintf("server start: %v", err)
		o.setupFromGopcua = true
		return o, teardown
	}
	teardown = func() { _ = srv.Close() }

	endpoint := fmt.Sprintf("opc.tcp://127.0.0.1:%d", port)
	client, why := newRenewalClient(endpoint, policy, mode, secure, serverCert, clientKey, clientCert)
	if why != "" {
		o.setupWhy = fmt.Sprintf("connect to %s: %v", endpoint, why)
		o.setupFromGopcua = true
		return o, teardown
	}
	teardown = func() {
		client.close()
		_ = srv.Close()
	}

	addFail := func(format string, args ...interface{}) {
		o.fails = append(o.fails, fmt.Sprintf(format, args...))
	}
	answer := func(under *scriptedToken) {
		_, why := client.getEndpoints(under)
		o.answers = append(o.answers, renewalAnswer{underTokenID: under.id, why: why})
	}
	record := func(resp *ua.OpenSecureChannelResponse) {
		o.tokenIDs = append(o.tokenIDs, resp.SecurityToken.TokenID)
		o.channelIDs = append(o.channelIDs, resp.SecurityToken.ChannelID)
	}

	resp, why := client.open(ua.SecurityTokenRequestTypeIssue, renewalTokenLifetime)
	if why != "" {
		addFail("the OPN ISSUE failed: %s", why)
		return o, teardown
	}
	record(resp)
	answer(client.active)

	for i := 1; i <= 2; i++ {
		previous := client.active
		resp, why := client.open(ua.SecurityTokenRequestTypeRenew, renewalTokenLifetime)
		if why != "" {
			addFail("the %s failed: %s", renewalStepName(i), why)
			return o, teardown
		}
		record(resp)
		// The previous token's grace window is open: the whole arm runs
		// well inside the lifetime the tokens were issued with, so a
		// message under the previous token must still be accepted.
		answer(previous)
	}

	return o, teardown
}

// scriptedToken is one security token the scripted client holds: the
// TokenId the server answered an OPN with, and the symmetric keys
// derived from that exchange's nonces.
type scriptedToken struct {
	id  uint32
	sym *uapolicy.EncryptionAlgorithm
}

// scriptedClient is the row's client half at the UASC level. It speaks
// the transport and the secure conversation itself - OPN exchanges on
// command, MSG requests under the token of the caller's choosing -
// because no client built on the library can do either: the public
// client renews on its own schedule, never learns the TokenIds and
// always sends under its newest token. It holds no test state beyond
// the counters and keys of the conversation.
type scriptedClient struct {
	conn     *uacp.Conn
	policy   string
	mode     ua.MessageSecurityMode
	secure   bool
	endpoint string

	// asym is the asymmetric algorithm for the OPN exchanges: the
	// client's key signs what it sends, the server's public key verifies
	// what it receives. nil under SecurityPolicy None.
	asym *uapolicy.EncryptionAlgorithm

	clientCert []byte
	serverCert []byte

	// seq numbers every chunk the client sends, OPN and MSG alike: the
	// server rejects a SequenceNumber that is not the previous chunk's
	// successor, whatever the token (OPC 10000-6 §6.7.2.4).
	seq   uint32
	reqID uint32

	// channelID is the SecureChannelId the server assigned in the OPN
	// response; active is the token the server secures its own messages
	// with - always the newest.
	channelID uint32
	active    *scriptedToken
}

// newRenewalClient dials the endpoint and builds the scripted client
// for the arm's policy. The certificates come in minted, per the
// harness's decline rule for a minting failure. It returns the client
// and "" - or the reason the connection or the crypto setup failed.
func newRenewalClient(endpoint, policy string, mode ua.MessageSecurityMode, secure bool, serverCert []byte, clientKey *rsa.PrivateKey, clientCert []byte) (*scriptedClient, string) {
	conn, err := uacp.Dial(context.Background(), endpoint)
	if err != nil {
		return nil, err.Error()
	}
	c := &scriptedClient{
		conn:       conn,
		policy:     policy,
		mode:       mode,
		secure:     secure,
		endpoint:   endpoint,
		clientCert: clientCert,
		serverCert: serverCert,
	}
	if !secure {
		return c, ""
	}

	remoteCert, err := uapolicy.ParseCertificate(serverCert)
	if err != nil {
		conn.Close()
		return nil, "parse the server certificate: " + err.Error()
	}
	serverPub, ok := remoteCert.PublicKey.(*rsa.PublicKey)
	if !ok {
		conn.Close()
		return nil, "the server certificate holds no RSA key"
	}
	asym, err := uapolicy.Asymmetric(policy, clientKey, serverPub)
	if err != nil {
		conn.Close()
		return nil, "build the asymmetric algorithm: " + err.Error()
	}
	c.asym = asym
	return c, ""
}

func (c *scriptedClient) close() {
	_ = c.conn.Close()
}

// nextSeq and nextReq draw the counters of the conversation: the
// SequenceNumber of every chunk sent and the RequestID and
// RequestHandle of every request.
func (c *scriptedClient) nextSeq() uint32 {
	c.seq++
	return c.seq
}

func (c *scriptedClient) nextReq() uint32 {
	c.reqID++
	return c.reqID
}

func (c *scriptedClient) requestHeader(reqID uint32) *ua.RequestHeader {
	return &ua.RequestHeader{
		AuthenticationToken: ua.NewTwoByteNodeID(0),
		Timestamp:           time.Now(),
		RequestHandle:       reqID,
	}
}

// open sends one OPN request and reads its response: the nonce and the
// keys of the token the answer creates are the client's own. It
// returns the decoded response and "" - or nil and the reason the
// exchange failed.
func (c *scriptedClient) open(requestType ua.SecurityTokenRequestType, lifetime uint32) (*ua.OpenSecureChannelResponse, string) {
	nonce := []byte(nil)
	if c.secure {
		nonce = make([]byte, c.asym.NonceLength())
		if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
			return nil, "make the client nonce: " + err.Error()
		}
	}

	reqID := c.nextReq()
	m := &uasc.Message{
		MessageHeader: &uasc.MessageHeader{
			Header:                   uasc.NewHeader(uasc.MessageTypeOpenSecureChannel, uasc.ChunkTypeFinal, c.channelID),
			AsymmetricSecurityHeader: uasc.NewAsymmetricSecurityHeader(c.policy, c.clientCert, uapolicy.Thumbprint(c.serverCert)),
			SequenceHeader:           uasc.NewSequenceHeader(c.nextSeq(), reqID),
		},
		TypeID: ua.NewFourByteExpandedNodeID(0, id.OpenSecureChannelRequest_Encoding_DefaultBinary),
		Service: &ua.OpenSecureChannelRequest{
			RequestHeader:         c.requestHeader(reqID),
			ClientProtocolVersion: 0,
			RequestType:           requestType,
			SecurityMode:          c.mode,
			ClientNonce:           nonce,
			RequestedLifetime:     lifetime,
		},
	}
	chunks, err := m.EncodeChunks(64 * 1024)
	if err != nil {
		return nil, "encode the OPN request: " + err.Error()
	}
	chunk := chunks[0]
	if c.secure {
		if chunk, err = signEncryptAsymmetric(c.asym, chunk, 12+m.AsymmetricSecurityHeader.Len()); err != nil {
			return nil, "secure the OPN request: " + err.Error()
		}
	}
	if why := c.send(chunk); why != "" {
		return nil, why
	}

	raw, why := c.read()
	if why != "" {
		return nil, why
	}
	respChunk := new(uasc.MessageChunk)
	if _, err := respChunk.Decode(raw); err != nil {
		return nil, "decode the OPN response headers: " + err.Error()
	}
	data := respChunk.Data
	if c.secure {
		if data, why = c.verifyDecryptAsymmetric(respChunk, raw); why != "" {
			return nil, why
		}
	}
	svc, why := decodeChunkService(data)
	if why != "" {
		return nil, why
	}
	resp, ok := svc.(*ua.OpenSecureChannelResponse)
	if !ok {
		return nil, fmt.Sprintf("the OPN response decoded as %T", svc)
	}

	sym, err := uapolicy.Symmetric(c.policy, nonce, resp.ServerNonce)
	if err != nil {
		return nil, "derive the token's keys: " + err.Error()
	}
	c.channelID = resp.SecurityToken.ChannelID
	c.active = &scriptedToken{id: resp.SecurityToken.TokenID, sym: sym}
	return resp, ""
}

// getEndpoints sends a GetEndpoints request secured with the token it
// is given - the previous token, when the row asks - and reads the
// answer, which the server always secures with the active token. It
// returns whether the message was answered and "" - a ServiceFault
// counts as an answer too, since it arrives secured with the active
// token's keys - or the reason it was not.
func (c *scriptedClient) getEndpoints(under *scriptedToken) (bool, string) {
	reqID := c.nextReq()
	m := &uasc.Message{
		MessageHeader: &uasc.MessageHeader{
			Header:                  uasc.NewHeader(uasc.MessageTypeMessage, uasc.ChunkTypeFinal, c.channelID),
			SymmetricSecurityHeader: uasc.NewSymmetricSecurityHeader(under.id),
			SequenceHeader:          uasc.NewSequenceHeader(c.nextSeq(), reqID),
		},
		TypeID: ua.NewFourByteExpandedNodeID(0, id.GetEndpointsRequest_Encoding_DefaultBinary),
		Service: &ua.GetEndpointsRequest{
			RequestHeader: c.requestHeader(reqID),
			EndpointURL:   c.endpoint,
		},
	}
	chunks, err := m.EncodeChunks(64 * 1024)
	if err != nil {
		return false, "encode the GetEndpoints request: " + err.Error()
	}
	chunk := chunks[0]
	if c.secure {
		// Mode Sign: a signature over the whole chunk, no encryption and
		// no padding. The MessageSize is fixed before the signature is
		// taken, so the signature covers the chunk as it goes on the wire
		// (OPC 10000-6 §6.7.2.5).
		sigLen := under.sym.SignatureLength()
		binary.LittleEndian.PutUint32(chunk[4:], uint32(len(chunk)+sigLen))
		sig, err := under.sym.Signature(chunk)
		if err != nil {
			return false, "sign the GetEndpoints request: " + err.Error()
		}
		chunk = append(chunk, sig...)
	}
	if why := c.send(chunk); why != "" {
		return false, why
	}

	var body []byte
	for {
		raw, why := c.read()
		if why != "" {
			return false, why
		}
		respChunk := new(uasc.MessageChunk)
		if _, err := respChunk.Decode(raw); err != nil {
			return false, "decode the response chunk: " + err.Error()
		}
		data := respChunk.Data
		if c.secure {
			if data, why = c.verifySymmetric(respChunk, raw); why != "" {
				return false, why
			}
		}
		seq := new(uasc.SequenceHeader)
		n, err := seq.Decode(data)
		if err != nil {
			return false, "decode the chunk's sequence header: " + err.Error()
		}
		body = append(body, data[n:]...)
		switch respChunk.Header.ChunkType {
		case uasc.ChunkTypeFinal:
			// Any service that decodes is an answer: the message was
			// accepted and dispatched, whatever status it carries.
			if _, _, err := ua.DecodeService(body); err != nil {
				return false, "decode the server's answer: " + err.Error()
			}
			return true, ""
		case uasc.ChunkTypeError:
			return false, "the server aborted the message"
		}
	}
}

// decodeChunkService strips the chunk's sequence header and decodes
// the service its body carries. It returns the service and "" - or the
// reason the chunk did not decode.
func decodeChunkService(data []byte) (interface{}, string) {
	seq := new(uasc.SequenceHeader)
	n, err := seq.Decode(data)
	if err != nil {
		return nil, "decode the chunk's sequence header: " + err.Error()
	}
	_, svc, err := ua.DecodeService(data[n:])
	if err != nil {
		return nil, "decode the chunk's service: " + err.Error()
	}
	return svc, ""
}

// send writes one chunk to the transport.
func (c *scriptedClient) send(b []byte) string {
	_ = c.conn.SetWriteDeadline(time.Now().Add(renewalResponseBound))
	if _, err := c.conn.Write(b); err != nil {
		return "write the chunk: " + err.Error()
	}
	return ""
}

// read reads one chunk from the transport. It returns the chunk's raw
// bytes and "" - or the reason none arrived, which is the score when a
// message under a token the server kept was left unanswered.
func (c *scriptedClient) read() ([]byte, string) {
	_ = c.conn.SetReadDeadline(time.Now().Add(renewalResponseBound))
	b, err := c.conn.Receive()
	if err == io.EOF {
		return nil, "the server closed the connection"
	}
	if err != nil {
		return nil, "read the response: " + err.Error()
	}
	return b, ""
}

// verifyDecryptAsymmetric opens an OPN response chunk the way the
// server opens the row's OPN requests (OPC 10000-6 §6.7.2.5): decrypt
// the body, verify the signature over the whole chunk, strip the
// padding. It returns the plaintext after the security header and "" -
// or nil and the reason the chunk did not verify. The padding is a
// single PaddingSize byte because every key in the row is 2048-bit.
func (c *scriptedClient) verifyDecryptAsymmetric(chunk *uasc.MessageChunk, raw []byte) ([]byte, string) {
	headerLength := 12 + chunk.AsymmetricSecurityHeader.Len()
	p, err := c.asym.Decrypt(raw[headerLength:])
	if err != nil {
		return nil, "decrypt the OPN response: " + err.Error()
	}
	b := make([]byte, 0, headerLength+len(p))
	b = append(b, raw[:headerLength]...)
	b = append(b, p...)

	sigLen := c.asym.RemoteSignatureLength()
	if len(b) < headerLength+sigLen {
		return nil, "the OPN response is shorter than its signature"
	}
	msgToVerify := b[:len(b)-sigLen]
	sig := b[len(b)-sigLen:]
	if err := c.asym.VerifySignature(msgToVerify, sig); err != nil {
		return nil, "verify the OPN response's signature: " + err.Error()
	}
	paddingLength := int(msgToVerify[len(msgToVerify)-1]) + 1
	if paddingLength > len(msgToVerify)-headerLength {
		return nil, "the OPN response's padding is longer than its body"
	}
	return msgToVerify[headerLength : len(msgToVerify)-paddingLength], ""
}

// verifySymmetric verifies a MSG response chunk under mode Sign: a
// signature over the whole chunk, no encryption, no padding. It returns
// the plaintext after the security header and "" - or nil and the
// reason the chunk did not verify.
func (c *scriptedClient) verifySymmetric(chunk *uasc.MessageChunk, raw []byte) ([]byte, string) {
	headerLength := 12 + chunk.SymmetricSecurityHeader.Len()
	sigLen := c.active.sym.RemoteSignatureLength()
	if len(raw) < headerLength+sigLen {
		return nil, "the response chunk is shorter than its signature"
	}
	msg := raw[:len(raw)-sigLen]
	sig := raw[len(raw)-sigLen:]
	if err := c.active.sym.VerifySignature(msg, sig); err != nil {
		return nil, fmt.Sprintf("verify the response's signature under token %d: %v", c.active.id, err)
	}
	return msg[headerLength:], ""
}

// signEncryptAsymmetric secures an OPN chunk the way OPC 10000-6
// §6.7.2.5 frames it and gopcua's own sender does: the body is padded
// to a plaintext block boundary, the whole chunk is signed, and the
// body - padding and signature included - is encrypted. OPN messages
// are always signed and encrypted, whatever the channel's SecurityMode
// (OPC 10000-6 §6.7.4).
func signEncryptAsymmetric(algo *uapolicy.EncryptionAlgorithm, b []byte, headerLength int) ([]byte, error) {
	paddingBytes := 1
	if algo.RemoteSignatureLength() > 256 {
		paddingBytes = 2
	}
	remainder := (len(b[headerLength:]) + algo.SignatureLength() + paddingBytes) % algo.PlaintextBlockSize()
	paddingLength := 0
	if remainder != 0 {
		paddingLength = algo.PlaintextBlockSize() - remainder
	}
	for i := 0; i <= paddingLength; i++ {
		b = append(b, byte(paddingLength))
	}
	if algo.RemoteSignatureLength() > 256 {
		b = append(b, byte(paddingLength>>8))
	}
	encryptedLength := ((len(b[headerLength:]) + algo.SignatureLength()) / algo.PlaintextBlockSize()) * algo.BlockSize()

	// The MessageSize is fixed before the signature is taken, so the
	// signature covers the chunk as it goes on the wire - the size field
	// included (OPC 10000-6 §6.7.2.5).
	binary.LittleEndian.PutUint32(b[4:], uint32(headerLength+encryptedLength))
	sig, err := algo.Signature(b)
	if err != nil {
		return nil, err
	}
	b = append(b, sig...)
	p, err := algo.Encrypt(b[headerLength:])
	if err != nil {
		return nil, err
	}
	b = append(b[:headerLength], p...)
	return b, nil
}
