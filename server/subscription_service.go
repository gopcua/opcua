package server

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/gopcua/opcua/errors"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uasc"
)

const (
	// fastest publishing interval the server supports, in ms
	minPublishingInterval = 1.0
	// slowest publishing interval the server supports, in ms
	maxPublishingInterval = float64(math.MaxInt64 / int64(time.Millisecond))

	// smallest keep-alive count the server supports. A requested count of
	// 0 is revised to it.
	minKeepAliveCount = 1
	// largest keep-alive count the server supports. A requested count
	// above it is revised down to it.
	maxKeepAliveCount = 100
	// largest lifetime count the server supports. A requested count above
	// it is revised down to it. The bound is in publishing intervals, not
	// in wall-clock time: it caps the revised lifetime, the number of
	// publishing-timer expiries a subscription whose session is closed
	// without deleteSubscriptions survives, while the interval those ticks
	// run at stays the client's choice - revisePublishingInterval only
	// clamps it into [minPublishingInterval, maxPublishingInterval] - so
	// the wall clock the survival is bounded by is that interval clamp,
	// not this constant.
	maxLifetimeCount = 15000
)

// revisePublishingInterval returns the publishing interval the server will
// use, in ms. Values the publishing ticker cannot represent (0, negative,
// NaN, sub-ms, overflow) are revised to the nearest supported interval; see
// OPC 10000-4 §5.14.2.2.
func revisePublishingInterval(requested float64) float64 {
	if math.IsNaN(requested) || requested < minPublishingInterval {
		return minPublishingInterval
	}
	if requested > maxPublishingInterval {
		return maxPublishingInterval
	}
	return requested
}

// reviseKeepAliveCount returns the keep-alive count the server will use. A
// requested count of 0 is revised to the smallest count the server
// supports and a requested count above the largest supported one is
// revised down to it; see OPC 10000-4 §5.14.2.2 Table 82.
func reviseKeepAliveCount(requested uint32) uint32 {
	if requested == 0 {
		return minKeepAliveCount
	}
	if requested > maxKeepAliveCount {
		return maxKeepAliveCount
	}
	return requested
}

// reviseLifetimeCount returns the lifetime count the server will use
// together with the revised keep-alive count keepAlive: at least three
// times the keep-alive count, and no more than the largest count the
// server supports; see OPC 10000-4 §5.14.2.2 Table 82. 3*keepAlive
// cannot overflow, since keepAlive is at most maxKeepAliveCount.
func reviseLifetimeCount(requested, keepAlive uint32) uint32 {
	lifetime := max(requested, 3*keepAlive)
	if lifetime > maxLifetimeCount {
		return maxLifetimeCount
	}
	return lifetime
}

// SubscriptionService implements the Subscription Service Set.
//
// https://reference.opcfoundation.org/Core/Part4/v105/docs/5.13
type SubscriptionService struct {
	srv *Server
	// pub sub stuff
	Mu   sync.Mutex
	Subs map[uint32]*Subscription

	// id is the last subscription id handed out. OPC 10000-4 §5.14.2
	// requires the SubscriptionId to be unique on the server, so the
	// counter only grows and an id is never handed out twice.
	id uint32
}

// get rid of all references to a subscription and all monitored items that are pointed at this subscription.
func (s *SubscriptionService) DeleteSubscription(id uint32) {
	s.deleteSubscription(id, nil)
}

// deleteSubscription removes the subscription registered under id together
// with its monitored items. A subscription that removes itself passes its own
// pointer and is then only removed while it is still the one registered
// under id, so its expiry cannot take a newer subscription with it
// (OPC 10000-4 §5.14.2).
func (s *SubscriptionService) deleteSubscription(id uint32, sub *Subscription) {
	s.Mu.Lock()
	defer s.Mu.Unlock()

	cur, ok := s.Subs[id]
	if !ok || (sub != nil && cur != sub) {
		return
	}
	if cur != nil {
		cur.Mu.Lock()
		if cur.running {
			cur.running = false
			close(cur.shutdown)
		}
		cur.Mu.Unlock()
	}

	delete(s.Subs, id)

	// ask the monitored item service to purge out any items that use this subscription
	s.srv.MonitoredItemService.DeleteSub(id)

}

// deleteSessionSubscriptions removes every subscription the session owns,
// through the same delete path the DeleteSubscriptions service takes. A
// close with deleteSubscriptions=true demands this (OPC 10000-4 §5.7.4.2
// Table 19); a close without it keeps the subscriptions, and they expire
// on their own lifetime. Each delete runs in a goroutine of its own, the
// DeleteSubscriptions handler's own pattern (`go s.DeleteSubscription(subid)`
// below): DeleteSubscription can wait on the monitored item service's
// lock, which a subscriber wedged in notify() holds, and CloseSession runs
// on the one monitor goroutine every client's request passes through, so
// a synchronous delete would block every client behind the close - the
// same deadlock family as the published 28g2 one.
func (s *SubscriptionService) deleteSessionSubscriptions(sess *session) {
	if sess == nil {
		return
	}
	s.Mu.Lock()
	ids := make([]uint32, 0, len(s.Subs))
	for id, sub := range s.Subs {
		if sub.Session == sess {
			ids = append(ids, id)
		}
	}
	s.Mu.Unlock()
	// DeleteSubscription takes s.Mu itself, so every goroutine waits for
	// this function's lock to be released before it deletes - the same
	// handoff the DeleteSubscriptions handler's lock performs.
	for _, id := range ids {
		go s.DeleteSubscription(id)
	}
}

// answerOutstandingPublishes answers every Publish request still queued on
// the session's PublishRequests channel with a Bad_SessionClosed Publish
// response. OPC 10000-4 §5.7.4.1: a close "returns negative responses with
// the StatusCode Bad_SessionClosed to all requests that are currently
// outstanding", and the queued Publishes would otherwise wait forever - with
// deleteSubscriptions=true the deletes stop the run loops that answer them,
// and a session that has left the broker is never looked up again. The
// drain is bounded and non-blocking: it answers what is queued now, and a
// Publish racing the close from either side stays the Publish handler's or
// the run loops' to answer. Each answer reuses the machinery the run loop
// answers its PubReqs with - the Publish response shape sent on the channel
// the request arrived on, with the request ID it carried.
func (s *SubscriptionService) answerOutstandingPublishes(sess *session) {
	if sess == nil {
		return
	}
	for {
		select {
		case pubreq := <-sess.PublishRequests:
			if pubreq.channel == nil {
				continue // nothing to answer it on
			}
			response := &ua.PublishResponse{
				ResponseHeader:           responseHeader(pubreq.Req.RequestHeader.RequestHandle, ua.StatusBadSessionClosed),
				SubscriptionID:           0,
				MoreNotifications:        false,
				NotificationMessage:      &ua.NotificationMessage{NotificationData: []*ua.ExtensionObject{}},
				AvailableSequenceNumbers: []uint32{}, // an empty array indicates that we don't support retransmission of messages
				Results:                  []ua.StatusCode{},
				DiagnosticInfos:          []*ua.DiagnosticInfo{},
			}
			if err := pubreq.channel.SendResponseWithContext(context.Background(), pubreq.ID, response); err != nil && s.srv.cfg.logger != nil {
				s.srv.cfg.logger.Warn("problem answering a queued Publish of a closed session: %v", err)
			}
		default:
			return
		}
	}
}

// nextID returns the next free subscription id. Callers hold s.Mu.
// OPC 10000-4 §5.14.2: the SubscriptionId is unique on the server, so the
// counter only grows; 0 is never handed out and, should the counter wrap,
// so is any id that is still in use.
func (s *SubscriptionService) nextID() uint32 {
	for {
		s.id++
		if s.id == 0 {
			s.id = 1
		}
		if _, ok := s.Subs[s.id]; !ok {
			return s.id
		}
	}
}

// hasSubscriptions reports whether the session owns at least one subscription.
func (s *SubscriptionService) hasSubscriptions(session *session) bool {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	for _, sub := range s.Subs {
		if sub.Session == session {
			return true
		}
	}
	return false
}

// https://reference.opcfoundation.org/Core/Part4/v105/docs/5.13.2
func (s *SubscriptionService) CreateSubscription(sc *uasc.SecureChannel, r ua.Request, reqID uint32) (ua.Response, error) {
	if s.srv.cfg.logger != nil {
		s.srv.cfg.logger.Debug("Handling %T", r)
	}

	req, err := safeReq[*ua.CreateSubscriptionRequest](r)
	if err != nil {
		return nil, err
	}

	s.Mu.Lock()
	defer s.Mu.Unlock()

	// Part 4 §7.32: the authenticationToken must name an existing session.
	session := s.srv.Session(r.Header())
	if session == nil {
		return nil, ua.StatusBadSessionIDInvalid
	}

	newsubid := s.nextID()

	if s.srv.cfg.logger != nil {
		s.srv.cfg.logger.Info("New Sub %d for %v", newsubid, sc.RemoteAddr())
	}

	sub := NewSubscription()
	sub.srv = s
	sub.Session = session
	sub.Channel = sc
	sub.ID = newsubid
	sub.RevisedPublishingInterval = revisePublishingInterval(req.RequestedPublishingInterval)
	sub.RevisedMaxKeepAliveCount = reviseKeepAliveCount(req.RequestedMaxKeepAliveCount)
	sub.RevisedLifetimeCount = reviseLifetimeCount(req.RequestedLifetimeCount, sub.RevisedMaxKeepAliveCount)
	sub.MaxNotificationsPerPublish = req.MaxNotificationsPerPublish

	s.Subs[newsubid] = sub
	sub.running = true
	sub.Start()

	resp := &ua.CreateSubscriptionResponse{
		ResponseHeader: &ua.ResponseHeader{
			Timestamp:          time.Now(),
			RequestHandle:      req.RequestHeader.RequestHandle,
			ServiceResult:      ua.StatusOK,
			ServiceDiagnostics: &ua.DiagnosticInfo{},
			StringTable:        []string{},
			AdditionalHeader:   ua.NewExtensionObject(nil),
		},
		SubscriptionID:            uint32(newsubid),
		RevisedPublishingInterval: sub.RevisedPublishingInterval,
		RevisedLifetimeCount:      sub.RevisedLifetimeCount,
		RevisedMaxKeepAliveCount:  sub.RevisedMaxKeepAliveCount,
	}
	return resp, nil
}

// https://reference.opcfoundation.org/Core/Part4/v105/docs/5.13.3
func (s *SubscriptionService) ModifySubscription(sc *uasc.SecureChannel, r ua.Request, reqID uint32) (ua.Response, error) {
	if s.srv.cfg.logger != nil {
		s.srv.cfg.logger.Debug("Handling %T", r)
	}

	req, err := safeReq[*ua.ModifySubscriptionRequest](r)
	if err != nil {
		return nil, err
	}

	// When this gets implemented, be sure to check the subscription session vs the request session!

	return serviceUnsupported(req.RequestHeader), nil
}

// https://reference.opcfoundation.org/Core/Part4/v105/docs/5.13.4
func (s *SubscriptionService) SetPublishingMode(sc *uasc.SecureChannel, r ua.Request, reqID uint32) (ua.Response, error) {
	if s.srv.cfg.logger != nil {
		s.srv.cfg.logger.Debug("Handling %T", r)
	}

	req, err := safeReq[*ua.SetPublishingModeRequest](r)
	if err != nil {
		return nil, err
	}
	// When this gets implemented, be sure to check the subscription session vs the request session!
	return serviceUnsupported(req.RequestHeader), nil
}

// https://reference.opcfoundation.org/Core/Part4/v105/docs/5.13.5
func (s *SubscriptionService) Publish(sc *uasc.SecureChannel, r ua.Request, reqID uint32) (ua.Response, error) {
	if s.srv.cfg.logger != nil {
		s.srv.cfg.logger.Debug("Raw Publish req")
	}

	req, err := safeReq[*ua.PublishRequest](r)
	if err != nil {
		if s.srv.cfg.logger != nil {
			s.srv.cfg.logger.Error("ERROR: bad PublishRequest Struct")
		}
		return nil, err
	}

	session := s.srv.Session(req.RequestHeader)

	if session == nil {
		response := &ua.PublishResponse{
			ResponseHeader: &ua.ResponseHeader{
				Timestamp:          time.Now(),
				RequestHandle:      req.RequestHeader.RequestHandle,
				ServiceResult:      ua.StatusBadSessionIDInvalid,
				ServiceDiagnostics: &ua.DiagnosticInfo{},
				StringTable:        []string{},
				AdditionalHeader:   ua.NewExtensionObject(nil),
			},
			SubscriptionID:           0,
			MoreNotifications:        false,
			NotificationMessage:      &ua.NotificationMessage{NotificationData: []*ua.ExtensionObject{}},
			AvailableSequenceNumbers: []uint32{}, // an empty array indicates taht we don't support retransmission of messages
			Results:                  []ua.StatusCode{},
			DiagnosticInfos:          []*ua.DiagnosticInfo{},
		}

		return response, nil
	}

	// Part 4, 5.14.5: a session without subscriptions gets Bad_NoSubscription
	// right away. Queueing the request would leave the client waiting forever.
	if !s.hasSubscriptions(session) {
		return &ua.PublishResponse{
			ResponseHeader:           responseHeader(req.RequestHeader.RequestHandle, ua.StatusBadNoSubscription),
			NotificationMessage:      &ua.NotificationMessage{NotificationData: []*ua.ExtensionObject{}},
			AvailableSequenceNumbers: []uint32{},
			Results:                  []ua.StatusCode{},
			DiagnosticInfos:          []*ua.DiagnosticInfo{},
		}, nil
	}

	select {
	case session.PublishRequests <- PubReq{Req: req, ID: reqID, channel: sc}:
	default:
		if s.srv.cfg.logger != nil {
			s.srv.cfg.logger.Warn("Too many publish reqs.")
		}
	}

	// per opcua spec, we don't respond now.  When data is available on the subscription,
	// the Subscription will respond in the background.
	return nil, nil
}

// https://reference.opcfoundation.org/Core/Part4/v105/docs/5.13.6
func (s *SubscriptionService) Republish(sc *uasc.SecureChannel, r ua.Request, reqID uint32) (ua.Response, error) {
	if s.srv.cfg.logger != nil {
		s.srv.cfg.logger.Debug("Handling %T", r)
	}

	req, err := safeReq[*ua.RepublishRequest](r)
	if err != nil {
		return nil, err
	}
	return serviceUnsupported(req.RequestHeader), nil
}

// https://reference.opcfoundation.org/Core/Part4/v105/docs/5.13.7
func (s *SubscriptionService) TransferSubscriptions(sc *uasc.SecureChannel, r ua.Request, reqID uint32) (ua.Response, error) {
	if s.srv.cfg.logger != nil {
		s.srv.cfg.logger.Debug("Handling %T", r)
	}

	req, err := safeReq[*ua.TransferSubscriptionsRequest](r)
	if err != nil {
		return nil, err
	}
	// When this gets implemented, be sure to check the subscription session vs the request session!
	return serviceUnsupported(req.RequestHeader), nil
}

// https://reference.opcfoundation.org/Core/Part4/v105/docs/5.13.8
func (s *SubscriptionService) DeleteSubscriptions(sc *uasc.SecureChannel, r ua.Request, reqID uint32) (ua.Response, error) {
	if s.srv.cfg.logger != nil {
		s.srv.cfg.logger.Debug("Handling %T", r)
	}

	req, err := safeReq[*ua.DeleteSubscriptionsRequest](r)
	if err != nil {
		return nil, err
	}
	session := s.srv.Session(req.Header())
	if session == nil {
		// A token that names no session owns nothing: Bad_SessionIdInvalid.
		return nil, ua.StatusBadSessionIDInvalid
	}

	s.Mu.Lock()
	defer s.Mu.Unlock()

	results := make([]ua.StatusCode, len(req.SubscriptionIDs))
	for i := range req.SubscriptionIDs {

		subid := req.SubscriptionIDs[i]
		if s.srv.cfg.logger != nil {
			s.srv.cfg.logger.Info("Subscription %d deleted by client", subid)
		}
		sub, ok := s.Subs[subid]
		if !ok {
			results[i] = ua.StatusBadSubscriptionIDInvalid
			continue
		}
		if session.AuthTokenID.String() != sub.Session.AuthTokenID.String() {
			results[i] = ua.StatusBadSessionIDInvalid
			continue
		}
		// delete subscription gets the lock so we set them up to run in the background
		// once this function releases its lock
		go s.DeleteSubscription(subid)
		results[i] = ua.StatusOK
	}
	return &ua.DeleteSubscriptionsResponse{
		ResponseHeader: &ua.ResponseHeader{
			Timestamp:          time.Now(),
			RequestHandle:      req.RequestHeader.RequestHandle,
			ServiceResult:      ua.StatusOK,
			ServiceDiagnostics: &ua.DiagnosticInfo{},
			StringTable:        []string{},
			AdditionalHeader:   ua.NewExtensionObject(nil),
		},
		Results:         results,                //                  []StatusCode
		DiagnosticInfos: []*ua.DiagnosticInfo{}, //          []*DiagnosticInfo
	}, nil
}

type PubReq struct {
	// The data of the publish request
	Req *ua.PublishRequest

	// The request ID (from the header) of the publish request.  This has to be used when replying.
	ID uint32

	// The secure channel the publish request arrived on. The response has to
	// go back on this channel: a client that lost its connection re-activates
	// the session on a new secure channel and keeps publishing from there, while
	// the subscription was created on the old, now dead, channel.
	channel *uasc.SecureChannel
}

// channelFor returns the secure channel a publish response has to be sent on.
func (s *Subscription) channelFor(pubreq PubReq) *uasc.SecureChannel {
	if pubreq.channel != nil {
		return pubreq.channel
	}
	return s.Channel
}

// This is the type that with its run() function will work in the bakground fullfilling subscription
// publishes.
//
// MonitoredItems queue their sampled values in the subscription. Each MonitoredItem has its own
// queue; the background task sends the queued values with the next publish responses.
type Subscription struct {
	srv                       *SubscriptionService
	Session                   *session
	ID                        uint32
	RevisedPublishingInterval float64
	RevisedLifetimeCount      uint32
	RevisedMaxKeepAliveCount  uint32
	// MaxNotificationsPerPublish is the largest number of notifications
	// the client accepts in one publish response. Zero means no limit.
	MaxNotificationsPerPublish uint32
	Channel                    *uasc.SecureChannel

	// send sends a publish response. It is nil outside of tests, where the
	// response goes to Channel.
	send       func(reqID uint32, resp ua.Response) error
	SequenceID uint32
	//SeqNums                   map[uint32]struct{}
	T *time.Ticker

	ModifyChannel chan *ua.ModifySubscriptionRequest

	// queues holds the notification queue of each MonitoredItem of the
	// subscription by MonitoredItem id. queueSeq numbers the queued values
	// in sample order across all queues.
	queueMu  sync.Mutex
	queues   map[uint32]*notificationQueue
	queueSeq uint64

	// the running flag and shutdown channel are used to signal the background task that it should stop.
	// multiple places can kill the subscription so make sure you check the running flag using the mutex
	// before closing the shutdown channel.
	Mu       sync.Mutex
	running  bool
	shutdown chan struct{}
}

func NewSubscription() *Subscription {
	return &Subscription{
		//SeqNums:       map[uint32]struct{}{},
		ModifyChannel: make(chan *ua.ModifySubscriptionRequest, 2),
		queues:        map[uint32]*notificationQueue{},
		shutdown:      make(chan struct{}),
	}
}

func (s *Subscription) Update(req *ua.ModifySubscriptionRequest) {
	s.RevisedPublishingInterval = revisePublishingInterval(req.RequestedPublishingInterval)
	s.RevisedMaxKeepAliveCount = reviseKeepAliveCount(req.RequestedMaxKeepAliveCount)
	s.RevisedLifetimeCount = reviseLifetimeCount(req.RequestedLifetimeCount, s.RevisedMaxKeepAliveCount)
	s.MaxNotificationsPerPublish = req.MaxNotificationsPerPublish
}

func (s *Subscription) Start() {
	go s.run()

}

func (s *Subscription) keepalive(pubreq PubReq) error {
	eo := make([]*ua.ExtensionObject, 0)

	msg := ua.NotificationMessage{
		SequenceNumber:   s.SequenceID + 1, // not sure why but ua expert wants the next sequence number on keepalives.
		PublishTime:      time.Now(),
		NotificationData: eo,
	}

	response := &ua.PublishResponse{
		ResponseHeader: &ua.ResponseHeader{
			Timestamp:          time.Now(),
			RequestHandle:      pubreq.Req.RequestHeader.RequestHandle,
			ServiceResult:      ua.StatusOK,
			ServiceDiagnostics: &ua.DiagnosticInfo{},
			StringTable:        []string{},
			AdditionalHeader:   ua.NewExtensionObject(nil),
		},
		SubscriptionID:           s.ID,
		MoreNotifications:        false,
		NotificationMessage:      &msg,
		AvailableSequenceNumbers: []uint32{}, // an empty array indicates taht we don't support retransmission of messages
		Results:                  []ua.StatusCode{},
		DiagnosticInfos:          []*ua.DiagnosticInfo{},
	}
	return s.sendResponse(pubreq, response)
}

// sendResponse answers the publish request pubreq with resp, on the secure
// channel the request arrived on.
func (s *Subscription) sendResponse(pubreq PubReq, resp ua.Response) error {
	if s.send != nil {
		return s.send(pubreq.ID, resp)
	}
	return s.channelFor(pubreq).SendResponseWithContext(context.Background(), pubreq.ID, resp)
}

// notificationLimit returns the largest number of notifications for the next
// publish response: the smaller of the client's maxNotificationsPerPublish
// (Part 4 §5.14.2.2 Table 82, §5.14.3.2 Table 84) and the server's limit,
// where zero means no limit.
func (s *Subscription) notificationLimit() uint32 {
	limit := s.MaxNotificationsPerPublish
	if srvLimit := s.srv.srv.cfg.cap.MaxNotificationsPerPublish; srvLimit > 0 && (limit == 0 || srvLimit < limit) {
		limit = srvLimit
	}
	return limit
}

// this function should be run as a go-routine and will handle sending data out
// to the client at the correct rate assuming there are publish requests queued up.
// if the function returns it deletes the subscription
func (s *Subscription) run() {
	// if this go routine dies, we need to delete ourselves.
	defer func() {
		if s.srv.srv.cfg.logger != nil {
			s.srv.srv.cfg.logger.Info("Subscription %d shutting down.", s.ID)
		}
		s.srv.deleteSubscription(s.ID, s)
	}()

	keepalive_counter := 0
	lifetime_counter := 0
	//TODO: if a sub is modified, this ticker time may need to change.
	s.T = time.NewTicker(time.Millisecond * time.Duration(s.RevisedPublishingInterval))
	defer s.T.Stop()

	// This is the master run event loop.  It has effectively 3 states that it can be in.  The first two are designated with
	// the labels L0, and L2.  Everything after the L2 loop is the third state where we send any pending notifications.
	// The states always go L0 -> L2 -> Sending -> L0.  L0 and L2 are both places where we wait so they are done as for loops with
	// breaks to go to the next state.
	// The sending state always runs to completion.
	//
	// L0 waits for our notification interval to expire.  Any notifications that come in
	// while waiting are held in the queues of their MonitoredItems.  Once the interval expires, we'll move on to L2 if we've got notifications.
	// In L2 we wait for a publish request.  If we get one, we'll publish the queued notifications.  If we don't
	// get a publish request, we'll continue to count intervals without a publish request.
	//
	// In L0 and L2, If we get to the lifetime count without a publish request, we'll kill the subscription.
	//
	// When a publish response could not carry every queued notification (more is set), the rest is sent
	// with the next publish request without waiting for the interval, so we skip L0 (Part 4 §5.14.1.2,
	// Table 79 rows 5 and 10: a Publish request received while MoreNotifications is TRUE returns notifications;
	// §5.14.1.4 Table 81, ReturnNotifications).
	//
	// When a publish response could not be sent (the channel of its publish request is gone), its
	// notifications are kept in unsent and go out, under the same sequence number, with the next publish
	// request, again without waiting for the interval.
	more := false
	var unsent []*ua.MonitoredItemNotification
	for {
		// Collect notifications until our publication interval is ready
	L0:
		for !more && unsent == nil {
			select {
			case <-s.shutdown:
				return
			case <-s.T.C:
				if !s.hasQueued() {
					// nothing to publish, increment the keepalive counter and send a keepalive if it
					// has been enough intervals.
					keepalive_counter++
					keepaliveSent := false
					if keepalive_counter > int(s.RevisedMaxKeepAliveCount) {
						keepalive_counter = 0
						select {
						case pubreq := <-s.Session.PublishRequests:
							// A send error only means this publish request cannot be answered
							// (its channel is gone). The subscription belongs to the session,
							// not to the channel: it only expires via the lifetime counter.
							if err := s.keepalive(pubreq); err != nil {
								if s.srv.srv.cfg.logger != nil {
									s.srv.srv.cfg.logger.Warn("problem sending keepalive to subscription #%d: %v", s.ID, err)
								}
							}
							keepaliveSent = true
						default:
						}
					}
					switch {
					case keepaliveSent:
						// A Publish response went out, so per OPC 10000-4
						// §5.14.1.1 the lifetime counter starts over.
						lifetime_counter = 0
					case len(s.Session.PublishRequests) == 0:
						// No Publish request was queued this publishing cycle,
						// so the lifetime counter advances (OPC 10000-4
						// §5.14.1.1).
						lifetime_counter++
						if lifetime_counter > int(s.RevisedLifetimeCount) {
							if s.srv.srv.cfg.logger != nil {
								s.srv.srv.cfg.logger.Warn("Subscription #%d timed out.", s.ID)
							}
							return
						}
					}
					continue // nothing to publish this interval
				}
				// we have things to publish so we'll break out to do that.
				break L0
			case update := <-s.ModifyChannel:
				s.Update(update)
			}
		}
		var pubreq PubReq

		// now we need to continue to collect notifications until we've got a publish request
	L2:
		for {
			select {
			case <-s.shutdown:
				return
			case pubreq = <-s.Session.PublishRequests:
				// once we get a publish request, we should move on to publish them back
				break L2
			case <-s.T.C:
				// we had another tick without a publish request.
				lifetime_counter++
				if lifetime_counter > int(s.RevisedLifetimeCount) {
					if s.srv.srv.cfg.logger != nil {
						s.srv.srv.cfg.logger.Warn("Subscription %d timed out.", s.ID)
					}
					return
				}
			}
		}
		lifetime_counter = 0
		keepalive_counter = 0

		// Take the notifications of a response that could not be sent, or else the values queued
		// since the last publish response, in sample order, as many as the client and the server
		// allow in one response.
		final_items := unsent
		unsent = nil
		if final_items == nil {
			final_items, more = s.drainQueues(s.notificationLimit())
		}
		if len(final_items) == 0 {
			// The items that held the queued values were deleted in the meantime: answer with a
			// keep-alive (Part 4 §5.14.1.2, Table 79 row 11: no notifications available). Table 79
			// has no row for this while MoreNotifications is TRUE; a keep-alive is sent then too.
			// A send error only means this publish request cannot be answered.
			if err := s.keepalive(pubreq); err != nil {
				if s.srv.srv.cfg.logger != nil {
					s.srv.srv.cfg.logger.Warn("problem sending keepalive to subscription #%d: %v", s.ID, err)
				}
			}
			continue
		}

		s.SequenceID++
		if s.SequenceID == 0 {
			// per the spec, the sequence ID cannot be 0
			s.SequenceID = 1
		}
		if s.srv.srv.cfg.logger != nil {
			s.srv.srv.cfg.logger.Debug("Got publish req on sub #%d.  Sequence %d", s.ID, s.SequenceID)
		}
		// then get all the tags and send them back to the client

		//for x := range pubreq.Req.SubscriptionAcknowledgements {
		//a := pubreq.Req.SubscriptionAcknowledgements[x]
		//delete(s.SeqNums, a.SequenceNumber)
		//}

		dcn := ua.DataChangeNotification{
			MonitoredItems:  final_items,
			DiagnosticInfos: []*ua.DiagnosticInfo{},
		}
		eo := make([]*ua.ExtensionObject, 1)
		eo[0] = ua.NewExtensionObject(&dcn)
		eo[0].UpdateMask()

		msg := ua.NotificationMessage{
			SequenceNumber:   s.SequenceID,
			PublishTime:      time.Now(),
			NotificationData: eo,
		}
		//s.SeqNums[s.SequenceID] = struct{}{}

		response := &ua.PublishResponse{
			ResponseHeader: &ua.ResponseHeader{
				Timestamp:          time.Now(),
				RequestHandle:      pubreq.Req.RequestHeader.RequestHandle,
				ServiceResult:      ua.StatusOK,
				ServiceDiagnostics: &ua.DiagnosticInfo{},
				StringTable:        []string{},
				AdditionalHeader:   ua.NewExtensionObject(nil),
			},
			SubscriptionID:           s.ID,
			MoreNotifications:        more,
			NotificationMessage:      &msg,
			AvailableSequenceNumbers: []uint32{}, // an empty array indicates taht we don't support retransmission of messages
			Results:                  []ua.StatusCode{},
			DiagnosticInfos:          []*ua.DiagnosticInfo{},
		}
		if err := s.sendResponse(pubreq, response); err != nil {
			// Either way the sequence number goes back, so the client sees
			// no gap.
			s.SequenceID--
			if s.SequenceID == 0 {
				s.SequenceID = ^uint32(0)
			}
			if errors.Is(err, ua.StatusBadEncodingError) {
				// A notification in this batch cannot be encoded, and it
				// would fail every later publish too: drop the batch and
				// answer the publish request.
				if s.srv.srv.cfg.logger != nil {
					s.srv.srv.cfg.logger.Error(fmt.Sprintf("dropping %d notifications for subscription #%d: %v", len(final_items), s.ID, err))
				}
				fault := &ua.ServiceFault{ResponseHeader: responseHeader(pubreq.Req.RequestHeader.RequestHandle, ua.StatusBadEncodingError)}
				if err := s.sendResponse(pubreq, fault); err != nil && s.srv.srv.cfg.logger != nil {
					s.srv.srv.cfg.logger.Warn("problem sending publish response for subscription #%d: %v", s.ID, err)
				}
				continue
			}
			// The channel of this publish request is gone (the client reconnected
			// or went away). Keep the notifications for the next publish
			// request; the subscription only expires via the lifetime counter.
			unsent = final_items
			if s.srv.srv.cfg.logger != nil {
				s.srv.srv.cfg.logger.Warn("problem sending publish response for subscription #%d: %v", s.ID, err)
			}
			continue
		}
		if s.srv.srv.cfg.logger != nil {
			s.srv.srv.cfg.logger.Debug("Published %d items OK for %d", len(final_items), s.ID)
		}
		// wait till we've got a publish request.
	}
}

//PublishRequest_Encoding_DefaultBinary
