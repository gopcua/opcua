//go:build conformance

// Package server holds the gopcua server tests: one behaviour per file,
// with the clause it checks in the file's opening comment. This file holds
// the fixture they all run against.
//
// The fixture is not a scripted server. A row here drives the in-tree
// gopcua server - production code - through its public API, with a real
// gopcua client connected over the wire, because the behaviours this
// package scores are properties of the server's own call graph: the
// re-entrancy of its notification path and the locking around its
// namespaces. A scripted server would score the script. Where a row needs
// the server to misbehave in a way the in-tree server cannot, that is a
// fixture gap, and it is named in README.md rather than worked around.
//
// Every helper here returns plain values. A helper does not call t.Errorf
// or t.Fatalf; a row's test function turns a non-empty reason string into
// the failure or the decline, and it, not the fixture, registers the
// teardown with defer. A stage that fails leaves the harness partly
// up: teardown is non-nil for whatever came up, and the row still owns
// calling it.
//
// The package name is server, as the directory is; the production package
// github.com/gopcua/opcua/server is a different import path and is spelled
// the same way inside these files.
package server

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strings"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/gopcua/opcua/uasc"
)

// respond is how long a call that does no I/O, or one loopback round
// trip, gets before it counts as wedged. SetValue writes one map entry
// and pushes one notification onto a buffered channel; a loopback Write
// is one request-response round trip; five seconds is not a timing
// assumption for either.
const respond = 5 * time.Second

// sessionTimeoutMs is the session lifetime the harness's raw
// CreateSession asks for, in milliseconds: the server's own default
// (server/session_service.go sessionTimeoutDefault), because a row's
// session has to outlive the row and no longer.
const sessionTimeoutMs = 60000

const (
	// tag is the key in the map namespace every row operates on.
	tag = "Tag1"

	// nsName is the map namespace's name. Server.AddNamespace wires no
	// browse path to it from namespace 0, but the name still surfaces in
	// the namespace's BrowseName and DisplayName.
	nsName = "ConcurrentNS"
)

// harness is one server with one MapNamespace and one connected client.
type harness struct {
	// srv is the server itself, for a row that adds a namespace of its
	// own to it through the server's public API.
	srv    *server.Server
	ns     *server.MapNamespace
	client *opcua.Client

	// endpoint is the server's opc.tcp URL, for a row that connects a
	// client of its own besides the fixture's one.
	endpoint string

	// notify carries the subscription's notifications once subscribeTo has
	// run. The initial one is consumed there, so what remains is the
	// result of whatever the row did afterwards.
	notify chan *opcua.PublishNotificationData

	// sub is the subscription subscribeTo created, so a row can name its
	// id before it does anything to the connection it arrived on.
	sub *opcua.Subscription
}

// startServerAndClient brings up an in-tree server holding a MapNamespace
// with one tag, and a client connected to it over the wire. It returns the
// harness, a teardown for everything that came up, and "" - or, when a
// stage failed, the reason the run never reached the point a row is about.
//
// The tag is seeded only after srv.Start: SetValue notifies through
// Server.MonitoredItemService, which Start creates in initHandlers
// (server/service_handlers.go:78), so a SetValue before Start panics on a
// nil service. Nothing is subscribed at seed time, so that call cannot
// wedge whatever the locking looks like.
func startServerAndClient() (*harness, func(), string) {
	return startServerAndClientWithClientOptions()
}

// startServerAndClientWithClientOptions brings up the same fixture as
// startServerAndClient, with the client options opts added to the
// security mode the fixture itself sets. A row needs options of its own
// when its stimulus draws an answer the client's monitor treats as the
// end of the channel: a service result in servicefault.ChannelLost's
// register (internal/servicefault) - Bad_SessionClosed among them -
// reaches the monitor as a channel error, and with auto-reconnect on,
// the default, the monitor answers it by closing the connection and the
// secure channel to recreate them (client.go, monitor), so whatever the
// row still has in flight on that connection loses its answer to the
// teardown. A row that passes AutoReconnect(false) keeps its connection:
// the monitor marks the client Disconnected and returns without touching
// it, and the dispatcher keeps delivering what the server still owes the
// row.
func startServerAndClientWithClientOptions(opts ...opcua.Option) (*harness, func(), string) {
	port, why := freePort()
	if why != "" {
		return nil, func() {}, why
	}

	srv := server.New(
		server.EnableSecurity("None", ua.MessageSecurityModeNone),
		server.EnableAuthMode(ua.UserTokenTypeAnonymous),
		server.EndPoint("127.0.0.1", port),
	)

	ns := server.NewMapNamespace(srv, nsName)

	ctx := context.Background()
	if err := srv.Start(ctx); err != nil {
		return nil, func() {}, fmt.Sprintf("server start: %v", err)
	}
	teardown := func() { _ = srv.Close() }

	ns.SetValue(tag, int32(0))

	endpoint := fmt.Sprintf("opc.tcp://127.0.0.1:%d", port)
	clientOpts := append([]opcua.Option{opcua.SecurityMode(ua.MessageSecurityModeNone)}, opts...)
	client, err := opcua.NewClient(endpoint, clientOpts...)
	if err != nil {
		teardown()
		return nil, func() {}, fmt.Sprintf("new client: %v", err)
	}
	if err := client.Connect(ctx); err != nil {
		_ = client.Close(ctx)
		teardown()
		return nil, func() {}, fmt.Sprintf("connect to %s: %v", endpoint, err)
	}

	return &harness{srv: srv, ns: ns, client: client, endpoint: endpoint}, func() {
		_ = client.Close(ctx)
		teardown()
	}, ""
}

// subscribeTo registers a monitored item on key through the real
// CreateSubscription and CreateMonitoredItems services, so that
// MonitoredItemService.Nodes is populated the way a live server populates
// it: writing the service's map from the row would assert about the row's
// own setup at exactly the point where the write-half defect lives. It
// returns a teardown for the subscription and "" - or, when a stage
// failed, the reason the run never reached the point a row is about.
//
// subscribeTo does not return until the subscription's initial
// notification has arrived and been consumed. CreateMonitoredItems fires
// that one in its own goroutine
// (server/monitored_item_service.go:232: `go s.ChangeNotification(nodeid)`),
// and it reads the tag; returning before it lands would leave the row's
// write racing the fixture's own setup rather than whatever the row is
// here to test. Waiting for it also proves the subscription is live, so a
// write that returns later cannot have done so because nothing was
// listening.
func (h *harness) subscribeTo(key string) (func(), string) {
	ctx := context.Background()

	notify := make(chan *opcua.PublishNotificationData, 16)
	h.notify = notify
	sub, err := h.client.Subscribe(ctx, &opcua.SubscriptionParameters{
		Interval: 100 * time.Millisecond,
	}, notify)
	if err != nil {
		return nil, fmt.Sprintf("subscribe: %v", err)
	}
	h.sub = sub
	teardown := func() { _ = sub.Cancel(ctx) }

	node := ua.NewStringNodeID(h.ns.ID(), key)
	res, err := sub.Monitor(ctx, ua.TimestampsToReturnBoth,
		opcua.NewMonitoredItemCreateRequestWithDefaults(node, ua.AttributeIDValue, 42))
	if err != nil {
		teardown()
		return nil, fmt.Sprintf("monitor %s: %v", node, err)
	}
	if len(res.Results) != 1 || res.Results[0].StatusCode != ua.StatusOK {
		teardown()
		return nil, fmt.Sprintf("monitor %s was refused: %+v", node, res.Results)
	}

	select {
	case <-notify:
	case <-time.After(respond):
		teardown()
		return nil, fmt.Sprintf("no notification arrived for %s within %v, "+
			"so the subscription is not delivering and the write path would test nothing",
			node, respond)
	}
	return teardown, ""
}

// expectNotification waits for one data-change notification and checks
// the value it carries. Only the subscribed tag is monitored, so any
// notification on the subscription is about it. It returns "" or the
// reason the notification does not carry want.
//
// The value it checks crossed the wire through two gopcua codecs, so it
// scores delivery and not bytes; the rows that call this say so in their
// headers, and README.md says what would let them score bytes.
func (h *harness) expectNotification(want int32) string {
	deadline := time.After(respond)
	for {
		select {
		case n := <-h.notify:
			if n.Error != nil {
				return fmt.Sprintf("notification carried an error: %v", n.Error)
			}
			dcn, ok := n.Value.(*ua.DataChangeNotification)
			if !ok {
				continue // a keep-alive or an event; not what this watches
			}
			for _, item := range dcn.MonitoredItems {
				if item.Value == nil || item.Value.Value == nil {
					return fmt.Sprintf("notification carried no value: %+v", item.Value)
				}
				if item.Value.Status != ua.StatusOK {
					return fmt.Sprintf("the notification carried status %v, not Good", item.Value.Status)
				}
				got := item.Value.Value.Value()
				if got != want {
					return fmt.Sprintf("the subscription was notified of "+
						"%v (%T), but %v (%T) was written", got, got, want, want)
				}
				return ""
			}
		case <-deadline:
			return fmt.Sprintf("the write returned but no notification carrying it "+
				"arrived within %v; a write that returns by not notifying has not fixed anything",
				respond)
		}
	}
}

// hostPort strips the opc.tcp scheme and any trailing path from an
// endpoint URL, for a row that dials the transport by hand to make a
// connection the in-tree server's own code never shaped.
func hostPort(endpoint string) string {
	return strings.TrimSuffix(strings.TrimPrefix(endpoint, "opc.tcp://"), "/")
}

// getEndpointsAnswered reports whether a client that has never been on the
// wire before completes a GetEndpoints against endpoint within bound - a
// fresh TCP connection, a fresh UACP handshake and the service round trip.
// It returns plain values; the row turns them into the verdict.
func getEndpointsAnswered(endpoint string, bound time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	_, err := opcua.GetEndpoints(ctx, endpoint)
	return err == nil
}

// dialOPNPeer dials the fixture server's endpoint and completes the UACP
// HEL/ACK exchange, which is as far as any client gets before it opens a
// secure channel. It exists for the rows whose OpenSecureChannel stimulus
// no in-tree client can produce: gopcua's own client sends a well-formed
// OPN - a null AuthenticationToken, minted by newRequestMessage in
// uasc/secure_channel_instance.go, under a policy an endpoint it chose
// advertises and with the certificate that policy's header requires -
// where a client that reconnects with a live session may carry the
// session's token instead, and a row may need a malformed OPN, one
// missing the sender certificate its security policy requires. It
// returns the connection, a teardown for it, and "" - or, when a stage
// failed, the reason the run never reached the point the row is about.
func dialOPNPeer(endpoint string) (*uacp.Conn, func(), string) {
	ctx, cancel := context.WithTimeout(context.Background(), respond)
	defer cancel()
	c, err := uacp.Dial(ctx, endpoint)
	if err != nil {
		return nil, func() {}, fmt.Sprintf("dial %s: %v", endpoint, err)
	}
	return c, func() { _ = c.Close() }, ""
}

// openSecureChannelRequest returns an OpenSecureChannel request for a
// channel under SecurityPolicy None, with token as the request header's
// AuthenticationToken: the shape a server hands a session's client in its
// CreateSessionResponse (server/session_broker.go:47 mints it as a
// numeric NodeID), or nil for the null token of a sessionless client.
func openSecureChannelRequest(token *ua.NodeID) *ua.OpenSecureChannelRequest {
	return &ua.OpenSecureChannelRequest{
		RequestHeader: &ua.RequestHeader{
			AuthenticationToken: token,
			Timestamp:           time.Now(),
			RequestHandle:       1,
			TimeoutHint:         0,
			AdditionalHeader:    ua.NewExtensionObject(nil),
		},
		ClientProtocolVersion: 0,
		RequestType:           ua.SecurityTokenRequestTypeIssue,
		SecurityMode:          ua.MessageSecurityModeNone,
		ClientNonce:           nil,
		RequestedLifetime:     3600000,
	}
}

// sendOPN encodes req as one final OPN chunk under policyURI and writes
// it to c. The security policy travels in the chunk's own asymmetric
// security header, so that is where policyURI goes; the SecurityMode
// inside the request body is part of the service request. It returns ""
// or the reason the request never left, and which side the reason came
// from: an encode failure is gopcua's own codec and stays gopcua's,
// while a write failure can come from either side of the wire and is a
// decline, per ../README.md.
func sendOPN(c *uacp.Conn, policyURI string, req *ua.OpenSecureChannelRequest) (string, bool) {
	m := &uasc.Message{
		MessageHeader: &uasc.MessageHeader{
			Header:                   uasc.NewHeader(uasc.MessageTypeOpenSecureChannel, uasc.ChunkTypeFinal, 0),
			AsymmetricSecurityHeader: uasc.NewAsymmetricSecurityHeader(policyURI, nil, nil),
			SequenceHeader:           uasc.NewSequenceHeader(1, 1),
		},
		TypeID:  ua.NewFourByteExpandedNodeID(0, ua.ServiceTypeID(req)),
		Service: req,
	}
	b, err := m.Encode()
	if err != nil {
		return fmt.Sprintf("encode the OPN chunk: %v", err), true
	}
	if _, err := c.Write(b); err != nil {
		return fmt.Sprintf("send the OPN chunk: %v", err), false
	}
	return "", false
}

// awaitOPNAnswer reads the fixture server's answer to an OPN within
// respond. It returns the frame the server sent - the whole UACP frame,
// whose message type is read straight off the wire - and, when that
// frame was the transport's Error message, its decoded body; or nil for
// both and the reason nothing was read: io.EOF when the connection
// closed, which any client can see, or the timeout error when respond
// passed with the server silent, which no client can see and the OPN
// rows score.
func awaitOPNAnswer(c *uacp.Conn) (frame []byte, errf *uacp.Error, err error) {
	if derr := c.SetDeadline(time.Now().Add(respond)); derr != nil {
		return nil, nil, fmt.Errorf("set the read deadline: %w", derr)
	}
	defer func() { _ = c.SetDeadline(time.Time{}) }()
	b, rerr := c.Receive()
	switch {
	case rerr == nil:
		return b, nil, nil
	case errors.As(rerr, &errf):
		return nil, errf, nil
	default:
		return nil, nil, rerr
	}
}

// freePort asks the kernel for an unused TCP port. The in-tree server's
// EndPoint option wants a number, and a fixed one would collide with any
// other OPC UA work on the same machine. It returns "" or the reason no
// port could be reserved.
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

// mintArmCert mints one self-signed RSA key and X.509 certificate in
// memory, for the common name it is given. The rows whose arms speak a
// secure policy mint their certificates with it, nothing on disk, and every
// run mints its own. It is the same shape as the securitypolicy package's
// mintCert, held here because more than one row calls it. It returns the
// key, the DER certificate, and "" - or, when the minting failed, the
// reason the run cannot be scored: a minting failure comes from the
// environment's random source, not from gopcua, so it is a decline.
func mintArmCert(commonName string) (key *rsa.PrivateKey, cert []byte, why string) {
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

// browseRefs asks c to browse node forward with the given
// referenceTypeId and includeSubtypes, and returns the references that
// came back and "" - or nil and the reason the browse was not answered
// with a Good result.
func browseRefs(c *opcua.Client, node, refType *ua.NodeID, includeSubtypes bool) ([]*ua.ReferenceDescription, string) {
	ctx, cancel := context.WithTimeout(context.Background(), respond)
	defer cancel()
	resp, err := c.Browse(ctx, &ua.BrowseRequest{
		RequestHeader: &ua.RequestHeader{},
		NodesToBrowse: []*ua.BrowseDescription{{
			NodeID:          node,
			BrowseDirection: ua.BrowseDirectionForward,
			ReferenceTypeID: refType,
			IncludeSubtypes: includeSubtypes,
			ResultMask:      uint32(ua.BrowseResultMaskAll),
		}},
	})
	if err != nil {
		return nil, fmt.Sprintf("the browse did not complete: %v", err)
	}
	if len(resp.Results) != 1 {
		return nil, fmt.Sprintf("the browse returned %d results for the one node asked", len(resp.Results))
	}
	if resp.Results[0].StatusCode != ua.StatusOK {
		return nil, fmt.Sprintf("the browse result was %v, not Good", resp.Results[0].StatusCode)
	}
	return resp.Results[0].References, ""
}

// storedSubscription returns the server's own record for the subscription
// with the given id, or nil when the server no longer holds it. The rows
// whose behaviour is a subscription outliving its Session read the
// server's exported registry rather than the wire, because a subscription
// kept past its Session's close leaves no wire-visible trace at all: the
// Session's token is dead, so no client can ask for it, and the row's
// instrument is the server's own state together with a wall clock.
func storedSubscription(srv *server.Server, id uint32) *server.Subscription {
	srv.SubscriptionService.Mu.Lock()
	defer srv.SubscriptionService.Mu.Unlock()
	return srv.SubscriptionService.Subs[id]
}

// registeredSubscription reports whether the server still holds the
// subscription with the given id: the presence-or-absence read the two
// close rows score.
func registeredSubscription(srv *server.Server, id uint32) bool {
	return storedSubscription(srv, id) != nil
}

// createSubscriptionOverTheWire sends req as a raw CreateSubscriptionRequest
// through c and returns the server's answer and "" - or nil and the reason
// no usable answer arrived. Raw rather than the client's own Subscribe:
// Subscribe also starts the client's publish loop (client_sub.go,
// resumeSubscriptions), which queues Publish requests on the session, and a
// row that counts a subscription's publishing cycles without a Publish
// request must not have any queued. The row, not the fixture, owns the
// request's contents and the teardown of what the server created.
func createSubscriptionOverTheWire(ctx context.Context, c *opcua.Client, req *ua.CreateSubscriptionRequest) (*ua.CreateSubscriptionResponse, string) {
	var res *ua.CreateSubscriptionResponse
	err := c.Send(ctx, req, func(v ua.Response) error {
		r, ok := v.(*ua.CreateSubscriptionResponse)
		if !ok {
			return fmt.Errorf("expected *ua.CreateSubscriptionResponse, got %T", v)
		}
		res = r
		return nil
	})
	if err != nil {
		return nil, fmt.Sprintf("the CreateSubscription was not answered: %v", err)
	}
	if res.ResponseHeader.ServiceResult != ua.StatusOK {
		return nil, fmt.Sprintf("the CreateSubscription was answered with %v, not Good",
			res.ResponseHeader.ServiceResult)
	}
	return res, ""
}

// closeSessionOverTheWire sends a raw CloseSessionRequest carrying the
// given deleteSubscriptions flag through c and returns "" or the reason no
// answer arrived. Raw rather than the client's own Close: the library's
// Close always sends deleteSubscriptions=true (client.go, closeSession),
// and the rows that call this exist to tell the two flags of OPC 10000-4
// §5.7.4.2 apart. The row then calls DetachSession, so the teardown's
// client.Close sends no second CloseSession.
func closeSessionOverTheWire(ctx context.Context, c *opcua.Client, deleteSubscriptions bool) string {
	req := &ua.CloseSessionRequest{DeleteSubscriptions: deleteSubscriptions}
	err := c.Send(ctx, req, func(v ua.Response) error {
		if _, ok := v.(*ua.CloseSessionResponse); !ok {
			return fmt.Errorf("expected *ua.CloseSessionResponse, got %T", v)
		}
		return nil
	})
	if err != nil {
		return fmt.Sprintf("the CloseSession was not answered: %v", err)
	}
	return ""
}

// excerpt trims a child's output to a size a failure line can carry,
// keeping the head and the tail: a race report or a panic sits near the
// head of a child's output and the child's own failure line prints last,
// so trimming cannot hide either.
func excerpt(out string) string {
	const half = 1000
	out = strings.TrimSpace(out)
	if len(out) <= 2*half {
		return out
	}
	return out[:half] + "..." + out[len(out)-half:]
}

// unknownToken is an AuthenticationToken the server never issued: the
// numeric NodeId i=3735928559 (0xdeadbeef), the token the advisory's
// reporters sent. Whichever way the server mints its session tokens,
// no session will ever resolve it.
var unknownToken = ua.NewNumericNodeID(0, 0xdeadbeef)

// dialSessionless brings up a client that has opened the endpoint's
// secure channel and created no session: the shape every session gate is
// about, a client that holds a channel and nothing else. It returns the
// client, a teardown for it, and "" - or, when a stage failed, the
// reason the run never reached the point a row is about.
func dialSessionless(endpoint string) (*opcua.Client, func(), string) {
	c, err := opcua.NewClient(endpoint,
		opcua.SecurityMode(ua.MessageSecurityModeNone),
		opcua.AutoReconnect(false),
	)
	if err != nil {
		return nil, func() {}, fmt.Sprintf("new client: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), respond)
	defer cancel()
	if err := c.Dial(ctx); err != nil {
		_ = c.Close(context.Background())
		return nil, func() {}, fmt.Sprintf("dial %s: %v", endpoint, err)
	}
	return c, func() { _ = c.Close(context.Background()) }, ""
}

// serviceAnswer sends req as one service request whose RequestHeader
// AuthenticationToken is token, over c's secure channel, and returns the
// ServiceResult of the answer and the answer's body - or 0, nil, and the
// reason no answer the client could see arrived within respond. The
// token is the half of a request no client method lets the caller pick:
// Client.Send injects the token of the session the client holds
// (client.go:1107). A ServiceFault reaches the client as both the
// handler's response and SendRequest's error (uasc/secure_channel.go
// handleResponse), so the answer's ServiceResult is read here whichever
// side of Good it landed on, and the reason string carries the error an
// unanswered request died with.
func serviceAnswer(c *opcua.Client, req ua.Request, token *ua.NodeID) (ua.StatusCode, ua.Response, string) {
	ctx, cancel := context.WithTimeout(context.Background(), respond)
	defer cancel()
	var answered bool
	var status ua.StatusCode
	var body ua.Response
	err := c.SecureChannel().SendRequest(ctx, req, token, func(r ua.Response) error {
		answered = true
		body = r
		if hdr := r.Header(); hdr != nil {
			status = hdr.ServiceResult
		}
		return nil
	})
	switch {
	case answered:
		return status, body, ""
	case err != nil:
		return 0, nil, fmt.Sprintf("no answer arrived within %v: %v", respond, err)
	default:
		return 0, nil, fmt.Sprintf("no answer arrived within %v and no error named the reason", respond)
	}
}

// tagReadRequest returns a Read of the fixture's tag value: the request
// every row that scores a session gate through the Attribute service
// drives first, because the tag is the one node the fixture seeds.
func tagReadRequest(ns uint16) *ua.ReadRequest {
	return &ua.ReadRequest{
		NodesToRead: []*ua.ReadValueID{{
			NodeID:      ua.NewStringNodeID(ns, tag),
			AttributeID: ua.AttributeIDValue,
		}},
	}
}

// createSession sends a CreateSession whose AuthenticationToken is the
// null one a client without a session sends, and returns the response
// that minted the session - or nil and the reason the server did not
// answer a sessionless create with Good. The request mirrors the one
// the client itself sends (client.go:903): the ClientDescription a
// CreateSessionRequest cannot travel without - the codec writes a nil
// one as no bytes at all, where the server decodes the struct in full,
// so a request without it closes the connection - and a nonce and
// session name, none of which the fixture's SecurityPolicy None channel
// signs (uasc/secure_channel_crypto.go NewSessionSignature is a no-op
// under None); the endpoint's URL is the one field the handler reads out
// of it (server/session_service.go).
func createSession(c *opcua.Client, endpoint string) (*ua.CreateSessionResponse, string) {
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Sprintf("mint the client nonce: %v", err)
	}
	req := &ua.CreateSessionRequest{
		ClientDescription: &ua.ApplicationDescription{
			ApplicationType: ua.ApplicationTypeClient,
		},
		EndpointURL:             endpoint,
		SessionName:             fmt.Sprintf("session-gate-row-%d", time.Now().UnixNano()),
		ClientNonce:             nonce,
		RequestedSessionTimeout: float64(sessionTimeoutMs),
	}
	status, body, why := serviceAnswer(c, req, nil)
	if why != "" {
		return nil, why
	}
	if status != ua.StatusOK {
		return nil, fmt.Sprintf("the CreateSession was answered with %v, not Good", status)
	}
	resp, ok := body.(*ua.CreateSessionResponse)
	if !ok {
		return nil, fmt.Sprintf("the CreateSession was answered with %T, not a CreateSessionResponse", body)
	}
	return resp, ""
}

// neverActivatedToken returns an AuthenticationToken the server issued
// for a session no ActivateSession has ever named: the create went
// through the real service on c's channel and nothing else was sent. The
// rows that demand Bad_SessionNotActivated need a session that exists
// and was never activated, which is a fact about the server's own
// broker, not one a row can assert into being.
func neverActivatedToken(c *opcua.Client, endpoint string) (*ua.NodeID, string) {
	resp, why := createSession(c, endpoint)
	if why != "" {
		return nil, why
	}
	if resp.AuthenticationToken == nil {
		return nil, "the CreateSessionResponse carried no AuthenticationToken"
	}
	return resp.AuthenticationToken, ""
}
