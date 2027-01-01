// Copyright 2018-2020 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package uacp

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gopcua/opcua/debug"
	"github.com/gopcua/opcua/errors"
	"github.com/gopcua/opcua/ua"
)

const (
	KB = 1024
	MB = 1024 * KB

	DefaultReceiveBufSize = 0xffff
	DefaultSendBufSize    = 0xffff
	DefaultMaxChunkCount  = 512
	DefaultMaxMessageSize = 2 * MB

	// minLargeAckBufSize and minSmallAckBufSize are the floors OPC 10000-6
	// §7.1.2.4 Table 75 sets under the buffer sizes of an Acknowledge,
	// computed from the matching size of the Hello: "Shall be at least 8192
	// bytes if the SendBufferSize requested in the Hello Message is >= 8192
	// bytes. Shall be at least 1024 bytes otherwise."
	minLargeAckBufSize = 8192
	minSmallAckBufSize = 1024
)

// minAckBufSize returns the floor set under an Acknowledge's buffer
// sizes for the matching buffer size the Hello requested: the
// Acknowledge's ReceiveBufferSize answers the Hello's SendBufferSize,
// and its SendBufferSize answers the Hello's ReceiveBufferSize.
func minAckBufSize(helloBufSize uint32) uint32 {
	if helloBufSize >= minLargeAckBufSize {
		return minLargeAckBufSize
	}
	return minSmallAckBufSize
}

var (
	// DefaultClientACK is the ACK handshake message sent to the server
	// for client connections.
	DefaultClientACK = &Acknowledge{
		ReceiveBufSize: DefaultReceiveBufSize,
		SendBufSize:    DefaultSendBufSize,
		MaxChunkCount:  0, // use what the server wants
		MaxMessageSize: 0, // use what the server wants
	}

	// DefaultServerACK is the ACK handshake message sent to the client
	// for server connections.
	DefaultServerACK = &Acknowledge{
		ReceiveBufSize: DefaultReceiveBufSize,
		SendBufSize:    DefaultSendBufSize,
		MaxChunkCount:  DefaultMaxChunkCount,
		MaxMessageSize: DefaultMaxMessageSize,
	}
)

// connid stores the current connection id. updated with atomic.AddUint32
var connid uint32

// nextid returns the next connection id
func nextid() uint32 {
	return atomic.AddUint32(&connid, 1)
}

// PreResolver translates an endpoint's host name to IP addresses before the
// dialer falls back to DNS, for hosts that DNS cannot resolve.
//
// LookupIPAddr returns the addresses to dial, in order, or nil and a nil
// error for a host it does not know, which leaves the host to DNS. An error
// fails the dial, and DNS is not tried. The dialer does not call it for
// hosts that are IP addresses.
//
// LookupIPAddr must honour ctx, which carries the dial timeout, and must be
// safe for concurrent use: a client calls it on every dial, including
// reconnects.
type PreResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// Dialer establishes a connection to an endpoint.
type Dialer struct {
	// Dialer establishes the TCP connection. Defaults to net.Dialer.
	// Its Timeout also covers the HEL/ACK handshake.
	Dialer *net.Dialer

	// ClientACK defines the connection parameters requested by the client.
	// Defaults to DefaultClientACK.
	ClientACK *Acknowledge

	// PreResolver, if set, translates the endpoint's host name to IP
	// addresses before DNS is used.
	PreResolver PreResolver
}

func (d *Dialer) Dial(ctx context.Context, endpoint string) (*Conn, error) {
	debug.Printf("uacp: connecting to %s", endpoint)

	// Dial the host as written, not one address resolved up front: for a
	// name, net.Dialer tries every address it resolves to, in order, so a
	// name whose first address does not answer (localhost resolving to an
	// IPv6 ::1 the server does not listen on) still reaches the server on
	// the next one.
	_, raddr, err := parseEndpoint(endpoint)
	if err != nil {
		return nil, err
	}

	dl := d.Dialer
	if dl == nil {
		dl = &net.Dialer{}
	}

	// The dial timeout covers the host lookup, every address tried and the
	// HEL/ACK handshake: a server can accept the TCP connection and never
	// answer.
	if dl.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, dl.Timeout)
		defer cancel()
	}

	c, err := d.dialTCP(ctx, dl, raddr.Hostname(), raddr.Port())
	if err != nil {
		return nil, err
	}

	conn, err := NewConn(c.(*net.TCPConn), d.ClientACK)
	if err != nil {
		c.Close()
		return nil, err
	}

	debug.Printf("uacp %d: start HEL/ACK handshake", conn.id)
	if err := conn.Handshake(ctx, endpoint); err != nil {
		debug.Printf("uacp %d: HEL/ACK handshake failed: %s", conn.id, err)
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// dialTCP dials host:port. If a PreResolver knows the host, it dials the
// addresses it returns, in order, until one answers.
func (d *Dialer) dialTCP(ctx context.Context, dl *net.Dialer, host, port string) (net.Conn, error) {
	if _, err := netip.ParseAddr(host); d.PreResolver == nil || err == nil {
		return dl.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	}

	addrs, err := d.PreResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, errors.Errorf("pre-resolver failed for %s: %w", host, err)
	}
	if len(addrs) == 0 {
		return dl.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	}

	for _, a := range addrs {
		var c net.Conn
		c, err = dl.DialContext(ctx, "tcp", net.JoinHostPort(a.String(), port))
		if err == nil {
			return c, nil
		}
	}
	return nil, err
}

// Dial uses the default dialer to establish a connection to the endpoint
func Dial(ctx context.Context, endpoint string) (*Conn, error) {
	d := &Dialer{}
	return d.Dial(ctx, endpoint)
}

// Listener is a OPC UA Connection Protocol network listener.
type Listener struct {
	l        *net.TCPListener
	ack      *Acknowledge
	endpoint string
}

// Listen acts like net.Listen for OPC UA Connection Protocol networks.
//
// Currently the endpoint can only be specified in "opc.tcp://<addr[:port]>/path" format.
//
// If the IP field of laddr is nil or an unspecified IP address, Listen listens
// on all available unicast and anycast IP addresses of the local system.
// If the Port field of laddr is 0, a port number is automatically chosen.
func Listen(ctx context.Context, endpoint string, ack *Acknowledge) (*Listener, error) {
	if ack == nil {
		ack = DefaultServerACK
	}
	_, laddr, err := ResolveEndpoint(ctx, endpoint)
	if err != nil {
		return nil, err
	}

	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp", laddr.Host)
	if err != nil {
		return nil, err
	}
	return &Listener{
		l:        l.(*net.TCPListener),
		ack:      ack,
		endpoint: endpoint,
	}, nil
}

// Accept accepts the next incoming call and returns the new connection. ctx is
// not used.
//
// Accept runs the handshake before it returns, without a deadline, so a client
// that connects and never sends Hello blocks it. A server that accepts in a loop
// should use AcceptTCP and Handshake instead. The zero timeout leaves the
// reverse dial a ReverseHello asks for unbounded too; the accept loop the
// server package ships always passes Handshake its handshake timeout.
func (l *Listener) Accept(ctx context.Context) (*Conn, error) {
	c, err := l.l.AcceptTCP()
	if err != nil {
		return nil, err
	}
	return l.Handshake(c, 0)
}

// AcceptTCP waits for the next TCP connection and returns it without running
// the UACP handshake. Handshake completes it.
//
// Splitting the two lets a server handshake each connection in its own
// goroutine: a slow or silent client then cannot stall the accept loop, and a
// failed handshake is an error of that one connection, not of the listener. An
// error from AcceptTCP that wraps net.ErrClosed means the listener was closed.
func (l *Listener) AcceptTCP() (*net.TCPConn, error) {
	return l.l.AcceptTCP()
}

// Handshake runs the server side of the UACP handshake on c, which AcceptTCP
// returned, and returns the established connection. A timeout greater than zero
// bounds the handshake, the reverse dial a ReverseHello asks for included. c is
// closed when the handshake fails.
func (l *Listener) Handshake(c *net.TCPConn, timeout time.Duration) (*Conn, error) {
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
		if err := c.SetDeadline(deadline); err != nil {
			c.Close()
			return nil, err
		}
	}
	conn := &Conn{TCPConn: c, id: nextid(), ack: l.ack}
	if err := conn.srvhandshake(l.endpoint, deadline); err != nil {
		c.Close()
		return nil, err
	}
	if !deadline.IsZero() {
		// The handshake may have replaced the connection (ReverseHello), so
		// settle the deadline on the one it ends with, and clear it: the
		// deadline bounds the handshake alone. It comes from the SetDeadline
		// above — DialContext leaves no deadline on the socket it returns,
		// and the reverse dial carried it only as the ctx bound of the dial
		// itself — and it is there so that a client that never sends its
		// Hello cannot hold the connection, and the handshake's goroutine
		// and socket, past the deadline. Once the handshake completes, the
		// connection it ends with is a live session connection — the
		// replacement no less than the accepted connection — and the
		// session's traffic must not time out at a deadline meant to bound
		// the handshake.
		if err := conn.TCPConn.SetDeadline(time.Time{}); err != nil {
			conn.TCPConn.Close()
			return nil, err
		}
	}
	return conn, nil
}

// Close closes the Listener.
func (l *Listener) Close() error {
	return l.l.Close()
}

// Addr returns the listener's network address.
func (l *Listener) Addr() net.Addr {
	return l.l.Addr()
}

// Endpoint returns the listener's EndpointURL.
func (l *Listener) Endpoint() string {
	return l.endpoint
}

type Conn struct {
	*net.TCPConn
	id  uint32
	ack *Acknowledge

	closeOnce sync.Once
}

func NewConn(c *net.TCPConn, ack *Acknowledge) (*Conn, error) {
	if c == nil {
		return nil, fmt.Errorf("no connection")
	}
	if ack == nil {
		ack = DefaultClientACK
	}
	return &Conn{TCPConn: c, id: nextid(), ack: ack}, nil
}

func (c *Conn) ID() uint32 {
	return c.id
}

func (c *Conn) ReceiveBufSize() uint32 {
	return c.ack.ReceiveBufSize
}

func (c *Conn) SendBufSize() uint32 {
	return c.ack.SendBufSize
}

func (c *Conn) MaxMessageSize() uint32 {
	return c.ack.MaxMessageSize
}

func (c *Conn) MaxChunkCount() uint32 {
	return c.ack.MaxChunkCount
}

func (c *Conn) Close() (err error) {
	err = io.EOF
	c.closeOnce.Do(func() { err = c.close() })
	return err
}

func (c *Conn) close() error {
	debug.Printf("uacp %d: close", c.id)
	return c.TCPConn.Close()
}

// Handshake sends Hello and waits for Acknowledge, bounded by ctx: by its
// deadline, and by its cancellation. The reconnect monitor dials with a
// ctx that is cancelled on Client.Close but has no deadline; a server that
// accepts the TCP connection and never answers Hello would otherwise hold
// the read — and the monitor goroutine and its socket — past Close.
func (c *Conn) Handshake(ctx context.Context, endpoint string) error {
	stop := context.AfterFunc(ctx, func() {
		// A deadline in the past unblocks the pending read or write.
		_ = c.SetDeadline(time.Unix(1, 0))
	})
	err := c.handshake(ctx, endpoint)
	if !stop() {
		// ctx ended during the exchange. Whatever it returned, the
		// connection's deadline is now in the past: report why.
		return ctx.Err()
	}
	return err
}

func (c *Conn) handshake(ctx context.Context, endpoint string) error {
	hel := &Hello{
		Version:        c.ack.Version,
		ReceiveBufSize: c.ack.ReceiveBufSize,
		SendBufSize:    c.ack.SendBufSize,
		MaxMessageSize: c.ack.MaxMessageSize,
		MaxChunkCount:  c.ack.MaxChunkCount,
		EndpointURL:    endpoint,
	}

	// set a deadline if there is one
	if dl, ok := ctx.Deadline(); ok {
		c.SetDeadline(dl)
	}

	if err := c.Send("HELF", hel); err != nil {
		return err
	}

	b, err := c.Receive()
	if err != nil {
		return err
	}

	// clear the deadline
	c.SetDeadline(time.Time{})

	msgtyp := string(b[:4])
	switch msgtyp {
	case "ACKF":
		ack := new(Acknowledge)
		if _, err := ack.Decode(b[hdrlen:]); err != nil {
			return errors.Errorf("uacp: decode ACK failed: %s", err)
		}
		if ack.Version != 0 {
			return errors.Errorf("uacp: invalid version %d", ack.Version)
		}
		// Refuse buffer sizes below the floor minAckBufSize returns for
		// this Hello, the same way a wrong protocol version is refused
		// above. Below the floor the buffer Receive allocates from this
		// field cannot hold the 8-byte UACP header, and the first read
		// panics; clamping is for sizes that still work, and this one does
		// not, so the handshake refuses the Acknowledge.
		if min := minAckBufSize(hel.SendBufSize); ack.ReceiveBufSize < min {
			debug.Printf("uacp %d: server receive buffer %d is below the %d byte minimum of the HEL send buffer %d", c.id, ack.ReceiveBufSize, min, hel.SendBufSize)
			return errors.Errorf("uacp: server receive buffer %d is below the %d byte minimum OPC 10000-6 §7.1.2.4 requires for a Hello send buffer of %d bytes", ack.ReceiveBufSize, min, hel.SendBufSize)
		}
		if min := minAckBufSize(hel.ReceiveBufSize); ack.SendBufSize < min {
			debug.Printf("uacp %d: server send buffer %d is below the %d byte minimum of the HEL receive buffer %d", c.id, ack.SendBufSize, min, hel.ReceiveBufSize)
			return errors.Errorf("uacp: server send buffer %d is below the %d byte minimum OPC 10000-6 §7.1.2.4 requires for a Hello receive buffer of %d bytes", ack.SendBufSize, min, hel.ReceiveBufSize)
		}
		if ack.MaxChunkCount == 0 {
			ack.MaxChunkCount = DefaultMaxChunkCount
			debug.Printf("uacp %d: server has no chunk limit. Using %d", c.id, ack.MaxChunkCount)
		}
		if ack.MaxMessageSize == 0 {
			ack.MaxMessageSize = DefaultMaxMessageSize
			debug.Printf("uacp %d: server has no message size limit. Using %d", c.id, ack.MaxMessageSize)
		}
		// Receive allocates ReceiveBufSize bytes for every chunk, before it
		// reads a header, so the buffer must not grow past what the Hello
		// offered to receive: OPC 10000-6 §7.1.2.4 has the server answer
		// with buffer sizes "not larger than" the matching sizes in the
		// Hello, and the Hello's ReceiveBufferSize is the largest
		// MessageChunk "that the sender can receive". But a server can
		// answer with a larger buffer than offered and then send chunks
		// that size (opc-plc answers 8192 to an offer of 4096), and 8192
		// bytes is the smallest buffer OPC 10000-6 §7.1.2.4 lets a UACP
		// endpoint have, so clamp to the offer, never below that.
		recvBufSize := max(hel.ReceiveBufSize, minLargeAckBufSize)
		if ack.ReceiveBufSize > recvBufSize {
			debug.Printf("uacp %d: server receive buffer %d exceeds the %d bytes offered in HEL. Using %d", c.id, ack.ReceiveBufSize, recvBufSize, recvBufSize)
			ack.ReceiveBufSize = recvBufSize
		}
		// The chunks the client sends are sized from this field too, by
		// uasc's SetMaximumBodySize(int(SendBufSize())), and OPC 10000-6
		// §7.1.2.4 bounds it the same way as the receive buffer above: the
		// Acknowledge's SendBufferSize "shall not be larger than the
		// ReceiveBufferSize requested in the Hello Message". Clamp it to the
		// receive buffer the Hello offered, as above: a server that follows
		// the spec sees no change, and on a 32-bit platform a size with the
		// top bit set would not even fit the int it is handed to there.
		if ack.SendBufSize > hel.ReceiveBufSize {
			debug.Printf("uacp %d: server send buffer %d exceeds the %d bytes offered in HEL. Using %d", c.id, ack.SendBufSize, hel.ReceiveBufSize, hel.ReceiveBufSize)
			ack.SendBufSize = hel.ReceiveBufSize
		}
		c.ack = ack
		debug.Printf("uacp %d: recv %#v", c.id, ack)
		return nil

	case "ERRF":
		errf := new(Error)
		if _, err := errf.Decode(b[hdrlen:]); err != nil {
			return errors.Errorf("uacp: decode ERR failed: %s", err)
		}
		debug.Printf("uacp %d: recv %#v", c.id, errf)
		return errf

	default:
		c.SendError(ua.StatusBadTCPInternalError)
		return errors.Errorf("invalid handshake packet %q", msgtyp)
	}
}

func (c *Conn) srvhandshake(endpoint string, deadline time.Time) error {
	b, err := c.Receive()
	if err != nil {
		c.SendError(ua.StatusBadTCPInternalError)
		return err
	}

	// HEL or RHE?
	msgtyp := string(b[:4])
	msg := b[hdrlen:]
	switch msgtyp {
	case "HELF":
		hel := new(Hello)
		if _, err := hel.Decode(msg); err != nil {
			c.SendError(ua.StatusBadTCPInternalError)
			return err
		}
		// TODO (dh): Temporarily disabled until a proper fix can be implemented.
		// Problem is that when listening on a random port, (eg. :0), this check fails
		//if hel.EndpointURL != endpoint {
		//	c.SendError(ua.StatusBadTCPEndpointURLInvalid)
		//	return fmt.Errorf("uacp: invalid endpoint url %s", hel.EndpointURL)
		//}
		if err := c.Send("ACKF", c.ack); err != nil {
			c.SendError(ua.StatusBadTCPInternalError)
			return err
		}
		debug.Printf("uacp %d: recv %#v", c.id, hel)
		return nil

	case "RHEF":
		rhe := new(ReverseHello)
		if _, err := rhe.Decode(msg); err != nil {
			c.SendError(ua.StatusBadTCPInternalError)
			return err
		}
		if rhe.EndpointURL != endpoint {
			c.SendError(ua.StatusBadTCPEndpointURLInvalid)
			return errors.Errorf("uacp: invalid endpoint url %s", rhe.EndpointURL)
		}
		debug.Printf("uacp %d: connecting to %s", c.id, rhe.ServerURI)
		c.Close()
		// The dial is part of the handshake, so it runs under the handshake's
		// deadline: a ServerURI that neither accepts nor refuses the
		// connection would otherwise hold the handshake — and its goroutine
		// and socket — past the deadline it was given.
		ctx := context.Background()
		if !deadline.IsZero() {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, time.Until(deadline))
			defer cancel()
		}
		var dialer net.Dialer
		c2, err := dialer.DialContext(ctx, "tcp", rhe.ServerURI)
		if err != nil {
			return err
		}
		c.TCPConn = c2.(*net.TCPConn)
		debug.Printf("uacp %d: recv %#v", c.id, rhe)
		return nil

	case "ERRF":
		errf := new(Error)
		if _, err := errf.Decode(b[hdrlen:]); err != nil {
			return errors.Errorf("uacp: decode ERR failed: %s", err)
		}
		debug.Printf("uacp %d: recv %#v", c.id, errf)
		return errf

	default:
		c.SendError(ua.StatusBadTCPInternalError)
		return errors.Errorf("invalid handshake packet %q", msgtyp)
	}
}

// hdrlen is the size of the uacp header
const hdrlen = 8

// Receive reads a full UACP message from the underlying connection.
// The size of b must be at least ReceiveBufSize. Otherwise,
// the function returns an error.
func (c *Conn) Receive() ([]byte, error) {
	// TODO(kung-foo): allow user-specified buffer
	// TODO(kung-foo): sync.Pool
	b := make([]byte, c.ack.ReceiveBufSize)

	if _, err := io.ReadFull(c, b[:hdrlen]); err != nil {
		// todo(fs): do not wrap this error since it hides io.EOF
		// todo(fs): use golang.org/x/xerrors
		return nil, err
	}

	var h Header
	if _, err := h.Decode(b[:hdrlen]); err != nil {
		return nil, errors.Errorf("uacp: header decode failed: %s", err)
	}

	if h.MessageSize > c.ack.ReceiveBufSize {
		return nil, errors.Errorf("uacp: message too large: %d > %d bytes. MsgType=%s, ChunkType=%c", h.MessageSize, c.ack.ReceiveBufSize, h.MessageType, h.ChunkType)
	}
	if h.MessageSize < hdrlen {
		return nil, errors.Errorf("uacp: message too small: %d bytes. MsgType=%s, ChunkType=%c.", h.MessageSize, h.MessageType, h.ChunkType)
	}

	if _, err := io.ReadFull(c, b[hdrlen:h.MessageSize]); err != nil {
		// todo(fs): do not wrap this error since it hides io.EOF
		// todo(fs): use golang.org/x/xerrors
		return nil, err
	}

	debug.Printf("uacp %d: recv %s%c with %d bytes", c.id, h.MessageType, h.ChunkType, h.MessageSize)

	if h.MessageType == "ERR" {
		errf := new(Error)
		if _, err := errf.Decode(b[hdrlen:h.MessageSize]); err != nil {
			return nil, errors.Errorf("uacp: failed to decode ERRF message: %s", err)
		}
		return nil, errf
	}
	return b[:h.MessageSize], nil
}

func (c *Conn) Send(typ string, msg interface{}) error {
	if len(typ) != 4 {
		return errors.Errorf("invalid msg type: %s", typ)
	}

	body, err := ua.Encode(msg)
	if err != nil {
		return errors.Errorf("encode msg failed: %s", err)
	}

	h := Header{
		MessageType: typ[:3],
		ChunkType:   typ[3],
		MessageSize: uint32(len(body) + hdrlen),
	}

	if h.MessageSize > c.ack.SendBufSize {
		return errors.Errorf("send packet too large: %d > %d bytes", h.MessageSize, c.ack.SendBufSize)
	}

	hdr, err := h.Encode()
	if err != nil {
		return errors.Errorf("encode hdr failed: %s", err)
	}

	b := append(hdr, body...)
	if _, err := c.Write(b); err != nil {
		return errors.Errorf("write failed: %s", err)
	}
	debug.Printf("uacp %d: sent %s with %d bytes", c.id, typ, len(b))

	return nil
}

func (c *Conn) SendError(code ua.StatusCode) {
	// we swallow the error to silence complaints from the linter
	// since sending an error will close the connection and we
	// want to bubble a different error up.
	_ = c.Send("ERRF", &Error{ErrorCode: uint32(code)})
}
