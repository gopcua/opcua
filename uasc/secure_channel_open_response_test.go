package uasc

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"net"
	"testing"
	"time"

	"github.com/gopcua/opcua/errors"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/gopcua/opcua/uapolicy"
	"github.com/stretchr/testify/require"
)

const opnTestPolicy = ua.SecurityPolicyURIBasic256Sha256

// opnTestResponse is what the fake server puts in its OpenSecureChannel
// response: the policy and certificate it declares in the asymmetric header,
// and the key it signs with.
type opnTestResponse struct {
	policy  string
	cert    []byte
	signKey *rsa.PrivateKey
	// after delays the response, so that it can arrive after the client
	// gave up on its request.
	after time.Duration
}

// opnTestServer accepts one connection, answers the Hello, and answers each
// OPN request the client sends with the response at the same position in
// resps: the first request (the Issue) with resps[0] and the second (the
// Renew, for the renewal test) with resps[1]. Requests are decrypted with
// serverKey (nil for a None request, which is sent in plain); each response
// is built and secured exactly as its opnTestResponse declares (see
// opnResponseInstance). It reports any failure on the returned channel.
func opnTestServer(t *testing.T, ln net.Listener, serverKey *rsa.PrivateKey, clientCert []byte, resps ...opnTestResponse) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		done <- func() error {
			c, err := ln.Accept()
			if err != nil {
				return err
			}
			ack := &uacp.Acknowledge{ReceiveBufSize: 0xffff, SendBufSize: 0xffff, MaxMessageSize: 2 * uacp.MB, MaxChunkCount: uacp.DefaultMaxChunkCount}
			srv, err := uacp.NewConn(c.(*net.TCPConn), ack)
			if err != nil {
				return err
			}
			t.Cleanup(func() { srv.Close() })
			if _, err := srv.Receive(); err != nil {
				return err
			}
			if err := srv.Send("ACKF", ack); err != nil {
				return err
			}
			// decrypts every OPN request, which the client secures with the
			// policy and certificate from its *Config
			var decryptor *channelInstance
			if serverKey != nil {
				if decryptor, err = opnTestInstance(serverKey, clientCert); err != nil {
					return err
				}
			}
			for i, r := range resps {
				b, err := srv.Receive()
				if err != nil {
					return err
				}
				chunk := new(MessageChunk)
				if _, err := chunk.Decode(b); err != nil {
					return err
				}
				plain := chunk.Data
				if decryptor != nil {
					if plain, err = decryptor.verifyAndDecrypt(chunk, b); err != nil {
						return err
					}
				}
				sh := new(SequenceHeader)
				n, err := sh.Decode(plain)
				if err != nil {
					return err
				}
				_, svc, err := ua.DecodeService(plain[n:])
				if err != nil {
					return err
				}
				req, ok := svc.(*ua.OpenSecureChannelRequest)
				if !ok {
					return errors.Errorf("fake server: OPN request body is %T, want *ua.OpenSecureChannelRequest", svc)
				}
				// the first OPN opens the channel, the second renews its token
				if i > 1 {
					return errors.Errorf("fake server: no response prepared for OPN request %d; the tests answer at most an Issue and a Renew", i+1)
				}
				wantType := []ua.SecurityTokenRequestType{ua.SecurityTokenRequestTypeIssue, ua.SecurityTokenRequestTypeRenew}[i]
				if req.RequestType != wantType {
					return errors.Errorf("fake server: OPN request type %d, want %d", req.RequestType, wantType)
				}

				nonce := make([]byte, 32)
				rand.Read(nonce)
				var thumb []byte
				if len(clientCert) > 0 {
					thumb = uapolicy.Thumbprint(clientCert)
				}
				m := &Message{
					MessageHeader: &MessageHeader{
						Header:                   NewHeader(MessageTypeOpenSecureChannel, ChunkTypeFinal, 7),
						AsymmetricSecurityHeader: NewAsymmetricSecurityHeader(r.policy, r.cert, thumb),
						// the sequence number continues the channel's counter (OPC 10000-6 §6.7.2.4), so the refusal tested is the certificate check, not the sequence-number check
						SequenceHeader: NewSequenceHeader(uint32(i+1), sh.RequestID),
					},
					TypeID: ua.NewFourByteExpandedNodeID(0, id.OpenSecureChannelResponse_Encoding_DefaultBinary),
					Service: &ua.OpenSecureChannelResponse{
						ResponseHeader: &ua.ResponseHeader{Timestamp: time.Now(), RequestHandle: sh.RequestID, ServiceDiagnostics: &ua.DiagnosticInfo{}, StringTable: []string{}, AdditionalHeader: ua.NewExtensionObject(nil), ServiceResult: ua.StatusOK},
						SecurityToken:  &ua.ChannelSecurityToken{ChannelID: 7, TokenID: uint32(i + 1), CreatedAt: time.Now(), RevisedLifetime: 3600000},
						ServerNonce:    nonce,
					},
				}
				out, err := m.Encode()
				if err != nil {
					return err
				}
				// secured with the policy the response declares, so a response
				// that declares a weaker policy is a genuine downgrade
				inst, err := opnResponseInstance(r, clientCert)
				if err != nil {
					return err
				}
				if out, err = inst.signAndEncrypt(m, out); err != nil {
					return err
				}
				time.Sleep(r.after)
				if _, err := srv.Write(out); err != nil {
					return err
				}
			}
			return nil
		}()
	}()
	return done
}

// opnTestInstance signs, encrypts, verifies and decrypts the asymmetric OPN
// messages exchanged between localKey's owner and peerCert's owner.
func opnTestInstance(localKey *rsa.PrivateKey, peerCert []byte) (*channelInstance, error) {
	c, err := x509.ParseCertificate(peerCert)
	if err != nil {
		return nil, err
	}
	algo, err := uapolicy.Asymmetric(opnTestPolicy, localKey, c.PublicKey.(*rsa.PublicKey))
	if err != nil {
		return nil, err
	}
	cfg := &Config{SecurityMode: ua.MessageSecurityModeSignAndEncrypt, SecurityPolicyURI: opnTestPolicy}
	return &channelInstance{sc: &SecureChannel{cfg: cfg}, algo: algo}, nil
}

// TestClientRejectsOPNResponseNotSignedByTheServerCertificate_Part6_674
// verifies that a client SecureChannel refuses an OpenSecureChannel response
// that is not secured with the server certificate it encrypted its request
// for, that Open returns Bad_SecurityChecksFailed instead of waiting for
// the request to time out, and that the refusal leaves the caller's *Config
// unchanged. A certificate field may carry a chain; the leaf is compared.
//
// OPC UA Part 6 v1.05 §6.7.4: "The Client shall close the SecureChannel if
// the Certificate used to sign the response is not the same as the
// Certificate used to encrypt the request." A response that declares the
// None policy is not signed at all, and one that declares another
// certificate is signed by a key the client never chose to trust.
//
// The *Config is part of the contract because the client passes the same
// *Config to every dial: a response that rewrote its policy or server
// certificate would set the security of every later connection.
func TestClientRejectsOPNResponseNotSignedByTheServerCertificate_Part6_674(t *testing.T) {
	clientCert, clientKey := genThumbprintTestCert(t, "gopcua opn test client")
	serverCert, serverKey := genThumbprintTestCert(t, "gopcua opn test server")
	otherCert, otherKey := genThumbprintTestCert(t, "gopcua opn test other")
	issuerCert, _ := genThumbprintTestCert(t, "gopcua opn test issuer")
	chain := func(certs ...[]byte) []byte { return bytes.Join(certs, nil) }

	secure := func() *Config {
		return &Config{
			SecurityPolicyURI: opnTestPolicy,
			SecurityMode:      ua.MessageSecurityModeSignAndEncrypt,
			Certificate:       clientCert,
			LocalKey:          clientKey,
			RemoteCertificate: serverCert,
			Thumbprint:        uapolicy.Thumbprint(serverCert),
			RequestTimeout:    5 * time.Second,
			Lifetime:          3600000,
		}
	}
	none := func() *Config {
		return &Config{
			SecurityPolicyURI: ua.SecurityPolicyURINone,
			SecurityMode:      ua.MessageSecurityModeNone,
			RequestTimeout:    5 * time.Second,
			Lifetime:          3600000,
		}
	}

	// A certificate field may carry a chain, leaf first; the leaf is the
	// certificate that signs (uapolicy.ParseCertificate).
	secureWith := func(remote []byte) func() *Config {
		return func() *Config {
			cfg := secure()
			cfg.RemoteCertificate = remote
			return cfg
		}
	}

	signOnly := func() *Config {
		cfg := secure()
		cfg.SecurityMode = ua.MessageSecurityModeSign
		return cfg
	}

	tests := []struct {
		name      string
		cfg       func() *Config
		serverKey *rsa.PrivateKey // decrypts the request; nil for a None request
		resp      opnTestResponse
		accept    bool
	}{
		{
			// The setup check: if this fails, the fake server is broken and
			// the other cases say nothing about the client.
			name:      "response secured with the server certificate",
			cfg:       secure,
			serverKey: serverKey,
			resp:      opnTestResponse{policy: opnTestPolicy, cert: serverCert, signKey: serverKey},
			accept:    true,
		},
		{
			name:      "response carrying the server certificate as a chain",
			cfg:       secure,
			serverKey: serverKey,
			resp:      opnTestResponse{policy: opnTestPolicy, cert: chain(serverCert, issuerCert), signKey: serverKey},
			accept:    true,
		},
		{
			name:      "server certificate configured as a chain",
			cfg:       secureWith(chain(serverCert, issuerCert)),
			serverKey: serverKey,
			resp:      opnTestResponse{policy: opnTestPolicy, cert: serverCert, signKey: serverKey},
			accept:    true,
		},
		{
			name:      "response declaring the None policy",
			cfg:       secure,
			serverKey: serverKey,
			resp:      opnTestResponse{policy: ua.SecurityPolicyURINone, signKey: serverKey},
		},
		{
			name:      "response signed with another certificate",
			cfg:       secure,
			serverKey: serverKey,
			resp:      opnTestResponse{policy: opnTestPolicy, cert: otherCert, signKey: otherKey},
		},
		{
			name:      "response chain led by another certificate",
			cfg:       secure,
			serverKey: serverKey,
			resp:      opnTestResponse{policy: opnTestPolicy, cert: chain(otherCert, serverCert), signKey: otherKey},
		},
		{
			// A check that only compared against None would accept this.
			name:      "response declaring a weaker policy with the server certificate",
			cfg:       secure,
			serverKey: serverKey,
			resp:      opnTestResponse{policy: ua.SecurityPolicyURIBasic128Rsa15, cert: serverCert, signKey: serverKey},
		},
		{
			name:      "response with an empty certificate field",
			cfg:       secure,
			serverKey: serverKey,
			resp:      opnTestResponse{policy: opnTestPolicy, signKey: serverKey},
		},
		{
			name:      "Sign mode, response secured with the server certificate",
			cfg:       signOnly,
			serverKey: serverKey,
			resp:      opnTestResponse{policy: opnTestPolicy, cert: serverCert, signKey: serverKey},
			accept:    true,
		},
		{
			name:      "Sign mode, response signed with another certificate",
			cfg:       signOnly,
			serverKey: serverKey,
			resp:      opnTestResponse{policy: opnTestPolicy, cert: otherCert, signKey: otherKey},
		},
		{
			name: "signed response to a None request",
			cfg:  none,
			resp: opnTestResponse{policy: opnTestPolicy, cert: otherCert, signKey: otherKey},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer ln.Close()
			endpoint := "opc.tcp://" + ln.Addr().String()

			cfg := tt.cfg()
			before := *cfg
			served := opnTestServer(t, ln, tt.serverKey, clientCert, tt.resp)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			conn, err := uacp.Dial(ctx, endpoint)
			require.NoError(t, err)
			defer conn.Close()
			sc, err := NewSecureChannel(endpoint, conn, cfg, make(chan error, 8))
			require.NoError(t, err)
			defer sc.Close()
			openErr := sc.Open(ctx)

			select {
			case err := <-served:
				require.NoError(t, err, "fake server")
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for the fake server")
			}
			if tt.accept {
				require.NoError(t, openErr)
			} else {
				require.ErrorIs(t, openErr, ua.StatusBadSecurityChecksFailed, "Open must refuse the response, not wait for it to time out")
			}
			require.Equal(t, before.SecurityPolicyURI, cfg.SecurityPolicyURI, "SecurityPolicyURI")
			require.Equal(t, before.SecurityMode, cfg.SecurityMode, "SecurityMode")
			require.Equal(t, before.RemoteCertificate, cfg.RemoteCertificate, "RemoteCertificate")
			require.Equal(t, before.Thumbprint, cfg.Thumbprint, "Thumbprint")
			require.Equal(t, before.Lifetime, cfg.Lifetime, "Lifetime")
		})
	}
}

// instancesOf returns the channel's instances for id, read under the same
// lock the dispatcher and the renewal and expiration timers use; the test
// must not touch sc.instances while they run.
func instancesOf(t *testing.T, sc *SecureChannel, id uint32) []*channelInstance {
	t.Helper()
	sc.instancesMu.Lock()
	defer sc.instancesMu.Unlock()
	return append([]*channelInstance(nil), sc.instances[id]...)
}

// TestClientRejectsRenewResponseNotSignedByTheServerCertificate_Part6_674
// verifies the same refusal for a token Renewal: the channel opens normally,
// then the server answers the Renew OPN with a response secured with another
// certificate or declaring a weaker policy. The Renew response is an
// asymmetric OPN message too (OPC 10000-6 §6.7.2, §6.7.4), so the same rule
// applies: it must be signed with the certificate the request was encrypted
// for.
//
// The uasc layer refuses such a response and reports it: Renew returns
// Bad_SecurityChecksFailed at once, and the readChunk error reaches the
// error channel the owner passed to NewSecureChannel, which is where
// opcua.Client's monitor picks it up to close and reconnect. Closing the
// channel is the owner's job, not the secure channel's: OPC 10000-6 v1.05
// §6.7.4 — "The Client shall close the SecureChannel if the Certificate
// used to sign the response is not the same as the Certificate used to
// encrypt the request" — addresses the Client. This test therefore asserts
// that the refusal arrives on the error channel within a bounded time,
// that the caller's *Config is unchanged, and that no forged instance
// became active in the meantime; in the accept arm, it asserts the
// converse on the error channel: a healthy renewal stays silent on it.
//
// Renew is driven explicitly because the timer path
// (scheduleRenewal) discards renew's error and cannot be observed
// directly; it runs the same renew → open(Renew) code path.
func TestClientRejectsRenewResponseNotSignedByTheServerCertificate_Part6_674(t *testing.T) {
	clientCert, clientKey := genThumbprintTestCert(t, "gopcua renew test client")
	serverCert, serverKey := genThumbprintTestCert(t, "gopcua renew test server")
	otherCert, otherKey := genThumbprintTestCert(t, "gopcua renew test other")

	issue := opnTestResponse{policy: opnTestPolicy, cert: serverCert, signKey: serverKey}

	tests := []struct {
		name   string
		renew  opnTestResponse
		accept bool
	}{
		{
			// The setup check: if this fails, the fake server is broken and
			// the other cases say nothing about the client.
			name:   "renewal secured with the server certificate",
			renew:  opnTestResponse{policy: opnTestPolicy, cert: serverCert, signKey: serverKey},
			accept: true,
		},
		{
			name:  "renewal signed with another certificate",
			renew: opnTestResponse{policy: opnTestPolicy, cert: otherCert, signKey: otherKey},
		},
		{
			// Signed and encrypted with the weaker policy it declares, so
			// this is a genuine downgrade a policy check alone must catch,
			// not a broken encoding the client could reject on its own.
			name:  "renewal declaring a weaker policy with the server certificate",
			renew: opnTestResponse{policy: ua.SecurityPolicyURIBasic128Rsa15, cert: serverCert, signKey: serverKey},
		},
		{
			name:  "renewal declaring the None policy",
			renew: opnTestResponse{policy: ua.SecurityPolicyURINone},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer ln.Close()
			endpoint := "opc.tcp://" + ln.Addr().String()

			cfg := &Config{
				SecurityPolicyURI: opnTestPolicy,
				SecurityMode:      ua.MessageSecurityModeSignAndEncrypt,
				Certificate:       clientCert,
				LocalKey:          clientKey,
				RemoteCertificate: serverCert,
				Thumbprint:        uapolicy.Thumbprint(serverCert),
				RequestTimeout:    5 * time.Second,
				Lifetime:          3600000,
			}
			before := *cfg
			served := opnTestServer(t, ln, serverKey, clientCert, issue, tt.renew)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			conn, err := uacp.Dial(ctx, endpoint)
			require.NoError(t, err)
			defer conn.Close()
			errch := make(chan error, 8)
			sc, err := NewSecureChannel(endpoint, conn, cfg, errch)
			require.NoError(t, err)
			defer sc.Close()
			require.NoError(t, sc.Open(ctx))

			// the token the channel opened with, and its keys
			issued, err := sc.getActiveChannelInstance()
			require.NoError(t, err)

			start := time.Now()
			renewErr := sc.Renew(ctx)
			took := time.Since(start)

			select {
			case err := <-served:
				require.NoError(t, err, "fake server")
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for the fake server")
			}
			if tt.accept {
				require.NoError(t, renewErr)
				// the renewed token joined the channel and became the active one
				insts := instancesOf(t, sc, 7)
				require.Len(t, insts, 2)
				active, err := sc.getActiveChannelInstance()
				require.NoError(t, err)
				require.NotSame(t, issued, active)
				require.Equal(t, uint32(2), active.securityTokenID, "a renewal must issue a new token")
				require.Contains(t, insts, issued, "the old token stays valid until it expires")
				// a healthy renewal is not a channel error: nothing may have
				// arrived on the error channel the owner monitors
				select {
				case err := <-errch:
					require.NoError(t, err, "a successful renewal must not be reported as a channel error")
				default:
				}
			} else {
				require.ErrorIs(t, renewErr, ua.StatusBadSecurityChecksFailed, "Renew must refuse the response, not wait for it to time out")
				require.Less(t, took, cfg.RequestTimeout, "Renew must refuse the response at once, not after the request timeout")
				// the same refusal reaches the error channel passed to NewSecureChannel
				select {
				case err := <-errch:
					require.ErrorIs(t, err, ua.StatusBadSecurityChecksFailed, "the error the owner's monitor sees must be the refusal")
				case <-time.After(5 * time.Second):
					t.Fatal("the refusal never reached the error channel passed to NewSecureChannel")
				}
				// the refused response never became a channel instance or the
				// active one: no forged token handed the channel its keys while
				// the owner has not closed the channel yet
				require.Len(t, instancesOf(t, sc, 7), 1)
				active, err := sc.getActiveChannelInstance()
				require.NoError(t, err)
				require.Same(t, issued, active)
				require.Equal(t, issued.securityTokenID, active.securityTokenID)
			}
			require.Equal(t, before.SecurityPolicyURI, cfg.SecurityPolicyURI, "SecurityPolicyURI")
			require.Equal(t, before.SecurityMode, cfg.SecurityMode, "SecurityMode")
			require.Equal(t, before.RemoteCertificate, cfg.RemoteCertificate, "RemoteCertificate")
			require.Equal(t, before.Thumbprint, cfg.Thumbprint, "Thumbprint")
			require.Equal(t, before.Lifetime, cfg.Lifetime, "Lifetime")
		})
	}
}

// TestClientRefusesOPNResponseWithoutSecurityToken verifies that the client
// refuses an OpenSecureChannelResponse whose body carries no security token
// — the decoded SecurityToken is nil — instead of reading it, both when the
// response answers the Issue that opens the channel and when it answers the
// Renew that replaces the token. The token secures every later message, so a
// response without one is malformed: Open and Renew report
// Bad_DecodingError, the instance never becomes active and no token joins
// the channel.
func TestClientRefusesOPNResponseWithoutSecurityToken(t *testing.T) {
	// a response the client can decode but that names no token
	resp := &ua.OpenSecureChannelResponse{
		ResponseHeader: &ua.ResponseHeader{
			Timestamp:          time.Now(),
			RequestHandle:      1,
			ServiceDiagnostics: &ua.DiagnosticInfo{},
			StringTable:        []string{},
			AdditionalHeader:   ua.NewExtensionObject(nil),
			ServiceResult:      ua.StatusOK,
		},
		ServerProtocolVersion: 0,
		SecurityToken:         nil,
		ServerNonce:           nil,
	}

	tests := []struct {
		name  string
		renew bool
	}{
		{name: "issue"},
		{name: "renew", renew: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := &SecureChannel{
				cfg: &Config{
					SecurityPolicyURI: ua.SecurityPolicyURINone,
					SecurityMode:      ua.MessageSecurityModeNone,
					RequestTimeout:    5 * time.Second,
					Lifetime:          3600000,
				},
				instances: make(map[uint32][]*channelInstance),
			}

			// the instance open() prepares for the response; on a renewal it
			// carries the channel id of the token being replaced (see open).
			instance := newChannelInstance(sc)
			var wantInstances []*channelInstance
			if tt.renew {
				instance.secureChannelID = 7
				// the token being renewed stays valid until it expires
				current := &channelInstance{secureChannelID: 7, securityTokenID: 1}
				sc.instances[7] = []*channelInstance{current}
				wantInstances = []*channelInstance{current}
			}

			requestType := ua.SecurityTokenRequestTypeIssue
			if tt.renew {
				requestType = ua.SecurityTokenRequestTypeRenew
			}

			var err error
			require.NotPanics(t, func() {
				err = sc.handleOpenSecureChannelResponse(resp, requestType, nil, instance)
			})
			require.ErrorIs(t, err, ua.StatusBadDecodingError, "the channel must refuse a response that names no token")

			// the refused response never opened or renewed anything
			require.Equal(t, channelOpening, instance.state, "the instance must not become active on a refused response")
			require.Nil(t, sc.activeInstance, "no instance may become the active one on a refused response")
			require.Equal(t, wantInstances, sc.instances[7], "no token may join the channel on a refused response")
		})
	}
}

// opnResponseInstance signs and encrypts an OPN response exactly as its
// headers declare: the policy from the response and the key of the
// certificate it names. Unlike opnTestInstance it does not pin the test
// policy, so a response that declares another policy is secured with that
// policy.
func opnResponseInstance(r opnTestResponse, clientCert []byte) (*channelInstance, error) {
	var (
		localKey  *rsa.PrivateKey
		remoteKey *rsa.PublicKey
		mode      = ua.MessageSecurityModeSignAndEncrypt
	)
	if r.policy == ua.SecurityPolicyURINone {
		mode = ua.MessageSecurityModeNone
	} else {
		c, err := x509.ParseCertificate(clientCert)
		if err != nil {
			return nil, err
		}
		var ok bool
		if remoteKey, ok = c.PublicKey.(*rsa.PublicKey); !ok {
			return nil, ua.StatusBadCertificateInvalid
		}
		localKey = r.signKey
	}
	algo, err := uapolicy.Asymmetric(r.policy, localKey, remoteKey)
	if err != nil {
		return nil, err
	}
	cfg := &Config{SecurityMode: mode, SecurityPolicyURI: r.policy}
	return &channelInstance{sc: &SecureChannel{cfg: cfg}, algo: algo}, nil
}

// An OPN response that arrives after Open gave up on it is read while Open
// clears the instance it opened with. The race detector fails this test
// when the two are not ordered.
func TestOPNResponseAfterOpenTimedOut(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	endpoint := "opc.tcp://" + ln.Addr().String()

	served := opnTestServer(t, ln, nil, nil, opnTestResponse{policy: ua.SecurityPolicyURINone, after: time.Second})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := uacp.Dial(ctx, endpoint)
	require.NoError(t, err)
	defer conn.Close()
	cfg := &Config{
		SecurityPolicyURI: ua.SecurityPolicyURINone,
		SecurityMode:      ua.MessageSecurityModeNone,
		RequestTimeout:    100 * time.Millisecond,
		Lifetime:          3600000,
	}
	sc, err := NewSecureChannel(endpoint, conn, cfg, make(chan error, 8))
	require.NoError(t, err)
	defer sc.Close()

	require.ErrorIs(t, sc.Open(ctx), ua.StatusBadTimeout)
	select {
	case err := <-served:
		require.NoError(t, err, "fake server")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the fake server")
	}
	// give the dispatcher time to read the late response
	time.Sleep(200 * time.Millisecond)
}
