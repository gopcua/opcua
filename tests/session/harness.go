//go:build conformance

// Package session holds the gopcua session tests: one behaviour per file,
// with the clause it checks in the file's opening comment. This file holds
// the fixture they all run against; it is not a row.
//
// The fixture is the in-tree gopcua server on an ephemeral port, and a real
// gopcua client connected to it over the wire. The rows score the client's
// end of the session handshake: the UserIdentityToken it puts in its
// ActivateSession request after reading an endpoint's USERNAME
// UserTokenPolicies, its refusal of a CreateSession response whose
// ServerSignature does not verify, and its refusal of a CreateSession
// response whose ServerCertificate is not the certificate that secured the
// channel - a refusal that keeps the UserName password off the wire, on a
// secured channel and on a None channel whose one USERNAME policy requires
// encryption. The server lists those
// policies in the order the harness enables its security policies
// (server/server.go:400-435); a row that needs a list the server
// cannot build rewrites only the UserIdentityTokens of the real endpoint
// description.
//
// The in-tree ActivateSession handler ignores the UserIdentityToken, so the
// harness registers its own handler before Start, which RegisterHandler then
// keeps (server/service_handlers.go:96). It records the request and answers
// Good without looking up the session or verifying the client signature.
// The binding rows replace CreateSession through the same pre-Start hook,
// with substitutedCreateSession below, and the None-channel row stands a
// row-owned TCP proxy in front of the otherwise stock server.
//
// Every helper here returns plain values. A row's test function turns a
// non-empty reason string into the failure or the decline, and registers the
// teardown, which is non-nil even when a stage failed.
package session

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"net"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uapolicy"
	"github.com/gopcua/opcua/uasc"
)

// connectBound bounds each stage of the exchange: a Connect, a
// GetEndpoints. A correct pair finishes in well under a second; the bound
// only lets a slow machine finish.
const connectBound = 10 * time.Second

// afterConnectBound is how long a row waits for the recorded ActivateSession
// request once Connect has returned. The handler records the request before
// it answers, so by then the request is already in the channel.
const afterConnectBound = time.Second

// serverNonceLength is the length of the ServerNonce the in-tree server's
// CreateSession sends (sessionNonceLength, server/session_service.go:18).
// The client appends that nonce to the password before encrypting it.
const serverNonceLength = 32

// rowUser and rowPass are the credentials every row's client activates
// with. They are literals so the byte-level row can look for rowPass in the
// decrypted password.
const (
	rowUser = "gopcua-conformance"
	rowPass = "conformance-password"
)

// rsaOAEPURI is the user-token encryption URI of Basic256Sha256, from
// Part 7's profile table as quoted at uapolicy/policyBasic256Sha256.go:38-42.
// It is a literal so the library does not grade itself.
const rsaOAEPURI = "http://www.w3.org/2001/04/xmlenc#rsa-oaep"

// sessionServer is the in-tree server with its ActivateSession handler
// replaced. key and cert are the server's own; a row whose replacement
// CreateSession handler must answer with the server's certificate reads
// cert. activate receives the first ActivateSession request; later ones
// are dropped.
type sessionServer struct {
	url  string
	key  *rsa.PrivateKey
	cert []byte

	activate chan *ua.ActivateSessionRequest
}

// startSessionServer starts the in-tree server on a loopback ephemeral
// port. It enables None, Basic128Rsa15 and Basic256Sha256, in that order, so
// every secured endpoint lists the legacy username_basic128rsa15 policy
// before its own. beforeStart, when given, runs after the ActivateSession
// handler is registered and before Start, so a row can register a handler
// of its own that initHandlers keeps (server/service_handlers.go:96); the
// ServerSignature row replaces CreateSession this way. It returns "" or
// the reason the fixture could not start.
func startSessionServer(beforeStart ...func(s *sessionServer, srv *server.Server)) (*sessionServer, func(), string) {
	port, why := freePort()
	if why != "" {
		return nil, func() {}, why
	}

	key, cert, why := mintCert("gopcua-conformance-session-server")
	if why != "" {
		return nil, func() {}, why
	}

	s := &sessionServer{
		url:      fmt.Sprintf("opc.tcp://127.0.0.1:%d", port),
		key:      key,
		cert:     cert,
		activate: make(chan *ua.ActivateSessionRequest, 1),
	}

	srv := server.New(
		server.Certificate(cert),
		server.PrivateKey(key),
		server.EnableSecurity("None", ua.MessageSecurityModeNone),
		server.EnableSecurity("Basic128Rsa15", ua.MessageSecurityModeSignAndEncrypt),
		server.EnableSecurity("Basic256Sha256", ua.MessageSecurityModeSignAndEncrypt),
		server.EnableAuthMode(ua.UserTokenTypeAnonymous),
		server.EnableAuthMode(ua.UserTokenTypeUserName),
		server.EndPoint("127.0.0.1", port),
	)

	// Registered before Start, so initHandlers keeps it.
	srv.RegisterHandler(id.ActivateSessionRequest_Encoding_DefaultBinary,
		s.recordActivateSession)
	for _, f := range beforeStart {
		f(s, srv)
	}

	if err := srv.Start(context.Background()); err != nil {
		return nil, func() {}, fmt.Sprintf("server start: %v", err)
	}
	return s, func() { _ = srv.Close() }, ""
}

// recordActivateSession records the request and answers it the way the
// in-tree handler answers a valid one: Good, with a fresh ServerNonce
// (server/session_service.go:114-128).
func (s *sessionServer) recordActivateSession(sc *uasc.SecureChannel, r ua.Request, reqID uint32) (ua.Response, error) {
	req, ok := r.(*ua.ActivateSessionRequest)
	if !ok {
		// Unreachable: the registry is keyed by the encoding id.
		return nil, ua.StatusBadRequestTypeInvalid
	}

	select {
	case s.activate <- req:
	default:
	}

	nonce := make([]byte, serverNonceLength)
	if _, err := rand.Read(nonce); err != nil {
		return nil, ua.StatusBadInternalError
	}

	return &ua.ActivateSessionResponse{
		ResponseHeader: &ua.ResponseHeader{
			Timestamp:          time.Now(),
			RequestHandle:      req.RequestHeader.RequestHandle,
			ServiceResult:      ua.StatusOK,
			ServiceDiagnostics: &ua.DiagnosticInfo{},
			StringTable:        []string{},
			AdditionalHeader:   ua.NewExtensionObject(nil),
		},
		ServerNonce: nonce,
	}, nil
}

// awaitActivateSession waits up to within for the recorded ActivateSession
// request. It returns "" or the reason none arrived; the row declines on
// that, since it cannot tell which side failed.
func (s *sessionServer) awaitActivateSession(within time.Duration) (*ua.ActivateSessionRequest, string) {
	select {
	case req := <-s.activate:
		return req, ""
	case <-time.After(within):
		return nil, fmt.Sprintf("no ActivateSession request arrived within %v", within)
	}
}

// endpoint fetches the server's endpoints with GetEndpoints and returns the
// one with the given security policy and mode. It returns "" or the reason it
// failed. fromGopcua is false only when connectBound ran out, which a loaded
// machine can cause; otherwise both halves are gopcua.
func (s *sessionServer) endpoint(policy string, mode ua.MessageSecurityMode) (ep *ua.EndpointDescription, why string, fromGopcua bool) {
	ctx, cancel := context.WithTimeout(context.Background(), connectBound)
	defer cancel()
	eps, err := opcua.GetEndpoints(ctx, s.url)
	if err != nil {
		return nil, fmt.Sprintf("GetEndpoints from %s: %v", s.url, err), ctx.Err() == nil
	}
	for _, ep := range eps {
		if ep.SecurityPolicyURI == policy && ep.SecurityMode == mode {
			return ep, "", false
		}
	}
	return nil, fmt.Sprintf("no endpoint of %s has security policy %q and mode %s",
		s.url, policy, mode), true
}

// withUsernameTokens returns a shallow copy of ep with its
// UserIdentityTokens replaced by tokens.
func withUsernameTokens(ep *ua.EndpointDescription, tokens ...*ua.UserTokenPolicy) *ua.EndpointDescription {
	clone := *ep
	clone.UserIdentityTokens = tokens
	return &clone
}

// usernameToken returns the request's UserNameIdentityToken, or the reason
// there is none. unscoreable reports that the token could not be read at all;
// otherwise the token decoded as another type, which is a plain failure.
func usernameToken(req *ua.ActivateSessionRequest) (tok *ua.UserNameIdentityToken, why string, unscoreable bool) {
	if req.UserIdentityToken == nil {
		return nil, "the ActivateSession request carries no UserIdentityToken at all", true
	}
	tok, ok := req.UserIdentityToken.Value.(*ua.UserNameIdentityToken)
	if ok {
		return tok, "", false
	}
	if req.UserIdentityToken.Value == nil {
		return nil, "the server's decoder left the UserIdentityToken untyped", true
	}
	return nil, fmt.Sprintf("the ActivateSession request carried a %T, "+
		"not the UserNameIdentityToken the client was configured to send",
		req.UserIdentityToken.Value), false
}

// launchClient builds a client with SecurityFromEndpoint(ep) and
// AuthUsername and runs its Connect in the background, under a context
// bounded by connectBound. waitConnect blocks until Connect returns and
// reports false only if Connect is still running connectBound after the
// call; a row calls it before tearing the server down. why is "" or the
// reason the client could not be built, and fromGopcua reports whether
// opcua.NewClient, not the fixture, failed.
func launchClient(s *sessionServer, ep *ua.EndpointDescription, user, pass string) (waitConnect func() bool, why string, fromGopcua bool) {
	wait, why, fromGopcua := launchSessionClient(s.url, ep, user, pass)
	return func() bool { _, returned := wait(); return returned }, why, fromGopcua
}

// launchSessionClient is launchClient pointed at url instead of the
// server's own address: every row but the None-channel one passes s.url,
// and that row passes its proxy's. waitConnect blocks until Connect returns
// and reports its error, or reports that Connect is still running
// connectBound after the call; a row calls it before tearing the server
// down. why is "" or the reason the client could not be built, and
// fromGopcua reports whether opcua.NewClient, not the fixture, failed.
func launchSessionClient(url string, ep *ua.EndpointDescription, user, pass string) (waitConnect func() (error, bool), why string, fromGopcua bool) {
	key, cert, why := mintCert("gopcua-conformance-session-client")
	if why != "" {
		return func() (error, bool) { return nil, true }, why, false
	}

	client, err := opcua.NewClient(url,
		opcua.PrivateKey(key),
		opcua.Certificate(cert),
		opcua.SecurityFromEndpoint(ep, ua.UserTokenTypeUserName),
		opcua.AuthUsername(user, pass),
		opcua.AutoReconnect(false),
	)
	if err != nil {
		return func() (error, bool) { return nil, true }, fmt.Sprintf("build the client: %v", err), true
	}

	ctx, cancel := context.WithTimeout(context.Background(), connectBound)
	connectErr := make(chan error, 1)
	go func() {
		connectErr <- client.Connect(ctx)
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

// launchHostileSessionClient is launchSessionClient driving the session
// half only: Dial, then the client's own CreateSession and ActivateSession,
// never Connect. A hostile CreateSession answer names a session the
// server's broker never minted - its AuthenticationToken is one the server
// never issued - so Connect's post-activation UpdateNamespaces browse would
// hand that token to the dispatcher's session gate
// (server/service_handlers.go), which faults it before any handler runs;
// the session services the arm exists to drive are the two the gate
// exempts. connectErr carries what Connect would carry in its place,
// since Connect runs these same two calls and returns their errors
// unchanged (client.go Connect). why is "" or the reason the client or
// its session config could not be built, and fromGopcua reports whether
// opcua.NewClient, not the fixture, failed.
func launchHostileSessionClient(url string, ep *ua.EndpointDescription, user, pass string) (waitConnect func() (error, bool), why string, fromGopcua bool) {
	key, cert, why := mintCert("gopcua-conformance-session-client")
	if why != "" {
		return func() (error, bool) { return nil, true }, why, false
	}

	cfg, why := usernameSessionConfig(ep, user, pass)
	if why != "" {
		return func() (error, bool) { return nil, true }, why, false
	}

	client, err := opcua.NewClient(url,
		opcua.PrivateKey(key),
		opcua.Certificate(cert),
		opcua.SecurityFromEndpoint(ep, ua.UserTokenTypeUserName),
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

// usernameSessionConfig returns the SessionConfig a UserName client drives
// CreateSession and ActivateSession with: the same one SecurityFromEndpoint
// plus AuthUsername build inside the client (config.go), assembled here
// piece for piece - the UserName token policy the endpoint advertises,
// preferring the one whose security policy matches the channel's, the
// password it carries, the ClientDescription a CreateSessionRequest cannot
// travel without (the codec writes a nil one as no bytes at all, where the
// server decodes the struct in full, so a request without it closes the
// connection), and the session timeout the server's own default
// (server/session_service.go sessionTimeoutDefault) doubles as a bound
// no row's stage can outlive.
func usernameSessionConfig(ep *ua.EndpointDescription, user, pass string) (*uasc.SessionConfig, string) {
	var token *ua.UserTokenPolicy
	for _, t := range ep.UserIdentityTokens {
		if t.TokenType != ua.UserTokenTypeUserName {
			continue
		}
		if token == nil {
			token = t
		}
		if ep.SecurityPolicyURI != ua.SecurityPolicyURINone &&
			(t.SecurityPolicyURI == ep.SecurityPolicyURI || t.SecurityPolicyURI == "") {
			token = t
			break
		}
	}
	if token == nil {
		return nil, "the endpoint advertises no UserName token policy"
	}
	authPolicy := token.SecurityPolicyURI
	if authPolicy == "" {
		authPolicy = ep.SecurityPolicyURI
	}
	// Start from the client's own defaults (opcua.DefaultSessionConfig, the
	// base c.cfg.session is built from): a nil ClientDescription or
	// UserTokenSignature the codec writes as no bytes at all, where the
	// server decodes the struct in full, so a request without them closes
	// the connection.
	cfg := opcua.DefaultSessionConfig()
	cfg.UserIdentityToken = &ua.UserNameIdentityToken{
		PolicyID: token.PolicyID,
		UserName: user,
	}
	cfg.AuthPolicyURI = authPolicy
	cfg.AuthPassword = pass
	return cfg, ""
}

// mintCert mints a self-signed 2048-bit RSA key and certificate in memory.
// 2048 bits is the only size both Basic128Rsa15 (at most,
// uapolicy/policyBasic128Rsa15.go:73-74) and Basic256Sha256 (at least,
// uapolicy/policyBasic256Sha256.go:86) accept. It returns "" or the reason
// minting failed.
func mintCert(commonName string) (key *rsa.PrivateKey, cert []byte, why string) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, fmt.Sprintf("generate an RSA key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature |
			x509.KeyUsageKeyEncipherment | x509.KeyUsageDataEncipherment,
	}
	cert, err = x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, fmt.Sprintf("create the certificate: %v", err)
	}
	return key, cert, ""
}

// freePort returns an unused loopback TCP port, or the reason there is none.
// It duplicates tests/server's freePort; moving both into tests/internal is
// left to a change that may edit tests/server.
func freePort() (int, string) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Sprintf("reserve port: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		return 0, fmt.Sprintf("release port: %v", err)
	}
	return port, ""
}

// garbageSignatureAlgorithm is the SignatureData algorithm
// substitutedCreateSession answers the garbage-signature control with: no
// SecurityPolicy produces it, and the 64 bytes of signature that come with
// it verify under none of them either.
const garbageSignatureAlgorithm = "urn:gopcua-conformance:garbage-signature"

// substitutedCreateSession answers a CreateSession request the way the
// in-tree server does (server/session_service.go:29-88) except for the
// certificate the response carries and the key that signs it:
// responseCert goes in ServerCertificate, and signKey signs the
// ServerSignature over the client's own certificate and nonce, so the
// response is self-consistent - the signature belongs to the certificate
// it comes with, and a client that checks only that cannot tell it from
// the genuine one. garbageSig replaces the signature with 64 bytes no
// policy produces. served receives a copy of the certificate the handler
// answered with, so a row can require that its stimulus was served; later
// answers are dropped. It is registered before Start, which keeps it
// (server/service_handlers.go:96).
func substitutedCreateSession(responseCert []byte, signKey *rsa.PrivateKey, garbageSig bool, served chan<- []byte) server.Handler {
	return func(sc *uasc.SecureChannel, r ua.Request, reqID uint32) (ua.Response, error) {
		req, ok := r.(*ua.CreateSessionRequest)
		if !ok {
			// Unreachable: the registry is keyed by the encoding id.
			return nil, ua.StatusBadRequestTypeInvalid
		}

		var sig []byte
		var alg string
		if garbageSig {
			sig = bytes.Repeat([]byte{0x41}, 64)
			alg = garbageSignatureAlgorithm
		} else {
			enc, err := uapolicy.Asymmetric(ua.SecurityPolicyURIBasic256Sha256, signKey, &signKey.PublicKey)
			if err != nil {
				return nil, ua.StatusBadInternalError
			}
			sig, err = enc.Signature(append(append([]byte{}, req.ClientCertificate...), req.ClientNonce...))
			if err != nil {
				return nil, ua.StatusBadInternalError
			}
			alg = enc.SignatureURI()
		}

		nonce := make([]byte, serverNonceLength)
		if _, err := rand.Read(nonce); err != nil {
			return nil, ua.StatusBadInternalError
		}

		select {
		case served <- append([]byte{}, responseCert...):
		default:
		}

		return &ua.CreateSessionResponse{
			ResponseHeader: &ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
				ServiceResult: ua.StatusOK,
			},
			SessionID:             ua.NewNumericNodeID(1, 1),
			AuthenticationToken:   ua.NewNumericNodeID(1, 2),
			RevisedSessionTimeout: 60000,
			ServerNonce:           nonce,
			ServerCertificate:     responseCert,
			ServerSignature:       &ua.SignatureData{Algorithm: alg, Signature: sig},
		}, nil
	}
}

// isBindingRefusal reports whether err is the Bad_SecurityChecksFailed the
// CreateSession certificate-binding check answers, the error OPC 10000-4
// §5.5.1 asks for: "If the Client detects that one of the above
// requirements is not fulfilled, then the Client shall close the
// SecureChannel and report an error." The status stands: OPC 10000-4
// Table 16
// (CreateSession's own result codes) lists Bad_SecurityChecksFailed, the
// rows are status-based, and the reference stacks' Bad_CertificateInvalid
// is the declared exception the rows record, not the demand. The rows
// match the status with errors.Is rather than the message with
// strings.Contains so they do not grade a fix on its wording; the
// OpenSecureChannel refusal the sibling check makes wraps the same status
// with %w (uasc/secure_channel.go:820-830).
func isBindingRefusal(err error) bool {
	return err != nil && errors.Is(err, ua.StatusBadSecurityChecksFailed)
}

// decryptUserNamePassword decrypts the Password of a recorded
// UserNameIdentityToken with the standard library, the way the token
// policy the rows offer requires: Basic256Sha256 encrypts user passwords
// RSA-OAEP-SHA1 (the policy rsaOAEPURI names), and EncryptUserPassword
// lays the plaintext out as [length][password][serverNonce]
// (uasc/secure_channel_crypto.go:84-88). It returns the recovered
// password, or "" and the reason the ciphertext does not decrypt under
// key: a password encrypted to another key, or sent in the clear, does not.
func decryptUserNamePassword(key *rsa.PrivateKey, tok *ua.UserNameIdentityToken) (password, why string) {
	plaintext, err := rsa.DecryptOAEP(sha1.New(), rand.Reader, key, tok.Password, nil)
	if err != nil {
		return "", fmt.Sprintf("does not decrypt as RSA-OAEP-SHA1: %v", err)
	}
	if len(plaintext) < 4 {
		return "", fmt.Sprintf("the decrypted Password is %d bytes, too short for its length prefix", len(plaintext))
	}
	l := int(binary.LittleEndian.Uint32(plaintext[:4]))
	if l < serverNonceLength || 4+l > len(plaintext) {
		return "", fmt.Sprintf("the decrypted Password carries length prefix %d for %d bytes", l, len(plaintext))
	}
	return string(plaintext[4 : 4+l-serverNonceLength]), ""
}

// namedKey is a private key with the name a row gives it in the evidence a
// verdict or a failure prints.
type namedKey struct {
	key  *rsa.PrivateKey
	name string
}

// passwordDecryptsUnder returns which of the keys decrypts tok's Password,
// in the order the row lists them: "decrypts with <name>, as \"<password>\"",
// or "decrypts with none of the row's keys" when no key does. The scored
// arms list the attacker's key first; the controls, the server's.
func passwordDecryptsUnder(tok *ua.UserNameIdentityToken, keys ...namedKey) string {
	for _, k := range keys {
		if pw, why := decryptUserNamePassword(k.key, tok); why == "" {
			return fmt.Sprintf("decrypts with %s, as %q", k.name, pw)
		}
	}
	return "decrypts with none of the row's keys"
}

// hostileCreateSessionArm is what one run against a server whose
// CreateSession handler substitutedCreateSession replaced left to score:
// the Connect error (nil when Connect completed), the ActivateSession
// request that server recorded (nil when none arrived within
// afterConnectBound of Connect returning), the server the arm started -
// its key is the genuine certificate's - and the certificate the handler
// answered with, nil when it answered none. setupWhy is "" or the reason a
// stage failed, and fromGopcua reports whether gopcua caused it.
type hostileCreateSessionArm struct {
	connectErr error
	activate   *ua.ActivateSessionRequest
	server     *sessionServer
	served     []byte
	setupWhy   string
	fromGopcua bool
}

// runHostileCreateSessionArm starts a session server whose CreateSession
// handler substitutedCreateSession replaces, answering with
// responseCert(s), signed by signKey(s) - both read from the server the
// arm started, so an arm can answer with that server's own certificate or
// a chain led by it - or with a garbage signature when garbageSig is set.
// It runs a UserName client's session half - Dial, CreateSession,
// ActivateSession, no Connect - against that server's Basic256Sha256
// SignAndEncrypt endpoint and returns everything the verdicts score: the
// hostile CreateSession answers with a session the server's broker never
// minted, and the dispatcher's session gate (server/service_handlers.go)
// faults a token the broker never issued on the first gated service,
// which Connect's post-activation UpdateNamespaces browse would be. The
// binding check the rows score and the UserNameIdentityToken ActivateSession
// sends both sit inside the session half, so nothing the rows score
// depends on the namespace bookkeeping Connect does after it, and the
// arm's connectErr carries the same refusal Connect would have returned,
// since Connect propagates CreateSession's error unchanged (client.go).
//
// The ActivateSession request is the presence the fix removes: it is
// sent only after the client accepted the response, and its Password
// names the certificate the client bound the session to.
//
// The caller owns the teardown, which is non-nil even when a stage failed.
func runHostileCreateSessionArm(
	responseCert func(s *sessionServer) []byte,
	signKey func(s *sessionServer) *rsa.PrivateKey,
	garbageSig bool,
) (arm hostileCreateSessionArm, teardown func()) {
	served := make(chan []byte, 1)
	s, sTeardown, why := startSessionServer(func(s *sessionServer, srv *server.Server) {
		srv.RegisterHandler(id.CreateSessionRequest_Encoding_DefaultBinary,
			substitutedCreateSession(responseCert(s), signKey(s), garbageSig, served))
	})
	teardown = sTeardown
	if why != "" {
		arm.setupWhy = why
		return arm, teardown
	}
	arm.server = s

	ep, why, fromGopcua := s.endpoint(ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeSignAndEncrypt)
	if why != "" {
		arm.setupWhy, arm.fromGopcua = why, fromGopcua
		return arm, teardown
	}

	waitConnect, why, fromGopcua := launchHostileSessionClient(s.url, ep, rowUser, rowPass)
	if why != "" {
		arm.setupWhy, arm.fromGopcua = why, fromGopcua
		return arm, teardown
	}
	connectErr, returned := waitConnect()
	if !returned {
		arm.setupWhy = fmt.Sprintf("the session half did not return within %v", connectBound)
		return arm, teardown
	}
	arm.connectErr = connectErr

	// The handler records the certificate before it answers, so by the
	// time Connect has returned the record is already there, if the
	// handler answered at all.
	select {
	case arm.served = <-served:
	default:
	}

	// No ActivateSession request within the bound is the outcome the fix
	// produces; the verdict switches decline an absence they cannot score,
	// so the reason awaitActivateSession returns is not a decline here.
	arm.activate, _ = s.awaitActivateSession(afterConnectBound)
	return arm, teardown
}
