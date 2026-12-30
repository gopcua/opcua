package server

import (
	"context"
	"crypto/rsa"
	"io"
	mrand "math/rand"
	"sync"
	"time"

	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/gopcua/opcua/uasc"
)

type channelBroker struct {
	endpoints map[string]*ua.EndpointDescription

	wg sync.WaitGroup

	// mu protects concurrent modification of s, closed, secureChannelID, and secureTokenID
	mu sync.RWMutex
	// closed is set by Close; no channel is registered after it
	closed bool
	// s is a slice of all SecureChannels watched by the channelBroker
	s map[uint32]*uasc.SecureChannel

	// conns holds the UACP connection of each channel in s, so Close can end
	// the connection that a blocked Receive is reading from.
	conns map[uint32]*uacp.Conn

	// Next Secure Channel ID to issue to a client
	secureChannelID uint32

	// Next Token ID to issue to a client
	secureTokenID uint32

	// msgChan is the common channel that all messages from all channels
	// get funneled into for handling
	msgChan chan *uasc.MessageBody
	logger  Logger

	// offeredSecurityPolicies maps each security policy the server offers
	// to the message security modes it is offered with; the pairs a client
	// may open a secure channel with. nil accepts every pair.
	offeredSecurityPolicies map[string][]ua.MessageSecurityMode
}

// offeredSecurityPoliciesOf collects the (SecurityPolicyURI, MessageSecurityMode)
// pairs the server offers on its endpoints, keyed by policy. A server with no
// security enabled offers no pair and gets nil, which leaves its channels
// accepting every pair as before.
func offeredSecurityPoliciesOf(secs []security) map[string][]ua.MessageSecurityMode {
	if len(secs) == 0 {
		return nil
	}
	m := make(map[string][]ua.MessageSecurityMode, len(secs))
	for _, sec := range secs {
		m[sec.secPolicy] = append(m[sec.secPolicy], sec.secMode)
	}
	return m
}

func newChannelBroker(logger Logger, offeredSecurityPolicies map[string][]ua.MessageSecurityMode) *channelBroker {
	rng := mrand.New(mrand.NewSource(time.Now().UnixNano()))
	return &channelBroker{
		endpoints:               make(map[string]*ua.EndpointDescription),
		s:                       make(map[uint32]*uasc.SecureChannel),
		conns:                   make(map[uint32]*uacp.Conn),
		msgChan:                 make(chan *uasc.MessageBody),
		secureChannelID:         uint32(rng.Int31()),
		secureTokenID:           uint32(rng.Int31()),
		logger:                  logger,
		offeredSecurityPolicies: offeredSecurityPolicies,
	}
}

// RegisterConn connects a new UACP connection to the channel broker's list
// of connections and starts waiting for data on it.  Data is pushed onto the broker's
// Response channel
// Blocks until the context is done, the connection closes, or a critical error
func (c *channelBroker) RegisterConn(ctx context.Context, conn *uacp.Conn, localCert []byte, localKey *rsa.PrivateKey) error {
	cfg := defaultChannelConfig()
	cfg.Certificate = localCert
	cfg.LocalKey = localKey
	cfg.OfferedSecurityPolicies = c.offeredSecurityPolicies

	c.mu.Lock()
	c.secureChannelID++
	c.secureTokenID++
	secureChannelID := c.secureChannelID
	secureTokenID := c.secureTokenID
	sequenceNumber := uint32(mrand.Int31n(1023) + 1)
	c.mu.Unlock()

	errch := make(chan error, 1)
	sc, err := uasc.NewServerSecureChannel(
		"", // todo(fs): this is most likely wrong
		conn,
		cfg,
		errch,
		secureChannelID,
		sequenceNumber,
		secureTokenID,
	)
	if err != nil {
		if c.logger != nil {
			c.logger.Error("Error creating secure channel for new connection: %s", err)
		}
		return err
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		// sc.Close does nothing on a channel that was never opened, so close
		// the connection too, or the client waits for its own timeout.
		sc.Close()
		conn.Close()
		return io.EOF
	}
	c.s[secureChannelID] = sc
	c.conns[secureChannelID] = conn
	// Add under mu, before Close can set closed and start waiting, so wg.Add never runs
	// concurrently with wg.Wait.
	c.wg.Add(1)
	if c.logger != nil {
		c.logger.Info("Registered new channel (id %d) now at %d channels", secureChannelID, len(c.s))
	}
	c.mu.Unlock()
outer:
	for {
		select {
		case <-ctx.Done():
			// todo(fs): return error?
			if c.logger != nil {
				c.logger.Warn("Context done, closing Secure Channel %d", secureChannelID)
			}
			break outer

		default:
			msg := sc.Receive(ctx)
			if msg.Err == io.EOF {
				if c.logger != nil {
					c.logger.Warn("Secure Channel %d closed", secureChannelID)
				}
				break outer
			} else if msg.Err != nil {
				if c.logger != nil {
					c.logger.Error("Secure Channel %d error: %s", secureChannelID, msg.Err)
				}
				break outer
			}
			// todo(fs): honor ctx
			c.msgChan <- msg
		}
	}

	// Close the connection before the channel: it unblocks a sender
	// stuck in the connection write while holding the channel's send
	// lock, which sc.Close() - whose CloseSecureChannel send needs the
	// same lock - would otherwise wait on forever. With the stuck write
	// failed and the lock released, sc.Close() marks the channel closed;
	// the closed connection is what makes a later send fail instead of
	// vanishing into the socket.
	_ = conn.Close()
	_ = sc.Close()

	c.mu.Lock()
	delete(c.s, secureChannelID)
	delete(c.conns, secureChannelID)
	c.mu.Unlock()
	c.wg.Done()

	return nil
}

// Close gracefully closes all secure channels
// todo(fs): use ctx
func (c *channelBroker) Close() error {
	var err error
	c.mu.Lock()
	c.closed = true
	for id, s := range c.s {
		s.Close()
		// sc.Close only sends CloseSecureChannel. Close the connection too, so
		// the Receive in RegisterConn returns and the client sees the end.
		if conn := c.conns[id]; conn != nil {
			conn.Close()
		}
	}
	c.mu.Unlock()

	// Wait for all goroutines to finish or timeout
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second): // todo(fs): magic number
		if c.logger != nil {
			c.logger.Error("CloseAll: timed out waiting for channels to exit")
		}
	}

	return err
}

func (c *channelBroker) ReadMessage(ctx context.Context) *uasc.MessageBody {
	select {
	case <-ctx.Done():
		return nil
	case msg := <-c.msgChan:
		return msg
	}
}
