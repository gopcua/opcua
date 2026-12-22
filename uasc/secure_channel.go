// Copyright 2018-2020 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package uasc

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gopcua/opcua/debug"
	"github.com/gopcua/opcua/errors"
	"github.com/gopcua/opcua/internal/servicefault"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/gopcua/opcua/uapolicy"
)

const (
	timeoutLeniency = 250 * time.Millisecond
	MaxTimeout      = math.MaxUint32 * time.Millisecond

	// The SequenceNumber wrap of OPC 10000-6 §6.7.2.4: a SequenceNumber
	// "shall not wrap around until it is greater than 4 294 966 271
	// (UInt32.MaxValue - 1024)" and the first number after the wrap "shall
	// be less than 1024".
	//
	// maxSequenceNumber is the highest number the send side counts to
	// before wrapping to 1 (see nextSequenceNumber).
	maxSequenceNumber = math.MaxUint32 - 1023

	// sequenceNumberWrapAfter and sequenceNumberWrapFloor bound the wrap the
	// receive side accepts (see sequenceNumberSucceeds): any number greater
	// than sequenceNumberWrapAfter may be followed by any number less than
	// sequenceNumberWrapFloor.
	sequenceNumberWrapAfter = math.MaxUint32 - 1024
	sequenceNumberWrapFloor = 1024

	// The token lifetime bounds the server serves (OPC 10000-4 §5.6.2.2:
	// the Server revises the Client's RequestedLifetime into the range it
	// is willing to serve):

	// minSecurityTokenLifetimeMs is the shortest token lifetime the server
	// issues: a shorter one would expire a token before a client can renew
	// at 75 % of its lifetime (OPC 10000-4 §5.6.2.1).
	minSecurityTokenLifetimeMs = uint32(1000) // 1 s

	// maxSecurityTokenLifetimeMs is the longest token lifetime the server
	// issues; it is the lifetime the gopcua client requests by default.
	maxSecurityTokenLifetimeMs = uint32(time.Hour / time.Millisecond) // 1 h
)

type channelKind int

const (
	client channelKind = iota
	server
)

// maxUnfinishedMessages is the per-channel cap on request ids with an
// unfinished message, i.e. buffered intermediate chunks. A conforming
// peer has one unfinished message at a time: OPC 10000-6 §6.7.3.
const maxUnfinishedMessages = 8

// ResponseHandler handles the response of a service request and
// is used by the client.
type ResponseHandler func(ua.Response) error

// MessageBody is the content of a secure channel message sent
// between a client and a server and represents a service
// request or response.
type MessageBody struct {
	RequestID       uint32
	SecureChannelID uint32
	Err             error

	// serviceFault is set when Err is the ServiceResult of a response the
	// server answered on an open channel, as opposed to a transport or
	// decoding error. Such a fault names one request; it is handed to
	// that request's handler and is a channel error only when the status
	// says the channel or the session is gone (see
	// servicefault.ChannelLost).
	serviceFault bool

	body any
}

// isTransportError reports whether Err is an error that names no request:
// the transport Error message carries no request id, and a request id is
// never zero (see nextRequestID), so an error with no id concerns every
// request in flight. A ServiceFault is not one: it is returned instead of
// the response of the single request that drew it (OPC 10000-4 §7.34), so a
// late fault for a request the client has given up on concerns no request
// still waiting.
func (b MessageBody) isTransportError() bool {
	return b.Err != nil && !b.serviceFault && b.RequestID == 0
}

// isChannelError reports whether Err should reach the client's monitor:
// every transport and decoding error does, and a service fault only when
// its status names the channel or the session as gone.
func (b MessageBody) isChannelError() bool {
	if !b.serviceFault {
		return true
	}
	code, ok := b.Err.(ua.StatusCode)
	return !ok || servicefault.ChannelLost(code)
}

// errReadHeaderFailed marks a read failure of the connection itself, as
// opposed to a decoding error on one message: the connection is dead or
// the chunk stream is desynchronized, so every further read can only fail
// again. A locally closed connection never reaches io.EOF - it returns
// "use of closed network connection" forever - so the dispatcher stops on
// this error instead of spinning (OPC 10000-6 §7.1.4: a SecureChannel
// ends with its connection; §7.1.5: report a fatal error once and close).
var errReadHeaderFailed = errors.New("sechan: read header failed")

func (b MessageBody) Request() ua.Request {
	if x, ok := b.body.(ua.Request); ok {
		return x
	}
	return nil
}

func (b MessageBody) Response() ua.Response {
	if x, ok := b.body.(ua.Response); ok {
		return x
	}
	return nil
}

type conditionLocker struct {
	bLock   bool
	lockMu  sync.Mutex
	lockCnd *sync.Cond
}

func newConditionLocker() *conditionLocker {
	c := &conditionLocker{}
	c.lockCnd = sync.NewCond(&c.lockMu)
	return c
}

func (c *conditionLocker) lock() {
	c.lockMu.Lock()
	c.bLock = true
	c.lockMu.Unlock()
}

func (c *conditionLocker) unlock() {
	c.lockMu.Lock()
	c.bLock = false
	c.lockMu.Unlock()
	c.lockCnd.Broadcast()
}

func (c *conditionLocker) waitIfLock() {
	c.lockMu.Lock()
	for c.bLock {
		c.lockCnd.Wait()
	}
	c.lockMu.Unlock()
}

type SecureChannel struct {
	endpointURL string

	// c is the uacp connection
	c *uacp.Conn

	// cfg is the configuration for the secure channel.
	cfg *Config

	// time returns the current time. When not set it defaults to time.Now().
	time func() time.Time

	// writeDeadline sets the write deadline of c. When not set it defaults to
	// c.SetWriteDeadline; tests use it to observe or fail the deadline setup.
	writeDeadline func(time.Time) error

	// closing is channel used to indicate to go routines that the secure channel is closing
	closing      chan struct{}
	disconnected chan struct{}
	// disconnectOnce closes disconnected exactly once (see markDisconnected).
	disconnectOnce sync.Once

	// startDispatcher ensures only one dispatcher is running
	startDispatcher sync.Once

	// requestID is a "global" counter shared between multiple channels and tokens
	requestID   uint32
	requestIDMu sync.Mutex

	// sendSequenceNumber is the SequenceNumber counter of the channel itself:
	// all instances, i.e. all security tokens, draw from it since OPC
	// 10000-6 §6.7.2.4 requires that a SequenceNumber "shall not be reused for
	// any TokenId" and "does not reset when a new TokenId is issued".
	//
	// sendMu makes taking a message's SequenceNumber(s) and writing its
	// chunks to the connection one step per channel: two instances of one
	// channel hold two different instance locks, so without it a send on
	// the old instance and one on the renewed instance could interleave and
	// put a taken-but-lower number on the wire after a higher one, which
	// receivers reject as a gap or a reuse. Senders take it before drawing
	// the first number of a message and hold it until its last chunk is
	// written, never while waiting for a response.
	sendSequenceNumber uint32
	sendMu             sync.Mutex

	// instances maps secure channel IDs to a list to channel states
	instances      map[uint32][]*channelInstance
	activeInstance *channelInstance
	instancesMu    sync.Mutex

	// prevent sending msg when secure channel renewal occurs
	reqLocker  *conditionLocker
	rcvLocker  *conditionLocker
	pendingReq sync.WaitGroup

	// handles maps requestIDs to response channels
	handlers   map[uint32]chan *MessageBody
	handlersMu sync.Mutex

	// chunks buffers the chunks of unfinished messages, keyed by request
	// ID. A buffered chunk holds a copy of its own data. chunkBytes is
	// the body bytes buffered for that request ID. See maxUnfinishedMessages
	// and maxMessageSize for the bounds on both maps.
	chunks     map[uint32][]*MessageChunk
	chunkBytes map[uint32]uint64
	chunksMu   sync.Mutex

	// recvSequence is the SequenceNumber of the last received chunk, whatever
	// TokenId secured it (OPC 10000-6 §6.7.2.4: the SequenceNumber "does not
	// reset when a new TokenId is issued"), so one counter spans token renewals
	// and chunk types alike. recvSequenceSeeded reports whether a first chunk
	// has seeded recvSequence; 0 is a valid SequenceNumber, so it cannot mark
	// the counter unseeded. Only the dispatcher goroutine reads and writes them.
	recvSequence       uint32
	recvSequenceSeeded bool

	// openingInstance is a temporary var that allows the dispatcher know how to handle a open channel request
	// note: we only allow a single "open" request in flight at any point in time. The mutex is held for the entire
	// duration of the "open" request. The pointer is atomic because the
	// dispatcher reads it for every OPN it receives, including one that
	// arrives after open gave up on its request and cleared it.
	openingInstance atomic.Pointer[channelInstance]
	openingMu       sync.Mutex

	// securityTokenID is the TokenId of the security token the server
	// channel issued last. The broker seeds it once per connection and
	// every RENEW takes the next value, since a RENEW issues a new
	// SecurityToken whose TokenId no other token of the channel may
	// carry (OPC 10000-4 §5.6.2.2, OPC 10000-6 §6.7.2.3). Only the
	// goroutine that reads the connection and handles every
	// OpenSecureChannel request reads and writes it, so it needs no
	// lock.
	securityTokenID uint32

	// openingReqID is the RequestID of the OpenSecureChannel request whose
	// response the channel is waiting for, so that readChunk can hand a
	// refused response to the caller waiting in open() (see refuseOPNResponse).
	openingReqID atomic.Uint32

	// opened reports whether the server channel has answered an
	// OpenSecureChannel. openedMu guards openedPolicy and openedMode, the
	// security of the token the channel accepted: the goroutine that
	// receives the channel's messages writes them only once an
	// OpenSecureChannel has passed every check (see
	// handleOpenSecureChannelRequest) — a refused one commits nothing —
	// and HasMessageSecurity reads them from other goroutines, so every
	// access goes through the mutex. A renewal
	// OpenSecureChannel may not change them (OPC 10000-4 §5.6.2.2: RENEW
	// "creates a new SecurityToken for an existing SecureChannel"; a
	// different policy or mode opens a different channel, not a new
	// token for this one). opened itself is used only by the goroutine
	// that receives the channel's messages.
	openedMu     sync.Mutex
	opened       bool
	openedPolicy string
	openedMode   ua.MessageSecurityMode

	// errorCh receive dispatcher errors
	errch chan<- error

	// required for the server channel

	// // secureChannelID is a unique identifier for the SecureChannel assigned by the Server.
	// // If a Server receives a SecureChannelId which it does not recognize it shall return an
	// // appropriate transport layer error.
	// //
	// // When a Server starts the first SecureChannelId used should be a value that is likely to
	// // be unique after each restart. This ensures that a Server restart does not cause
	// // previously connected Clients to accidentally ‘reuse’ SecureChannels that did not belong
	// // to them.
	// secureChannelID uint32

	// // sequenceNumber is a monotonically increasing sequence number assigned by the sender to each
	// // MessageChunk sent over the SecureChannel.
	// sequenceNumber uint32

	// // securityTokenID is a unique identifier for the SecureChannel SecurityToken used to secure the Message.
	// // This identifier is returned by the Server in an OpenSecureChannel response Message.
	// // If a Server receives a TokenId which it does not recognize it shall return an appropriate
	// // transport layer error.
	// securityTokenID uint32

	// kind indicates whether this is a server or a client channel.
	kind channelKind

	closeOnce sync.Once
}

func NewSecureChannel(endpoint string, c *uacp.Conn, cfg *Config, errCh chan<- error) (*SecureChannel, error) {
	return newSecureChannel(endpoint, c, cfg, client, errCh, 0, 0, 0)
}

func NewServerSecureChannel(endpoint string, c *uacp.Conn, cfg *Config, errCh chan<- error, secureChannelID, sequenceNumber, securityTokenID uint32) (*SecureChannel, error) {
	s, err := newSecureChannel(endpoint, c, cfg, server, errCh, secureChannelID, sequenceNumber, securityTokenID)
	if err != nil {
		return nil, err
	}

	if cfg.OfferedSecurityPolicies == nil {
		debug.Printf("uasc %d: Config.OfferedSecurityPolicies is nil: accepting every security policy and mode the channel can decrypt", s.c.ID())
	}

	opening := newChannelInstance(s)
	opening.secureChannelID = secureChannelID
	opening.securityTokenID = securityTokenID
	s.openingInstance.Store(opening)
	s.sendSequenceNumber = sequenceNumber
	s.securityTokenID = securityTokenID

	return s, nil
}

func newSecureChannel(endpoint string, c *uacp.Conn, cfg *Config, kind channelKind, errCh chan<- error, secureChannelID, sequenceNumber, securityTokenID uint32) (*SecureChannel, error) {
	if c == nil {
		return nil, errors.Errorf("no connection")
	}

	if cfg == nil {
		return nil, errors.Errorf("no secure channel config")
	}

	if errCh == nil {
		return nil, errors.Errorf("no error channel")
	}

	switch {
	case cfg.SecurityPolicyURI == ua.SecurityPolicyURINone && cfg.SecurityMode != ua.MessageSecurityModeNone:
		return nil, errors.Errorf("invalid channel config: Security policy '%s' cannot be used with '%s'", cfg.SecurityPolicyURI, cfg.SecurityMode)
	case cfg.SecurityPolicyURI != ua.SecurityPolicyURINone && (cfg.SecurityMode != ua.MessageSecurityModeSignAndEncrypt && cfg.SecurityMode != ua.MessageSecurityModeSign):
		return nil, errors.Errorf("invalid channel config: Security policy '%s' can only be used with '%s' or '%s'", cfg.SecurityPolicyURI, ua.MessageSecurityModeSign, ua.MessageSecurityModeSignAndEncrypt)
	case cfg.SecurityPolicyURI != ua.SecurityPolicyURINone && cfg.LocalKey == nil:
		return nil, errors.Errorf("invalid channel config: Security policy '%s' requires a private key", cfg.SecurityPolicyURI)
	}

	s := &SecureChannel{
		endpointURL: endpoint,
		c:           c,
		cfg:         cfg,
		requestID:   cfg.RequestIDSeed,
		kind:        kind,
		// secureChannelID: secureChannelID,
		// sequenceNumber:  sequenceNumber,
		// securityTokenID: securityTokenID,
		reqLocker:    newConditionLocker(),
		rcvLocker:    newConditionLocker(),
		errch:        errCh,
		closing:      make(chan struct{}),
		disconnected: make(chan struct{}),
		instances:    make(map[uint32][]*channelInstance),
		chunks:       make(map[uint32][]*MessageChunk),
		chunkBytes:   make(map[uint32]uint64),
		handlers:     make(map[uint32]chan *MessageBody),
		// The security HasMessageSecurity reports until an
		// OpenSecureChannel is accepted: the config the channel was
		// created with.
		openedPolicy: cfg.SecurityPolicyURI,
		openedMode:   cfg.SecurityMode,
	}

	return s, nil
}

// markDisconnected closes disconnected once.
func (s *SecureChannel) markDisconnected() {
	s.disconnectOnce.Do(func() { close(s.disconnected) })
}

// Disconnected returns a channel that is closed once the client's receive
// dispatcher has ended or is about to end: the connection is closed or the
// channel was closed. It is closed before the io.EOF that ends the loop is
// reported on the error channel. It is never closed on a server channel,
// which runs no dispatcher.
func (s *SecureChannel) Disconnected() <-chan struct{} {
	return s.disconnected
}

// HasMessageSecurity reports whether the channel's accepted security token was
// opened with message security, i.e. not with SecurityPolicy None and
// MessageSecurityMode None. It reads the accepted token, never an
// OpenSecureChannel still being validated.
func (s *SecureChannel) HasMessageSecurity() bool {
	s.openedMu.Lock()
	defer s.openedMu.Unlock()
	return s.openedPolicy != ua.SecurityPolicyURINone || s.openedMode != ua.MessageSecurityModeNone
}

func (s *SecureChannel) RemoteAddr() net.Addr {
	return s.c.TCPConn.RemoteAddr()
}

func (s *SecureChannel) getActiveChannelInstance() (*channelInstance, error) {
	s.instancesMu.Lock()
	defer s.instancesMu.Unlock()
	if s.activeInstance == nil {
		return nil, errors.Errorf("sechan: secure channel not open.")
	}
	return s.activeInstance, nil
}

func (s *SecureChannel) dispatcher() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	defer s.markDisconnected()

	for {
		select {
		case <-s.closing:
			return
		default:
			msg := s.Receive(ctx)
			if msg.Err == io.EOF {
				// Mark the channel gone before reporting it, so a monitor
				// that drops the report still sees it through Disconnected.
				s.markDisconnected()
			}
			if msg.Err != nil && msg.isChannelError() {
				select {
				case <-s.closing:
					return
				default:
					select {
					case s.errch <- msg.Err:
					default:
					}
				}
			}

			if msg.Err == io.EOF {
				return
			}

			if msg.Err != nil {
				debug.Printf("uasc %d/%d: err: %v", s.c.ID(), msg.RequestID, msg.Err)
			} else {
				debug.Printf("uasc %d/%d: recv %T", s.c.ID(), msg.RequestID, msg.body)
			}

			ch, ok := s.popHandler(msg.RequestID)

			if !ok {
				// The transport Error message carries no request id, so no
				// handler matches it. Fail the requests in flight instead of
				// dropping it, or they wait until the socket closes. Only an
				// error that names no request qualifies: a ServiceFault is the
				// answer to the one request that drew it (OPC 10000-4 §7.34),
				// so a late answer to a request the client has given up on,
				// fault or not, is dropped.
				if msg.isTransportError() {
					debug.Printf("uasc %d/%d: no handler for transport error, failing requests in flight: %v",
						s.c.ID(), msg.RequestID, msg.Err)
					s.failPending(msg.Err)
					// The transport itself failed: every further read
					// fails the same way (see errReadHeaderFailed), so
					// stop now that the monitor has been told and the
					// requests in flight have been failed, instead of
					// spinning on the dead connection.
					if errors.Is(msg.Err, errReadHeaderFailed) {
						return
					}
					continue
				}

				debug.Printf("uasc %d/%d: no handler for %T", s.c.ID(), msg.RequestID, msg.body)
				continue
			}

			// HACK
			if _, ok := msg.Response().(*ua.OpenSecureChannelResponse); ok {
				s.rcvLocker.lock()
			}

			debug.Printf("uasc %d/%d: sending %T to handler", s.c.ID(), msg.RequestID, msg.body)
			select {
			case ch <- msg:
			default:
				// this should never happen since the chan is of size one
				debug.Printf("uasc %d/%d: unexpected state. channel write should always succeed.", s.c.ID(), msg.RequestID)
			}

			s.rcvLocker.waitIfLock()
		}
	}
}

// Receive receives message chunks from the secure channel, decodes and forwards
// them to the registered callback channel, if there is one. Otherwise,
// the message is dropped.
func (s *SecureChannel) Receive(ctx context.Context) *MessageBody {
	for {
		select {
		case <-ctx.Done():
			return &MessageBody{Err: ctx.Err()}

		default:
			chunk, err := s.readChunk()
			if err == io.EOF {
				debug.Printf("uasc %d: readChunk EOF", s.c.ID())
				return &MessageBody{Err: err}
			}

			if err != nil {
				s.answerFailedOpen(err)
				return &MessageBody{Err: err}
			}

			hdr := chunk.Header
			reqID := chunk.SequenceHeader.RequestID

			strdat := string(chunk.Data)
			if strings.Contains(strdat, "CurrentTime") {
				debug.Printf("Requested CurrentTime.")
			}

			msg := &MessageBody{
				RequestID:       reqID,
				SecureChannelID: chunk.MessageHeader.Header.SecureChannelID,
			}

			debug.Printf("uasc %d/%d: recv %s%c with %d bytes", s.c.ID(), reqID, hdr.MessageType, hdr.ChunkType, hdr.MessageSize)

			s.chunksMu.Lock()

			switch hdr.ChunkType {
			case 'A':
				s.deleteChunksLocked(reqID)
				s.chunksMu.Unlock()

				msga := new(MessageAbort)
				if _, err := msga.Decode(chunk.Data); err != nil {
					debug.Printf("uasc %d/%d: invalid MSGA chunk. %s", s.c.ID(), reqID, err)
					msg.Err = ua.StatusBadDecodingError
					return msg
				}

				return &MessageBody{RequestID: reqID, Err: ua.StatusCode(msga.ErrorCode)}

			case 'C':
				// A client only receives chunks for requests it sent
				// (OPC 10000-6 §6.7.2.4); drop the rest.
				if s.kind == client && !s.hasHandler(reqID) {
					debug.Printf("uasc %d/%d: dropping chunk for unknown request id", s.c.ID(), reqID)
					s.chunksMu.Unlock()
					continue
				}

				// Copy the chunk's data: it was decoded from a shared receive buffer.
				chunk.Data = append([]byte(nil), chunk.Data...)

				// Create the per-channel state on first use: a zero-value
				// SecureChannel has nil maps, and writing to a nil map panics.
				if s.chunks == nil {
					s.chunks = make(map[uint32][]*MessageChunk)
				}
				if s.chunkBytes == nil {
					s.chunkBytes = make(map[uint32]uint64)
				}

				// A message's buffered chunks are capped at its negotiated
				// MaxMessageSize of body bytes (OPC 10000-6 §7.1.2.4);
				// see maxMessageSize.
				msgBytes := s.chunkBytes[reqID] + uint64(len(chunk.Data))
				if msgBytes > uint64(s.maxMessageSize()) {
					s.deleteChunksLocked(reqID)
					s.chunksMu.Unlock()
					msg.Err = errors.Errorf("too many chunk bytes for request id %d: %d > %d", reqID, msgBytes, s.maxMessageSize())
					return msg
				}

				// A conforming peer has one unfinished message at a time
				// (§6.7.3, see maxUnfinishedMessages); refuse request ids
				// beyond the cap instead of buffering them.
				if _, ok := s.chunks[reqID]; !ok && len(s.chunks) >= maxUnfinishedMessages {
					n := len(s.chunks) + 1
					s.clearChunksLocked()
					s.chunksMu.Unlock()
					msg.Err = errors.Errorf("too many unfinished messages: %d > %d", n, maxUnfinishedMessages)
					return msg
				}

				s.chunks[reqID] = append(s.chunks[reqID], chunk)
				s.chunkBytes[reqID] = msgBytes
				if n := len(s.chunks[reqID]); uint32(n) > s.c.MaxChunkCount() {
					s.deleteChunksLocked(reqID)
					s.chunksMu.Unlock()
					msg.Err = errors.Errorf("too many chunks: %d > %d", n, s.c.MaxChunkCount())
					return msg
				}
				s.chunksMu.Unlock()
				continue
			}

			// merge chunks
			all := append(s.chunks[reqID], chunk)
			s.deleteChunksLocked(reqID)

			s.chunksMu.Unlock()

			b, err := mergeChunks(all)
			if err != nil {
				msg.Err = err
				return msg
			}

			if uint32(len(b)) > s.maxMessageSize() {
				msg.Err = errors.Errorf("message too large: %d > %d", uint32(len(b)), s.maxMessageSize())
				// An OPN the channel never opened is refused here as
				// anywhere: answer it (see answerFailedOpen), or the peer
				// waits on a connection the server has abandoned.
				if hdr.MessageType == MessageTypeOpenSecureChannel {
					s.answerFailedOpen(msg.Err)
				}
				return msg
			}

			// todo(fs): Why are we talking about ResponseHeaders here?
			// todo(fs): this should apply to both requests and responses

			// since we are not decoding the ResponseHeader separately
			// we need to drop every message that has an error since we
			// cannot get to the RequestHandle in the ResponseHeader.
			// To fix this we must a) decode the ResponseHeader separately
			// and subsequently remove it and the TypeID from all service
			// structs and tests. We also need to add a deadline to all
			// handlers and check them periodically to time them out.
			_, body, err := decodeService(b)
			if err != nil {
				msg.Err = err
				// An OPN whose chunk was valid but whose body is not
				// decodable is a refusal like readChunk's own failures:
				// answer it (see answerFailedOpen, which stays silent for
				// a channel that already opened), or the peer waits on a
				// connection the server has abandoned.
				if hdr.MessageType == MessageTypeOpenSecureChannel {
					s.answerFailedOpen(err)
				}
				return msg
			}

			msg.body = body

			// todo(fs): not sure this is correct
			if req, ok := msg.Request().(*ua.OpenSecureChannelRequest); ok {
				// Only a server handles an OpenSecureChannelRequest. A client
				// that receives one drops it: it is a message it never asked
				// for, and handling it would write into cfg, which on the
				// client belongs to the caller and is reused for every dial.
				if s.kind == client {
					debug.Printf("uasc %d/%d: dropping %T", s.c.ID(), reqID, req)
					return &MessageBody{}
				}
				if err := s.handleOpenSecureChannelRequest(reqID, req); err != nil {
					debug.Printf("uasc %d/%d: handling %T failed: %v", s.c.ID(), reqID, req, err)
					s.answerFailedOpen(err)
					return &MessageBody{Err: err}
				}
				return &MessageBody{}
			}

			// If the service status is not OK then bubble
			// that error up to the caller. It is the caller's answer,
			// and the monitor's only when the status says the channel
			// or the session is gone.
			if resp := msg.Response(); resp != nil {
				hdr := resp.Header()
				if hdr == nil {
					// a response without a ResponseHeader is malformed: there
					// is no ServiceResult to check and no request it can answer.
					msg.Err = errors.Errorf("sechan: %T carries no ResponseHeader: %w", resp, ua.StatusBadDecodingError)
					return msg
				}
				if status := hdr.ServiceResult; status != ua.StatusOK {
					msg.Err = status
					msg.serviceFault = true
					return msg
				}
			}

			return msg
		}
	}
}

// deleteChunksLocked discards the chunks buffered for reqID and releases
// the bytes they hold. The caller must hold chunksMu.
func (s *SecureChannel) deleteChunksLocked(reqID uint32) {
	delete(s.chunks, reqID)
	delete(s.chunkBytes, reqID)
}

// clearChunksLocked discards every buffered chunk of every unfinished
// message. The caller must hold chunksMu.
func (s *SecureChannel) clearChunksLocked() {
	s.chunks = make(map[uint32][]*MessageChunk)
	s.chunkBytes = make(map[uint32]uint64)
}

// maxMessageSize is the byte limit for a single message: the MaxMessageSize
// the connection negotiated, or the uacp default when the peer set none.
// MaxMessageSize is a UInt32 (OPC 10000-6 §7.1.2.4 Table 75), so every
// comparison against it happens in uint32/uint64, never int, which
// overflows to a negative number on 32-bit platforms for 2^31 and above.
func (s *SecureChannel) maxMessageSize() uint32 {
	if n := s.c.MaxMessageSize(); n > 0 {
		return n
	}
	return uacp.DefaultMaxMessageSize
}

// hasHandler reports whether a response handler is registered for reqID,
// i.e. whether the client has a request with that id in flight.
func (s *SecureChannel) hasHandler(reqID uint32) bool {
	s.handlersMu.Lock()
	defer s.handlersMu.Unlock()
	return s.handlers[reqID] != nil
}

func (s *SecureChannel) readChunk() (*MessageChunk, error) {
	// read a full message from the underlying conn.
	b, err := s.c.Receive()
	// A connection closed on our side (see abortPartialMessage) ends like
	// one the peer closed, so the dispatcher marks the channel disconnected
	// before it reports the end. Other transport failures take the
	// errReadHeaderFailed path below.
	if err == io.EOF || errors.Is(err, net.ErrClosed) || (err == nil && len(b) == 0) {
		return nil, io.EOF
	}
	// do not wrap this error since it hides conn error
	var uacperr *uacp.Error
	if errors.As(err, &uacperr) {
		return nil, err
	}
	if err != nil {
		// Wrap with the sentinel so the dispatcher can tell a dead
		// transport from a per-message decoding error, and with %w so
		// errors.Is keeps matching net.ErrClosed and friends.
		debug.Printf("uasc %d: transport read failed: %#v", s.c.ID(), err)
		return nil, fmt.Errorf("%w: %w", errReadHeaderFailed, err)
	}

	const hdrlen = 12 // TODO: move to pkg level const
	if len(b) < hdrlen {
		// uacp only guarantees its eight byte transport header, so a
		// chunk shorter than hdrlen has no secure conversation header
		// (OPC 10000-6 §6.7.2) and cannot be decoded.
		return nil, ua.StatusBadDecodingError
	}
	h := new(Header)
	if _, err := h.Decode(b[:hdrlen]); err != nil {
		return nil, errors.Errorf("sechan: decode header failed: %s", err)
	}

	// decode the other headers
	m := new(MessageChunk)
	if _, err := m.Decode(b); err != nil {
		return nil, errors.Errorf("sechan: decode chunk failed: %s", err)
	}

	var decryptWith *channelInstance

	switch m.MessageType {
	case "OPN":
		// Make sure we have a valid security header
		if m.AsymmetricSecurityHeader == nil {
			return nil, ua.StatusBadDecodingError // todo(dh): check if this is the correct error
		}

		opening := s.openingInstance.Load()
		if opening == nil {
			return nil, errors.Errorf("sechan: invalid state. openingInstance is nil.")
		}

		if s.kind == client {
			// OPC 10000-6 §6.7.4: "The Client shall close the SecureChannel
			// if the Certificate used to sign the response is not the same as
			// the Certificate used to encrypt the request." A response that
			// declares another SecurityPolicyURI — None included — is not
			// signed with that certificate either, and one that declares
			// another SenderCertificate is signed with a key the client never
			// chose to trust. Refuse both before the response is decrypted or
			// used, and never write into cfg: on the client it belongs to the
			// caller, who passes the same config to every dial, so a response
			// must not be able to change the security of later connections.
			if m.SecurityPolicyURI != s.cfg.SecurityPolicyURI {
				return nil, s.refuseOPNResponse(errors.Errorf(
					"sechan: Bad_SecurityChecksFailed: OpenSecureChannel response declares security policy %q, want %q: %w",
					m.SecurityPolicyURI, s.cfg.SecurityPolicyURI, ua.StatusBadSecurityChecksFailed,
				))
			}
			if s.cfg.SecurityPolicyURI != ua.SecurityPolicyURINone &&
				!sameCertificate(m.AsymmetricSecurityHeader.SenderCertificate, s.cfg.RemoteCertificate) {
				return nil, s.refuseOPNResponse(errors.Errorf(
					"sechan: Bad_SecurityChecksFailed: OpenSecureChannel response not signed with the certificate the request was encrypted for: %w",
					ua.StatusBadSecurityChecksFailed,
				))
			}
		} else {
			// A server accepts a SecureChannel only with the SecurityPolicy of
			// one of its endpoints, so refuse the OPN here, before the channel
			// adopts the policy and tries to decrypt with it. SecurityPolicy
			// None is the exception: the discovery services shall not require
			// message security (see server/service_handlers.go for the rule),
			// so a client may always open a None channel for discovery, even
			// when the server offers no None endpoint; the mode that goes with
			// it is checked when the request is handled (see
			// handleOpenSecureChannelRequest), since the SecurityMode sits
			// inside the encrypted request body.
			if s.cfg.OfferedSecurityPolicies != nil {
				if _, ok := s.cfg.OfferedSecurityPolicies[m.SecurityPolicyURI]; !ok && m.SecurityPolicyURI != ua.SecurityPolicyURINone {
					return nil, errors.Errorf("sechan: security policy %s is not one of the policies this server offers: %w", m.SecurityPolicyURI, ua.StatusBadSecurityPolicyRejected)
				}
			}

			// The server learns the client's security policy and certificate
			// from the OPN request, on a config that the server creates fresh
			// per connection.
			s.cfg.SecurityPolicyURI = m.SecurityPolicyURI
			if m.SecurityPolicyURI != ua.SecurityPolicyURINone {
				s.cfg.RemoteCertificate = m.AsymmetricSecurityHeader.SenderCertificate
				// Re-derive the receiver thumbprint from the peer certificate
				// learned in the inbound OPN.
				if len(s.cfg.RemoteCertificate) > 0 {
					s.cfg.Thumbprint = uapolicy.Thumbprint(s.cfg.RemoteCertificate)
				}
				debug.Printf("uasc %d: setting securityPolicy to %s", s.c.ID(), m.SecurityPolicyURI)

				remoteCert, err := uapolicy.ParseCertificate(s.cfg.RemoteCertificate)
				if err != nil {
					return nil, err
				}
				remoteKey, ok := remoteCert.PublicKey.(*rsa.PublicKey)
				if !ok {
					return nil, ua.StatusBadCertificateInvalid
				}
				algo, err := uapolicy.Asymmetric(s.cfg.SecurityPolicyURI, opening.sc.cfg.LocalKey, remoteKey)
				if err != nil {
					return nil, err
				}

				opening.algo = algo
			}
		}

		decryptWith = opening
	case "CLO":
		return nil, io.EOF
	case "MSG":
		// noop
	default:
		return nil, errors.Errorf("sechan: unknown message type: %s", m.MessageType)
	}

	// Decrypt the block and put data back into m.Data
	m.Data, err = s.verifyAndDecrypt(m, b, decryptWith)
	if err != nil {
		return nil, err
	}

	n, err := m.SequenceHeader.Decode(m.Data)
	if err != nil {
		return nil, errors.Errorf("sechan: decode sequence header failed: %s", err)
	}
	m.Data = m.Data[n:]

	// OPC 10000-6 §6.7.7: "After the security validation is complete the
	// receiver shall verify the RequestId and the SequenceNumber."
	if err := s.verifyReceivedSequenceNumber(m.SecureChannelID, m.SequenceHeader.SequenceNumber); err != nil {
		return nil, err
	}

	return m, nil
}

// sameCertificate reports whether two certificate fields carry the same leaf
// certificate, the one that signs (uapolicy.ParseCertificate). A field may
// carry a chain, leaf first, so a peer that sends its chain where the
// endpoint listed only the leaf — or the reverse — still connects, while a
// chain led by another certificate does not.
func sameCertificate(a, b []byte) bool {
	ac, err := uapolicy.ParseCertificate(a)
	if err != nil {
		return false
	}
	bc, err := uapolicy.ParseCertificate(b)
	if err != nil {
		return false
	}
	return ac.Equal(bc)
}

// refuseOPNResponse returns err for an OpenSecureChannel response the client
// refuses and hands it to the handler waiting for that response. A readChunk
// error carries no RequestID, so the dispatcher cannot route it to the
// handler registered for the OpenSecureChannel request and the caller in
// open() would wait for the request timeout instead of seeing the refusal.
// Every other readChunk error still travels only to the monitor's error
// channel (see dispatcher).
func (s *SecureChannel) refuseOPNResponse(err error) error {
	if ch, ok := s.popHandler(s.openingReqID.Load()); ok {
		select {
		case ch <- &MessageBody{Err: err}:
		default:
			// this should never happen since the chan is of size one
			debug.Printf("uasc %d: unexpected state. channel write should always succeed.", s.c.ID())
		}
	}
	return err
}

// verifyAndDecrypt verifies and optionally decrypts a message. if `instance` is given, then it will only use that
// state. Otherwise it will look up states by channel ID and try each.
func (s *SecureChannel) verifyAndDecrypt(m *MessageChunk, b []byte, instance *channelInstance) ([]byte, error) {
	if instance != nil {
		return instance.verifyAndDecrypt(m, b)
	}

	instances := s.getInstancesBySecureChannelID(m.MessageHeader.SecureChannelID)
	if len(instances) == 0 {
		return nil, errors.Errorf("sechan: unable to find instance for SecureChannelID=%d", m.MessageHeader.SecureChannelID)
	}

	var (
		err      error
		verified []byte
	)

	for i := len(instances) - 1; i >= 0; i-- {
		if verified, err = instances[i].verifyAndDecrypt(m, b); err == nil {
			return verified, nil
		}
		debug.Printf("uasc %d: attempting an older channel state...", s.c.ID())
	}

	return nil, err
}

// verifyReceivedSequenceNumber checks the SequenceNumber of a received chunk
// against the previous chunk's, whatever TokenIds secured them: OPC 10000-6
// §6.7.2.4: "A SequenceNumber shall not be reused for any TokenId. The
// SecurityToken lifetime shall be short enough to ensure that this never
// happens; however, if it does the receiver shall treat it as a transport error
// and force a reconnect. The SequenceNumber does not reset when a new TokenId
// is issued and it shall be incremented by exactly one for each MessageChunk
// sent." The first chunk received seeds the counter with whatever number it
// carries (a sender may have started counting before this channel
// connected); every later chunk must carry the last number's successor:
// the previous number plus one, or, once the previous number has passed
// sequenceNumberWrapAfter, any number below sequenceNumberWrapFloor — the
// wrap §6.7.2.4 allows (see sequenceNumberSucceeds).
//
// A violation is reported as an error that wraps Bad_SecurityChecksFailed
// (so errors.Is still matches the bare status) and names the violation,
// Bad_SequenceNumberInvalid, together with the received number and the
// expected one (OPC 10000-6 §6.7.7: "If these checks fail a
// Bad_SecurityChecksFailed error is reported. ... If the SequenceNumber is
// not valid, the receiver shall log a Bad_SequenceNumberInvalid error.").
// It is a channel error, so the dispatcher passes it to the client's monitor,
// which closes the channel and reconnects: the "force a reconnect" of
// §6.7.2.4.
func (s *SecureChannel) verifyReceivedSequenceNumber(secureChannelID, seq uint32) error {
	if !s.recvSequenceSeeded {
		s.recvSequence = seq
		s.recvSequenceSeeded = true
		return nil
	}

	if !sequenceNumberSucceeds(s.recvSequence, seq) {
		if s.recvSequence == math.MaxUint32 {
			// The counter has run past the wrap threshold, so every
			// number below sequenceNumberWrapFloor is a valid
			// successor and the previous number has no successor of
			// its own left (see sequenceNumberSucceeds).
			return errors.Errorf(
				"sechan: Bad_SequenceNumberInvalid: SecureChannelID=%d: got SequenceNumber %d, want any number below %d: %w",
				secureChannelID, seq, sequenceNumberWrapFloor, ua.StatusBadSecurityChecksFailed,
			)
		}
		if s.recvSequence > sequenceNumberWrapAfter {
			return errors.Errorf(
				"sechan: Bad_SequenceNumberInvalid: SecureChannelID=%d: got SequenceNumber %d, want %d or any number below %d: %w",
				secureChannelID, seq, s.recvSequence+1, sequenceNumberWrapFloor, ua.StatusBadSecurityChecksFailed,
			)
		}
		return errors.Errorf(
			"sechan: Bad_SequenceNumberInvalid: SecureChannelID=%d: got SequenceNumber %d, want %d: %w",
			secureChannelID, seq, s.recvSequence+1, ua.StatusBadSecurityChecksFailed,
		)
	}
	s.recvSequence = seq
	return nil
}

// sequenceNumberSucceeds reports whether seq is a valid successor of prev:
// the previous number plus one, or, once prev has passed
// sequenceNumberWrapAfter, any number below sequenceNumberWrapFloor — the
// wrap OPC 10000-6 §6.7.2.4 allows, which also covers a peer that counts to
// MaxUint32 and restarts at 0.
func sequenceNumberSucceeds(prev, seq uint32) bool {
	if prev < math.MaxUint32 && seq == prev+1 {
		return true
	}
	return prev > sequenceNumberWrapAfter && seq < sequenceNumberWrapFloor
}

func (s *SecureChannel) getInstancesBySecureChannelID(id uint32) []*channelInstance {
	s.instancesMu.Lock()
	defer s.instancesMu.Unlock()

	instances := s.instances[id]
	if len(instances) == 0 {
		return nil
	}

	// return a copy of the slice in case a renewal is triggered
	cpy := make([]*channelInstance, len(instances))
	copy(cpy, instances)

	return cpy
}

func (s *SecureChannel) LocalEndpoint() string {
	return s.endpointURL
}

func (s *SecureChannel) Open(ctx context.Context) error {
	return s.open(ctx, nil, ua.SecurityTokenRequestTypeIssue)
}

func (s *SecureChannel) open(ctx context.Context, instance *channelInstance, requestType ua.SecurityTokenRequestType) error {
	debug.Printf("sc.open")
	defer s.rcvLocker.unlock()

	s.openingMu.Lock()
	defer s.openingMu.Unlock()

	if s.openingInstance.Load() != nil {
		return errors.Errorf("sechan: invalid state. openingInstance must be nil when opening a new secure channel.")
	}

	var (
		err       error
		localKey  *rsa.PrivateKey
		remoteKey *rsa.PublicKey
	)

	s.startDispatcher.Do(func() {
		go s.dispatcher()
	})

	// Set the encryption methods to Asymmetric with the appropriate
	// public keys.  OpenSecureChannel is always encrypted with the
	// asymmetric algorithms.
	// The default value of the encryption algorithm method is the
	// SecurityModeNone so no additional work is required for that case
	if s.cfg.SecurityMode != ua.MessageSecurityModeNone {
		localKey = s.cfg.LocalKey
		// todo(dh): move this into the uapolicy package proper or
		// adjust the Asymmetric method to receive a certificate instead
		remoteCert, err := uapolicy.ParseCertificate(s.cfg.RemoteCertificate)
		if err != nil {
			return err
		}
		var ok bool
		if remoteKey, ok = remoteCert.PublicKey.(*rsa.PublicKey); !ok {
			return ua.StatusBadCertificateInvalid
		}
	}

	algo, err := uapolicy.Asymmetric(s.cfg.SecurityPolicyURI, localKey, remoteKey)
	if err != nil {
		return err
	}

	// Build the instance before the dispatcher can see it.
	opening := newChannelInstance(s)
	if requestType == ua.SecurityTokenRequestTypeRenew {
		// The SequenceNumber does not reset for a new TokenId (OPC 10000-6
		// §6.7.2.4); both instances keep drawing from the channel's counter
		// so there is nothing to hand over here.
		opening.secureChannelID = instance.secureChannelID
	}
	opening.algo = algo
	opening.SetMaximumBodySize(int(s.c.SendBufSize()))
	s.openingInstance.Store(opening)

	// trigger cleanup after we are all done
	defer func() {
		if opening.state != channelActive {
			debug.Printf("uasc %d: failed to open a new secure channel", s.c.ID())
		}
		s.openingInstance.Store(nil)
	}()

	reqID := s.nextRequestID()
	s.openingReqID.Store(reqID)

	localNonce, err := clientNonce(s.cfg, algo)
	if err != nil {
		return err
	}

	req := &ua.OpenSecureChannelRequest{
		ClientProtocolVersion: 0,
		RequestType:           requestType,
		SecurityMode:          s.cfg.SecurityMode,
		ClientNonce:           localNonce,
		RequestedLifetime:     s.cfg.Lifetime,
	}

	return s.sendRequestWithTimeout(ctx, req, reqID, opening, nil, s.cfg.RequestTimeout, func(v ua.Response) error {
		debug.Printf("OpenSecureChannelResponse handler")
		resp, ok := v.(*ua.OpenSecureChannelResponse)
		if !ok {
			return errors.Errorf("got %T, want OpenSecureChannelResponse", v)
		}
		return s.handleOpenSecureChannelResponse(resp, requestType, localNonce, opening)
	})
}

// nonEmptyNonceLength is the length of the ClientNonce that
// Config.ForceNonEmptyNonce sends. It is the minimum length below which a
// Server shall return Bad_NonceInvalid (OPC 10000-4 §5.6.2.3).
const nonEmptyNonceLength = 32

// clientNonce returns the ClientNonce for an OpenSecureChannel request.
func clientNonce(cfg *Config, algo *uapolicy.EncryptionAlgorithm) ([]byte, error) {
	nonce, err := algo.MakeNonce()
	if err != nil {
		return nil, err
	}
	if len(nonce) > 0 || !cfg.ForceNonEmptyNonce {
		return nonce, nil
	}
	nonce = make([]byte, nonEmptyNonceLength)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return nonce, nil
}

func (s *SecureChannel) handleOpenSecureChannelResponse(resp *ua.OpenSecureChannelResponse, requestType ua.SecurityTokenRequestType, localNonce []byte, instance *channelInstance) (err error) {
	debug.Printf("sc.handleOpenSecureChannelResponse")

	// The security token secures every later message, so a response that
	// carries none is malformed: refuse it instead of reading the field.
	if resp == nil || resp.SecurityToken == nil {
		return errors.Errorf("sechan: OpenSecureChannelResponse carries no security token: %w", ua.StatusBadDecodingError)
	}

	// A RENEW is for the existing SecureChannel (OPC 10000-4 §5.6.2),
	// so the response carries its own ChannelID.
	if requestType == ua.SecurityTokenRequestTypeRenew && resp.SecurityToken.ChannelID != instance.secureChannelID {
		return errors.Errorf(
			"sechan: renewal of SecureChannelID=%d answered with ChannelID=%d: %w",
			instance.secureChannelID, resp.SecurityToken.ChannelID, ua.StatusBadSecureChannelIDInvalid,
		)
	}

	instance.state = channelActive
	instance.secureChannelID = resp.SecurityToken.ChannelID
	instance.securityTokenID = resp.SecurityToken.TokenID
	instance.createdAt = resp.SecurityToken.CreatedAt
	instance.revisedLifetime = time.Millisecond * time.Duration(resp.SecurityToken.RevisedLifetime)

	// allow the client to specify a lifetime that is smaller
	if int64(s.cfg.Lifetime) < int64(instance.revisedLifetime/time.Millisecond) {
		instance.revisedLifetime = time.Millisecond * time.Duration(s.cfg.Lifetime)
	}

	if instance.algo, err = uapolicy.Symmetric(s.cfg.SecurityPolicyURI, localNonce, resp.ServerNonce); err != nil {
		return err
	}

	instance.SetMaximumBodySize(int(s.c.SendBufSize()))

	// The channel is open; commit the negotiated security the getters
	// report (see the opened fields).
	s.openedMu.Lock()
	s.openedPolicy = s.cfg.SecurityPolicyURI
	s.openedMode = s.cfg.SecurityMode
	s.openedMu.Unlock()

	s.instancesMu.Lock()
	defer s.instancesMu.Unlock()

	s.instances[resp.SecurityToken.ChannelID] = append(
		s.instances[resp.SecurityToken.ChannelID],
		instance,
	)

	s.activeInstance = instance

	debug.Printf("uasc %d: received security token. channelID=%d tokenID=%d createdAt=%s lifetime=%s", s.c.ID(), instance.secureChannelID, instance.securityTokenID, instance.createdAt.Format(time.RFC3339), instance.revisedLifetime)

	// depending on whether the channel is used in a client
	// or a server we need to trigger different behavior.
	// client channels trigger token renewals and need to cleanup old
	// channel crypto configs. server channels only need to do the
	// channel cleanup.
	switch s.kind {
	case client:
		go s.scheduleRenewal(instance)
		go s.scheduleExpiration(instance)

	case server:
		go s.scheduleExpiration(instance)
	}

	return
}

// answerFailedOpen answers a server channel's failed OpenSecureChannel
// the only way the transport offers a channel that never opened: the
// UACP Error message, then the connection's close (OPC 10000-6
// §7.1.2.5), so the client sees the refusal instead of waiting on a
// connection the server has abandoned. It does nothing for a client
// channel, and for a server channel that already holds an active
// instance - a failed renewal OPN keeps the behaviour it always had.
// A peer's own Error message, which readChunk passes through, is not
// answered with a second Error message (§7.1.2.5); the connection
// closes alone. err keeps flowing to the caller either way.
func (s *SecureChannel) answerFailedOpen(err error) {
	if s.kind != server || s.hasActiveInstance() {
		return
	}
	var peerErr *uacp.Error
	if errors.As(err, &peerErr) {
		s.c.Close()
		return
	}
	code := ua.StatusBadTCPInternalError
	var status ua.StatusCode
	if errors.As(err, &status) {
		code = status
	}
	s.c.SendError(code)
	s.c.Close()
}

// hasActiveInstance reports whether the channel has completed an
// OpenSecureChannel and holds the instance it opened.
func (s *SecureChannel) hasActiveInstance() bool {
	s.instancesMu.Lock()
	defer s.instancesMu.Unlock()
	return s.activeInstance != nil
}

// handleOpenSecureChannelRequest answers an OpenSecureChannel request.
func (s *SecureChannel) handleOpenSecureChannelRequest(reqID uint32, svc ua.Request) error {
	debug.Printf("handleOpenSecureChannelRequest: Got OPN Request\n")

	req, ok := svc.(*ua.OpenSecureChannelRequest)
	if !ok {
		debug.Printf("Expected OpenSecureChannel Request, got %T\n", svc)
	}

	// Part 6.7.4: https://reference.opcfoundation.org/Core/Part6/v105/docs/6.7.4
	// todo(fs): check that ClientProtocolVersion matches HELLO.Version
	// todo(fs): respond with Bad_ProtocolVersionUnsupported if they don't match
	// todo(fs): also make sure that ServerProtocolVersion in the response is the
	// todo(fs): the same as ACK.Version. Return the error if we don't support
	// todo(fs): the client protocol version.
	// todo(fs): how do we get the HELLO.Version here?
	// if hello.Version != req.ClientProtocolVersion || req.ClientProtocolVersion != 0 {
	if req.ClientProtocolVersion != 0 {
		return ua.StatusBadProtocolVersionUnsupported
	}

	// OPC 10000-6 §6.7.4: "The AuthenticationToken in the
	// RequestHeader shall be set to null." A client that reconnects
	// while its session is live may send the session's token anyway,
	// but the server does not use the token in this service, so it
	// accepts any value rather than refuse the channel.

	// The server revises the requested token lifetime into the range it
	// serves (OPC 10000-4 §5.6.2.2): the token handed back lives as long as
	// RevisedLifetime says, so echoing a request of 0 ms or a few ms
	// verbatim would expire the token the moment it is issued and leave
	// the channel refusing every message under it. A request inside the
	// range is kept unchanged.
	revisedLifetime := req.RequestedLifetime
	switch {
	case revisedLifetime < minSecurityTokenLifetimeMs:
		revisedLifetime = minSecurityTokenLifetimeMs
	case revisedLifetime > maxSecurityTokenLifetimeMs:
		revisedLifetime = maxSecurityTokenLifetimeMs
	}

	// A server accepts a SecureChannel only with the SecurityMode of one
	// of its endpoints. The policy was already checked when the OPN chunk
	// was read (see readChunk); this is where the mode, which sits inside
	// the encrypted request body, is checked. A renewal cannot change the
	// security of the open channel either.
	//
	// SecurityPolicy None with SecurityMode None is the exception: a
	// server answers an OPN with this pair even when it offers no None
	// endpoint, because the discovery services shall not require message
	// security (see server/service_handlers.go for the rule), and then
	// restricts the channel to the discovery services. SecurityPolicy
	// None pairs with no mode but None, so anything else on that policy
	// is refused.
	if s.cfg.OfferedSecurityPolicies != nil {
		if !s.securityModeOffered(s.cfg.SecurityPolicyURI, req.SecurityMode) &&
			!(s.cfg.SecurityPolicyURI == ua.SecurityPolicyURINone && req.SecurityMode == ua.MessageSecurityModeNone) {
			return ua.StatusBadSecurityModeRejected
		}
	}
	if s.opened {
		if s.cfg.SecurityPolicyURI != s.openedPolicy {
			return ua.StatusBadSecurityPolicyRejected
		}
		if req.SecurityMode != s.openedMode {
			return ua.StatusBadSecurityModeRejected
		}
	}

	s.cfg.Lifetime = req.RequestedLifetime

	s.cfg.Lifetime = revisedLifetime
	s.cfg.SecurityMode = req.SecurityMode

	// I had to do the encryption setup in the chunk decoding logic because you have to
	// decrypt the thing before you even know you have an open message.
	// so this is redundant.
	var (
		localKey  *rsa.PrivateKey
		remoteKey *rsa.PublicKey
	)

	// Set the encryption methods to Asymmetric with the appropriate
	// public keys.  OpenSecureChannel is always encrypted with the
	// asymmetric algorithms.
	// The default value of the encryption algorithm method is the
	// SecurityModeNone so no additional work is required for that case
	if s.cfg.SecurityMode != ua.MessageSecurityModeNone {
		localKey = s.cfg.LocalKey
		// todo(dh): move this into the uapolicy package proper or
		// adjust the Asymmetric method to receive a certificate instead
		remoteCert, err := uapolicy.ParseCertificate(s.cfg.RemoteCertificate)
		if err != nil {
			return err
		}
		var cok bool
		if remoteKey, cok = remoteCert.PublicKey.(*rsa.PublicKey); !cok {
			return ua.StatusBadCertificateInvalid
		}
	}

	algo, err := uapolicy.Asymmetric(s.cfg.SecurityPolicyURI, localKey, remoteKey)
	if err != nil {
		return err
	}

	// The token gets its own instance: s.openingInstance is only the OPN
	// vehicle, whose algo readChunk re-derives on every secure OPN, so a token's
	// keys must not live in it. A RENEW issues a new SecurityToken
	// (OPC 10000-4 §5.6.2.2) whose TokenId no other token of the channel
	// carries (OPC 10000-6 §6.7.2.3), while the previous instance stays
	// behind with its keys: messages secured with the old token keep
	// arriving until it expires (OPC 10000-6 §6.7.4).
	instance := newChannelInstance(s)
	instance.secureChannelID = s.openingInstance.Load().secureChannelID
	if req.RequestType == ua.SecurityTokenRequestTypeRenew {
		s.securityTokenID++
	}
	instance.securityTokenID = s.securityTokenID
	instance.algo = algo
	instance.sc.requestID = req.RequestHeader.RequestHandle // todo(fs): is this correct?

	createdAt := s.timeNow()
	nonce := make([]byte, instance.algo.NonceLength())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	resp := &ua.OpenSecureChannelResponse{
		ResponseHeader: &ua.ResponseHeader{
			Timestamp:          createdAt,
			RequestHandle:      req.RequestHeader.RequestHandle,
			ServiceDiagnostics: &ua.DiagnosticInfo{},
			StringTable:        []string{},
			AdditionalHeader:   ua.NewExtensionObject(nil),
		},
		ServerProtocolVersion: 0,
		SecurityToken: &ua.ChannelSecurityToken{
			ChannelID:       instance.secureChannelID,
			TokenID:         instance.securityTokenID,
			CreatedAt:       createdAt,
			RevisedLifetime: revisedLifetime,
		},
		ServerNonce: nonce,
	}

	ctx := context.Background() // todo(fs): fixme
	if err := s.sendResponseWithContext(ctx, instance, reqID, resp); err != nil {
		return err
	}

	instance.algo, err = uapolicy.Symmetric(s.cfg.SecurityPolicyURI, nonce, req.ClientNonce)
	if err != nil {
		return err
	}
	instance.SetMaximumBodySize(int(s.c.SendBufSize()))

	instance.state = channelActive // todo(fs): is this correct?
	// s.setState(secureChannelOpen)
	instance.createdAt = createdAt
	instance.revisedLifetime = time.Millisecond * time.Duration(revisedLifetime)

	s.instancesMu.Lock()
	s.instances[instance.secureChannelID] = append(
		s.instances[instance.secureChannelID],
		instance,
	)
	s.activeInstance = instance
	s.instancesMu.Unlock()

	// Every token expires: its instance is dropped once its lifetime
	// and grace window pass, so a channel that renews keeps exactly its
	// live tokens and the bucket stays bounded.
	go s.scheduleExpiration(instance)

	// The channel is open. Commit the security the getters report only
	// now that every check has passed, so a request handled while a
	// later OpenSecureChannel is being refused still sees the security
	// of the accepted token; a renewal of it must keep this security
	// (see the opened fields).
	s.opened = true
	s.openedMu.Lock()
	s.openedPolicy = s.cfg.SecurityPolicyURI
	s.openedMode = req.SecurityMode
	s.openedMu.Unlock()

	return nil
}

// securityModeOffered reports whether the server offers the security mode
// with the policy on one of its endpoints.
func (s *SecureChannel) securityModeOffered(policyURI string, mode ua.MessageSecurityMode) bool {
	for _, m := range s.cfg.OfferedSecurityPolicies[policyURI] {
		if m == mode {
			return true
		}
	}
	return false
}

func (s *SecureChannel) scheduleRenewal(instance *channelInstance) {
	// https://reference.opcfoundation.org/v104/Core/docs/Part4/5.5.2/#5.5.2.1
	// Clients should request a new SecurityToken after 75 % of its lifetime has elapsed. This should ensure that
	// clients will receive the new SecurityToken before the old one actually expire
	const renewAfter = 0.75
	when := time.Duration(float64(instance.revisedLifetime) * renewAfter)

	debug.Printf("uasc %d: security token is refreshed at %s (%s). channelID=%d tokenID=%d", s.c.ID(), time.Now().UTC().Add(when).Format(time.RFC3339), when, instance.secureChannelID, instance.securityTokenID)

	t := time.NewTimer(when)
	defer t.Stop()

	select {
	case <-s.closing:
		return
	case <-t.C:
	}

	if err := s.renew(instance); err != nil {
		// A failed renewal leaves the channel running on a token that
		// will expire and whose chunks the server will then refuse (OPC
		// 10000-6 §6.7.4, OPC 10000-4 §5.6.2), so the owner must hear of
		// the failure and reconnect. A failure observed while the channel
		// is closing is not reported: the owner is already taking the
		// channel down.
		err = errors.Errorf("sechan: security token renewal failed: %w", err)
		select {
		case <-s.closing:
		default:
			select {
			case s.errch <- err:
			default:
			}
		}
	}
}

func (s *SecureChannel) renew(instance *channelInstance) error {
	// lock ensure no one else renews this at the same time
	s.reqLocker.lock()
	defer s.reqLocker.unlock()
	s.pendingReq.Wait()
	instance.Lock()
	defer instance.Unlock()

	return s.open(context.Background(), instance, ua.SecurityTokenRequestTypeRenew)
}

func (s *SecureChannel) scheduleExpiration(instance *channelInstance) {
	// https://reference.opcfoundation.org/v104/Core/docs/Part4/5.5.2/#5.5.2.1
	// Clients should accept Messages secured by an expired SecurityToken for up to 25 % of the token lifetime.
	const expireAfter = 1.25
	when := time.Duration(float64(instance.revisedLifetime) * expireAfter)

	debug.Printf("uasc %d: security token expires at %s (%s). channelID=%d tokenID=%d", s.c.ID(), time.Now().UTC().Add(when).Format(time.RFC3339), when, instance.secureChannelID, instance.securityTokenID)

	t := time.NewTimer(when)
	defer t.Stop()

	select {
	case <-s.closing:
		return
	case <-t.C:
	}

	// An expired instance that is still the active one is the last token
	// the channel has: every OPN installs its instance as the active one,
	// so a newer token would have replaced it. Without a live token the
	// channel can no longer be used, and a server that keeps it open
	// answers with a token it no longer accepts messages for. The Server
	// shall instead close the SecureChannel (OPC 10000-4 §5.5.2.1), the
	// §5.5.5 close Close() performs: a CloseSecureChannel message - one
	// the client still accepts inside this token's grace window (§5.6.2.1)
	// - and the teardown of the channel itself.
	s.instancesMu.Lock()
	wasActive := s.activeInstance == instance

	// Instances are keyed by the secure channel id, the same key the
	// chunk dispatch uses to look them up: a token is valid for its
	// channel until it expires (OPC 10000-4 §5.5.2, OPC 10000-6 §6.7.2.4),
	// so expiring one must remove it from the bucket its chunks are
	// found under. Only the expiring instance itself is dropped, compared
	// by identity rather than by token id: a peer that hands two tokens
	// of one channel the same TokenId must not lose the live one together
	// with the expired one.
	oldInstances := s.instances[instance.secureChannelID]

	s.instances[instance.secureChannelID] = []*channelInstance{}

	for _, oldInstance := range oldInstances {
		if oldInstance == instance {
			continue
		}
		s.instances[instance.secureChannelID] = append(
			s.instances[instance.secureChannelID],
			oldInstance,
		)
	}
	s.instancesMu.Unlock()

	// Close() takes the instance lock and sends the CloseSecureChannel
	// message, so it must not run under instancesMu; on a server channel
	// the broker reads the connection, so the teardown reaches its read
	// loop at its next return. A client channel keeps its own expiry-only
	// behavior: its reconnect machinery owns its teardown.
	if wasActive && s.kind == server {
		_ = s.Close()
	}
}

func (s *SecureChannel) sendRequestWithTimeout(
	ctx context.Context,
	req ua.Request,
	reqID uint32,
	instance *channelInstance,
	authToken *ua.NodeID,
	timeout time.Duration,
	h ResponseHandler) error {

	s.pendingReq.Add(1)
	respRequired := h != nil

	ch, err := s.sendAsyncWithTimeout(ctx, req, reqID, instance, authToken, respRequired, timeout)
	s.pendingReq.Done()
	// sendAsyncWithTimeout drops a handler it registered when it returns
	// an error.
	if err != nil {
		return err
	}

	if !respRequired {
		return nil
	}

	// `+ timeoutLeniency` to give the server a chance to respond to TimeoutHint
	timer := time.NewTimer(timeout + timeoutLeniency)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		s.popHandler(reqID)
		return ctx.Err()
	case <-s.disconnected:
		// The dispatcher hands over an answer before it ends, so an
		// answer that is already here wins over the disconnect.
		select {
		case msg := <-ch:
			return handleResponse(msg, h)
		default:
		}
		s.popHandler(reqID)
		return io.EOF
	case msg := <-ch:
		return handleResponse(msg, h)
	case <-timer.C:
		s.popHandler(reqID)
		return ua.StatusBadTimeout
	}
}

// handleResponse passes msg's response to h and returns msg's error, which
// takes precedence over h's.
func handleResponse(msg *MessageBody, h ResponseHandler) error {
	if msg.Err != nil {
		if msg.Response() != nil {
			_ = h(msg.Response())
		}
		return msg.Err
	}
	return h(msg.Response())
}

// failPending sends err to every request waiting for a reply and removes
// their handlers.
func (s *SecureChannel) failPending(err error) {
	s.handlersMu.Lock()
	pending := make([]chan *MessageBody, 0, len(s.handlers))
	for reqID, ch := range s.handlers {
		pending = append(pending, ch)
		delete(s.handlers, reqID)
	}
	s.handlersMu.Unlock()

	for _, ch := range pending {
		select {
		case ch <- &MessageBody{Err: err}:
		default:
		}
	}
}

func (s *SecureChannel) popHandler(reqID uint32) (chan *MessageBody, bool) {
	s.handlersMu.Lock()
	defer s.handlersMu.Unlock()

	ch, ok := s.handlers[reqID]
	if ok {
		delete(s.handlers, reqID)
	}
	return ch, ok
}

func (s *SecureChannel) Renew(ctx context.Context) error {
	instance, err := s.getActiveChannelInstance()
	if err != nil {
		return err
	}

	return s.renew(instance)
}

func (s *SecureChannel) SendRequest(ctx context.Context, req ua.Request, authToken *ua.NodeID, h ResponseHandler) error {
	// SendRequest sends the service request and calls h with the response.
	return s.SendRequestWithTimeout(ctx, req, authToken, s.cfg.RequestTimeout, h)
}

func (s *SecureChannel) SendRequestWithTimeout(ctx context.Context, req ua.Request, authToken *ua.NodeID, timeout time.Duration, h ResponseHandler) error {
	s.reqLocker.waitIfLock()
	active, err := s.getActiveChannelInstance()
	if err != nil {
		return err
	}

	return s.sendRequestWithTimeout(ctx, req, s.nextRequestID(), active, authToken, timeout, h)
}

// sendAsyncWithTimeout writes a request and returns the channel its
// response arrives on. When the send fails, the request's handler is
// removed again and the SequenceNumber is put back unless a byte reached
// the socket. When it fails with only part of the message on the wire,
// the connection is closed (see abortPartialMessage).
func (s *SecureChannel) sendAsyncWithTimeout(
	ctx context.Context,
	req ua.Request,
	reqID uint32,
	instance *channelInstance,
	authToken *ua.NodeID,
	respRequired bool,
	timeout time.Duration,
) (resp <-chan *MessageBody, err error) {
	// A context that is already done must not draw a SequenceNumber or
	// register a handler. OPC 10000-6 §6.7.2.4: the number "shall be
	// incremented by exactly one for each MessageChunk sent".
	if err = ctx.Err(); err != nil {
		return nil, err
	}

	instance.Lock()
	defer instance.Unlock()

	// Hold the channel's send lock from drawing the message's first
	// SequenceNumber until its last chunk is on the wire, so chunks reach
	// the connection in the order their numbers were assigned (see sendMu).
	s.sendMu.Lock()
	defer s.sendMu.Unlock()

	// A cancel that arrived while this send waited for the locks must
	// not draw a SequenceNumber either.
	if err = ctx.Err(); err != nil {
		return nil, err
	}

	// newRequestMessage draws the first SequenceNumber before the body is
	// encoded. sendMu is held for the whole send, so nothing else can move
	// the counter. Put it back on error only if no byte of the first chunk
	// reached the socket.
	seq := s.sendSequenceNumber
	var wrote bool
	var registered bool
	// The peer waits for the rest of a message it has seen part of: after
	// a chunk cut off mid-write it reads the next message's bytes as the
	// rest of the chunk, after whole chunks it keeps an unfinished
	// message. So a failure after the first byte and before the last
	// chunk is complete closes the connection.
	var sent, total int
	defer func() {
		if err != nil && !wrote {
			s.sendSequenceNumber = seq
		}
		if err != nil && wrote && sent < total {
			s.abortPartialMessage(reqID, err)
		}
		// Whoever pops a handler owns its channel and may close it: the
		// dispatcher and failPending only send to channels they popped.
		if err != nil && registered {
			if ch, ok := s.popHandler(reqID); ok {
				close(ch)
			}
		}
	}()

	m, err := instance.newRequestMessage(req, reqID, authToken, timeout)
	if err != nil {
		return nil, err
	}

	if respRequired {
		// register the handler if a callback was passed
		ch := make(chan *MessageBody, 1)

		s.handlersMu.Lock()

		if s.handlers[reqID] != nil {
			s.handlersMu.Unlock()
			return nil, errors.Errorf("error: duplicate handler registration for request id %d", reqID)
		}

		s.handlers[reqID] = ch
		s.handlersMu.Unlock()
		resp = ch
		registered = true
	}

	chunks, err := m.EncodeChunks(instance.maxBodySize)
	if err != nil {
		return nil, err
	}
	if err = s.checkSendLimits(m, chunks, ua.StatusBadRequestTooLarge); err != nil {
		return nil, err
	}
	total = len(chunks)

	// ctx is checked only on the first chunk, before it is written. A
	// cancel there is an error and the defer puts the counter back.
	// After a byte of the first chunk has reached the socket,
	// cancellation does not stop the loop. A sign or write error still
	// returns; the counter is restored only if no byte of the first
	// chunk reached the socket.
	for i, chunk := range chunks {
		if i == 0 {
			if err = ctx.Err(); err != nil {
				return nil, err
			}
		}
		if i > 0 { // fix sequence number on subsequent chunks
			number := instance.nextSequenceNumber()
			binary.LittleEndian.PutUint32(chunk[16:], uint32(number))
		}

		chunk, err = instance.signAndEncrypt(m, chunk)
		if err != nil {
			return nil, err
		}

		// Each chunk gets the service timeout, but never past the
		// caller's own deadline.
		deadline := s.timeNow().Add(timeout)
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
		if err = s.setWriteDeadline(deadline); err != nil {
			return nil, err
		}

		// A short write that returns an error has still put bytes on the
		// socket, so the SequenceNumber is spent. Record that before
		// checking err.
		var n int
		n, err = s.c.Write(chunk)
		if n > 0 {
			wrote = true
		}
		clearErr := s.setWriteDeadline(time.Time{})
		if err != nil {
			return nil, err
		}
		if n != len(chunk) {
			return nil, io.ErrShortWrite
		}
		sent++
		// After the last chunk the request is on the wire, and the answer
		// can already have closed the connection: the client closes a
		// channel whose answer it cannot decode. The answer, or the
		// disconnect, then reaches the caller through resp.
		lastChunk := i == len(chunks)-1
		if clearErr != nil && !(lastChunk && errors.Is(clearErr, net.ErrClosed)) {
			return nil, clearErr
		}

		instance.bytesSent.Add(uint64(n))
		atomic.AddUint32(&instance.messagesSent, 1)

		debug.Printf("uasc %d/%d: send %T with %d bytes", s.c.ID(), reqID, req, len(chunk))
	}

	return resp, nil
}

// symmetricChunkOverhead is the size of the headers in front of the body of a
// symmetric chunk: message header (12), security header (4) and sequence
// header (8).
const symmetricChunkOverhead = 24

// checkSendLimits reports tooLarge if the encoded message exceeds the
// MaxMessageSize or MaxChunkCount the peer announced in its Acknowledge, so
// that an oversized message is refused before any chunk is written instead of
// making the peer close the connection (OPC 10000-6 §7.1.2.4). A limit of
// zero means the peer set none. The message size counts the unencrypted body.
func (s *SecureChannel) checkSendLimits(m *Message, chunks [][]byte, tooLarge ua.StatusCode) error {
	if n := s.c.MaxChunkCount(); n > 0 && uint64(len(chunks)) > uint64(n) {
		return tooLarge
	}
	if n := s.c.MaxMessageSize(); n > 0 {
		var size uint64
		for _, c := range chunks {
			size += uint64(len(c))
		}
		if m.Header.MessageType != "OPN" {
			size -= uint64(len(chunks)) * symmetricChunkOverhead
		}
		if size > uint64(n) {
			return tooLarge
		}
	}
	return nil
}

// writeMessageChunks encodes m and writes its chunks. seq is the sequence
// counter before newMessage drew m's first number; it is put back when the
// send fails before any byte reached the connection, so the next message
// does not leave a gap the peer refuses. The caller must hold sendMu.
func (s *SecureChannel) writeMessageChunks(ctx context.Context, instance *channelInstance, reqID uint32, seq uint32, m *Message, body any) (int, error) {
	// Large service payloads may exceed a single UASC message body. Encode the
	// full logical message up front, then stream each chunk in sequence while the
	// caller holds the channel-instance lock.
	//
	// TODO: enforce the limits the client announced in its Hello here and abort
	// with Bad_ResponseTooLarge instead of writing an over-limit chunk stream.
	// The Conn of a server holds the server's own Acknowledge, so the limits
	// the client announced are not available here yet. Requests are checked in
	// sendAsyncWithTimeout (OPC UA Part 6 §6.7.2; cf. open62541
	// adjustCheckMessageLimitsSym, .NET MessageLimitsExceeded).
	var bytesSent int
	// See sendAsyncWithTimeout: a message cut off on the wire breaks the
	// framing of the connection.
	fail := func(written bool, err error) (int, error) {
		if written {
			s.abortPartialMessage(reqID, err)
		} else {
			s.sendSequenceNumber = seq
		}
		return bytesSent, err
	}

	chunks, err := m.EncodeChunks(instance.maxBodySize)
	if err != nil {
		return fail(false, err)
	}

	for i, chunk := range chunks {
		select {
		case <-ctx.Done():
			return fail(i > 0, ctx.Err())
		default:
		}

		if i > 0 {
			// newMessage assigned the first sequence number when the message header
			// was created, and EncodeChunks copies it into every chunk. Each chunk
			// after the first must advance it before signing so the on-wire sequence
			// remains monotonic.
			number := instance.nextSequenceNumber()
			binary.LittleEndian.PutUint32(chunk[16:], uint32(number))
		}

		// Sign and encrypt after the final chunk bytes are in place, since the
		// security footer covers the whole encoded chunk.
		chunk, err = instance.signAndEncrypt(m, chunk)
		if err != nil {
			return fail(i > 0, err)
		}

		// UASC writes are expected to flush complete chunks. Treat short writes as
		// a hard error instead of silently truncating the response stream.
		n, err := s.c.Write(chunk)
		if err != nil {
			return fail(i > 0 || n > 0, err)
		}
		if len(chunk) != n {
			return fail(true, errors.Errorf("uasc: incomplete message %T sent len=%d sent=%d", body, len(chunk), n))
		}

		bytesSent += n
		instance.bytesSent.Add(uint64(n))
		atomic.AddUint32(&instance.messagesSent, 1)
	}

	debug.Printf("uasc %d/%d: send %T with %d bytes in %d chunks", s.c.ID(), reqID, body, bytesSent, len(chunks))

	return bytesSent, nil
}

func (s *SecureChannel) SendResponseWithContext(ctx context.Context, reqID uint32, resp ua.Response) error {
	return s.sendResponseWithContext(ctx, nil, reqID, resp)
}

func (s *SecureChannel) SendMsgWithContext(ctx context.Context, instance *channelInstance, reqID uint32, resp any) error {
	typeID := ua.ServiceTypeID(resp)
	if typeID == 0 {
		return errors.Errorf("uasc: unknown service %T. Did you call register?", resp)
	}

	var err error
	if instance == nil {
		instance, err = s.getActiveChannelInstance()
		if err != nil {
			return err
		}
	}

	// we need to get a lock on the sequence number so we are sure to send them in the correct order.
	instance.Lock()
	defer instance.Unlock()

	// Hold the channel's send lock from drawing the message's first
	// SequenceNumber until its last chunk is on the wire, so chunks reach
	// the connection in the order their numbers were assigned (see sendMu).
	s.sendMu.Lock()
	defer s.sendMu.Unlock()

	seq := s.sendSequenceNumber
	m := instance.newMessage(resp, typeID, reqID)
	if _, err := s.writeMessageChunks(ctx, instance, reqID, seq, m, resp); err != nil {
		return err
	}

	return nil
}

func (s *SecureChannel) sendResponseWithContext(ctx context.Context, instance *channelInstance, reqID uint32, resp ua.Response) error {
	typeID := ua.ServiceTypeID(resp)
	if typeID == 0 {
		return errors.Errorf("uasc: unknown service %T. Did you call register?", resp)
	}

	var err error
	if instance == nil {
		instance, err = s.getActiveChannelInstance()
		if err != nil {
			return err
		}
	}
	instance.Lock()
	defer instance.Unlock()

	// Hold the channel's send lock from drawing the message's first
	// SequenceNumber until its last chunk is on the wire, so chunks reach
	// the connection in the order their numbers were assigned (see sendMu).
	s.sendMu.Lock()
	defer s.sendMu.Unlock()

	seq := s.sendSequenceNumber
	m := instance.newMessage(resp, typeID, reqID)
	if _, err := s.writeMessageChunks(ctx, instance, reqID, seq, m, resp); err != nil {
		return err
	}

	return nil
}

func (s *SecureChannel) nextRequestID() uint32 {
	s.requestIDMu.Lock()
	defer s.requestIDMu.Unlock()

	s.requestID++
	if s.requestID == 0 {
		s.requestID = 1
	}

	return s.requestID
}

// nextSequenceNumber returns the next number to put in a chunk's
// SequenceHeader. The caller must hold sendMu so that the numbers of a
// message cannot overtake the chunks of an earlier one on the wire.
func (s *SecureChannel) nextSequenceNumber() uint32 {
	s.sendSequenceNumber++
	if s.sendSequenceNumber > maxSequenceNumber {
		s.sendSequenceNumber = 1
	}

	return s.sendSequenceNumber
}

// Close closes an existing secure channel
func (s *SecureChannel) Close() (err error) {
	// https://github.com/gopcua/opcua/pull/470
	// guard against double close until we found the root cause
	err = io.EOF
	s.closeOnce.Do(func() { err = s.close() })
	return
}

func (s *SecureChannel) close() error {
	debug.Printf("uasc %d: Close()", s.c.ID())

	// Signal the dispatcher before, not after, the CloseSecureChannel
	// send below. The send is best-effort and bounded by nothing but its
	// write deadline - RequestTimeout, 10 s by default - which it runs
	// out against a peer that reads nothing, so a signal that waits for
	// it keeps the dispatcher running, and once the connection is dead
	// spinning, for that whole time. Nothing in the send depends on the
	// dispatcher: it registers no response handler and returns as soon
	// as its chunks are on the wire, and the requests still in flight
	// learn of the disconnect through s.disconnected, which the
	// dispatcher closes on its way out. Close's closeOnce guards the
	// once-only close of the channel.
	close(s.closing)

	s.reqLocker.unlock()
	s.rcvLocker.unlock()

	select {
	case <-s.disconnected:
		return io.EOF
	default:
	}

	err := s.SendRequest(context.Background(), &ua.CloseSecureChannelRequest{}, nil, nil)
	if err != nil {
		return err
	}

	return io.EOF
}

// abortPartialMessage closes the connection after a failure left part of
// a message on the wire, which the peer would otherwise wait to complete
// (see sendAsyncWithTimeout). Closing it ends the receive loop (readChunk
// reports it as io.EOF) and hands over to the reconnect path.
func (s *SecureChannel) abortPartialMessage(reqID uint32, cause error) {
	debug.Printf("uasc %d/%d: closing the connection after a partial message: %v", s.c.ID(), reqID, cause)
	_ = s.c.Close()
}

func (s *SecureChannel) setWriteDeadline(t time.Time) error {
	if s.writeDeadline != nil {
		return s.writeDeadline(t)
	}
	return s.c.SetWriteDeadline(t)
}

func (s *SecureChannel) timeNow() time.Time {
	if s.time != nil {
		return s.time()
	}
	return time.Now()
}

// mergeChunks concatenates the bodies of a message's chunks. Chunks reach it
// only after readChunk has verified their SequenceNumbers (OPC 10000-6
// §6.7.2.4), so no chunk of a message can repeat another's number.
func mergeChunks(chunks []*MessageChunk) ([]byte, error) {
	if len(chunks) == 0 {
		return nil, nil
	}
	if len(chunks) == 1 {
		return chunks[0].Data, nil
	}

	var b []byte
	for _, c := range chunks {
		b = append(b, c.Data...)
	}
	return b, nil
}
