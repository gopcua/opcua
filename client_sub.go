package opcua

import (
	"context"
	"io"
	"log"
	"slices"
	"time"

	"github.com/gopcua/opcua/debug"
	"github.com/gopcua/opcua/errors"
	"github.com/gopcua/opcua/internal/servicefault"
	"github.com/gopcua/opcua/stats"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uasc"
)

// Subscribe creates a Subscription with given parameters.
// Parameters that have not been set are set to their default values.
// See opcua.DefaultSubscription* constants
func (c *Client) Subscribe(ctx context.Context, params *SubscriptionParameters, notifyCh chan<- *PublishNotificationData) (*Subscription, error) {
	stats.Client().Add("Subscribe", 1)

	if params == nil {
		params = &SubscriptionParameters{}
	}

	params.setDefaults()
	req := &ua.CreateSubscriptionRequest{
		RequestedPublishingInterval: float64(params.Interval / time.Millisecond),
		RequestedLifetimeCount:      params.LifetimeCount,
		RequestedMaxKeepAliveCount:  params.MaxKeepAliveCount,
		PublishingEnabled:           true,
		MaxNotificationsPerPublish:  params.MaxNotificationsPerPublish,
		Priority:                    params.Priority,
	}

	var res *ua.CreateSubscriptionResponse
	err := c.Send(ctx, req, func(v ua.Response) error {
		return safeAssign(v, &res)
	})
	if err != nil {
		return nil, err
	}
	if res.ResponseHeader.ServiceResult != ua.StatusOK {
		return nil, res.ResponseHeader.ServiceResult
	}

	stats.Subscription().Add("Count", 1)

	// start the publish loop if it isn't already running
	c.resumeSubscriptions(ctx)

	sub := &Subscription{
		SubscriptionID:            res.SubscriptionID,
		RevisedPublishingInterval: time.Duration(res.RevisedPublishingInterval) * time.Millisecond,
		RevisedLifetimeCount:      res.RevisedLifetimeCount,
		RevisedMaxKeepAliveCount:  res.RevisedMaxKeepAliveCount,
		Notifs:                    notifyCh,
		items:                     make(map[uint32]*monitoredItem),
		params:                    params,
		nextSeq:                   1,
		c:                         c,
	}

	c.subMux.Lock()
	defer c.subMux.Unlock()

	if sub.SubscriptionID == 0 || c.subs[sub.SubscriptionID] != nil {
		// this should not happen and is usually indicative of a server bug
		// see: Part 4 Section 5.13.2.2, Table 88 – CreateSubscription Service Parameters
		return nil, ua.StatusBadSubscriptionIDInvalid
	}

	c.subs[sub.SubscriptionID] = sub
	c.updatePublishTimeout_NeedsSubMuxLock()
	return sub, nil
}

// SubscriptionIDs gets a list of subscriptionIDs
func (c *Client) SubscriptionIDs() []uint32 {
	c.subMux.RLock()
	defer c.subMux.RUnlock()

	var ids []uint32
	for id := range c.subs {
		ids = append(ids, id)
	}
	return ids
}

// recreateSubscriptions creates new subscriptions
// with the same parameters to replace the previous one
func (c *Client) recreateSubscription(ctx context.Context, id uint32) error {
	c.subMux.Lock()
	defer c.subMux.Unlock()

	sub, ok := c.subs[id]
	if !ok {
		return ua.StatusBadSubscriptionIDInvalid
	}

	// A cleanup of monitored items (see deleteUnreportedItems) must not
	// cross into the replacement, which can get the old numeric ID back.
	sub.recreateMu.Lock()
	defer sub.recreateMu.Unlock()
	sub.paramsMu.Lock()
	sub.generation++
	sub.paramsMu.Unlock()

	sub.recreate_delete(ctx)

	// the subscription stays registered under its old id until the replacement
	// exists, so that a failed create leaves it for the reconnect loop to retry
	// instead of dropping it. recreate_create only assigns the new id on
	// success, so the old id is still the key to forget here.
	if err := sub.recreate_create(ctx); err != nil {
		return err
	}
	c.forgetSubscription_NeedsSubMuxLock(ctx, id)

	if err := c.registerSubscription_NeedsSubMuxLock(sub); err != nil {
		return err
	}

	return sub.recreate_monitoredItems(ctx)
}

// republishOrRecreateSubscriptions performs the restoreSubscriptions step of
// the reconnect state machine. It republishes the subscriptions the server has
// transferred to the new session and recreates the ones which could not be
// transferred. Subscriptions for which the republish fails are recreated as
// well.
//
// It returns the next reconnect action and the number of subscriptions which
// are active again.
//
// The next action is none when every subscription was restored. If at least
// one subscription could not be recreated the next action is recreateSession
// so that the reconnect loop rebuilds the session and tries again instead of
// leaving the client connected with a subscription that is gone.
func (c *Client) republishOrRecreateSubscriptions(ctx context.Context, subsToRepublish, subsToRecreate []uint32, availableSeqs map[uint32][]uint32) (reconnectAction, int) {
	dlog := debug.NewPrefixLogger("client: restoreSubscriptions: ")

	action, activeSubs := none, 0

	for _, subID := range subsToRepublish {
		if err := c.republishSubscription(ctx, subID, availableSeqs[subID]); err != nil {
			dlog.Printf("republish of subscription %d failed", subID)
			subsToRecreate = append(subsToRecreate, subID)
		}
		activeSubs++
	}

	for _, subID := range subsToRecreate {
		if err := c.recreateSubscription(ctx, subID); err != nil {
			dlog.Printf("recreate subscription %d failed: %v", subID, err)
			action = recreateSession
			continue
		}
		activeSubs++
	}

	return action, activeSubs
}

// transferSubscriptions ask the server to transfer the given subscriptions
// of the previous session to the current one.
func (c *Client) transferSubscriptions(ctx context.Context, ids []uint32) (*ua.TransferSubscriptionsResponse, error) {
	req := &ua.TransferSubscriptionsRequest{
		SubscriptionIDs:   ids,
		SendInitialValues: false,
	}

	var res *ua.TransferSubscriptionsResponse
	err := c.Send(ctx, req, func(v ua.Response) error {
		return safeAssign(v, &res)
	})
	return res, err
}

// splitTransferredSubscriptions splits subscription ids into the ones the
// server says it transferred and the ones it did not, from the results of
// the TransferSubscriptionsRequest for subIDs. OPC 10000-4 5.14.3.2 sizes
// and orders the results like the request's subscriptionIds, so a response
// with another number of results is malformed: every id goes back to
// recreate rather than being indexed by a result position.
func splitTransferredSubscriptions(dlog *log.Logger, subIDs []uint32, results []*ua.TransferResult) (transferred, recreate []uint32, availableSeqs map[uint32][]uint32) {
	availableSeqs = map[uint32][]uint32{}
	if len(results) != len(subIDs) {
		return nil, subIDs, availableSeqs
	}
	for i, id := range subIDs {
		switch results[i].StatusCode {
		case ua.StatusBadSubscriptionIDInvalid:
			dlog.Printf("sub %d: transfer subscription failed", id)
			recreate = append(recreate, id)
		default:
			transferred = append(transferred, id)
			availableSeqs[id] = results[i].AvailableSequenceNumbers
		}
	}
	return transferred, recreate, availableSeqs
}

// republishSubscriptions sends republish requests for the given subscription id.
func (c *Client) republishSubscription(ctx context.Context, id uint32, availableSeq []uint32) error {
	c.subMux.RLock()
	sub := c.subs[id]
	// the id is read under subMux because recreateSubscription's
	// recreate_create writes it while holding the lock
	subID := id
	if sub != nil {
		subID = sub.SubscriptionID
	}
	c.subMux.RUnlock()

	if sub == nil {
		return errors.Errorf("invalid subscription id %d", id)
	}

	debug.Printf("republishing subscription %d", subID)
	if err := c.sendRepublishRequests(ctx, sub, availableSeq); err != nil {
		switch {
		case errors.Is(err, ua.StatusBadSessionIDInvalid):
			return nil
		case errors.Is(err, ua.StatusBadSubscriptionIDInvalid):
			// todo(fs): do we need to forget the subscription id in this case?
			debug.Printf("republish failed since subscription %d is invalid", subID)
			return errors.Errorf("republish failed since subscription %d is invalid", subID)
		default:
			return err
		}
	}
	return nil
}

// sendRepublishRequests sends republish requests for the given subscription
// until it gets a BadMessageNotAvailable which implies that there are no
// more messages to restore.
//
// sub.SubscriptionID, sub.lastSeq and sub.nextSeq are written by
// recreateSubscription's recreate_create and by the publish loop's
// handleNotification_NeedsSubMuxLock, both under subMux, so every read and
// write here takes subMux too. The lock is never held across a request or a
// notification: both can wait on the network or on the channel the
// application reads.
func (c *Client) sendRepublishRequests(ctx context.Context, sub *Subscription, availableSeq []uint32) error {
	// todo(fs): check if sub.nextSeq is in the available sequence numbers
	// todo(fs): if not then we need to decide whether we fail b/c of data loss
	// todo(fs): or whether we log it and continue.
	c.subMux.RLock()
	subID, nextSeq := sub.SubscriptionID, sub.nextSeq
	c.subMux.RUnlock()
	if len(availableSeq) > 0 && !slices.Contains(availableSeq, nextSeq) {
		log.Printf("sub %d: next sequence number %d not in retransmission buffer %v", subID, nextSeq, availableSeq)
	}

	for {
		c.subMux.RLock()
		req := &ua.RepublishRequest{
			SubscriptionID:           sub.SubscriptionID,
			RetransmitSequenceNumber: sub.nextSeq,
		}
		c.subMux.RUnlock()

		debug.Printf("Republishing subscription %d and sequence number %d",
			req.SubscriptionID,
			req.RetransmitSequenceNumber,
		)

		debug.Printf("RepublishRequest: req=%s", debug.ToJSON(req))
		res, err := c.republishFunc(ctx, req)
		debug.Printf("RepublishResponse: res=%s err=%v", debug.ToJSON(res), err)

		switch {
		case err == ua.StatusBadMessageNotAvailable:
			// No more message to restore
			debug.Printf("Republishing subscription %d OK", req.SubscriptionID)
			return nil

		case err != nil:
			debug.Printf("Republishing subscription %d failed: %v", req.SubscriptionID, err)
			return err

		default:
			status := ua.StatusBad
			if res != nil {
				status = res.ResponseHeader.ServiceResult
			}

			if status != ua.StatusOK {
				debug.Printf("Republishing subscription %d failed: %v", req.SubscriptionID, status)
				return status
			}

			// Process the republished notification and advance sequence number
			if res.NotificationMessage != nil {
				// A Publish still in flight when the publish loop paused
				// may have delivered this number already, or a number
				// past the ones this walk restores. Hold the lock the
				// publish loop writes these fields under to discard a
				// repeat and to move the watermark forward only: moved
				// backwards, it would let a later re-send of that higher
				// number pass the already-delivered check and be
				// delivered twice. The lock is not held across the
				// delivery below: the channel the application reads can
				// wait.
				c.subMux.Lock()
				dup := seqAlreadyDelivered(sub.lastSeq, res.NotificationMessage.SequenceNumber)
				sub.advanceSeq_NeedsSubMuxLock(res.NotificationMessage.SequenceNumber)
				nextSeq = sub.nextSeq
				c.subMux.Unlock()

				if !dup {
					c.notifySubscription(ctx, sub, req.SubscriptionID, res.NotificationMessage)
				}
				debug.Printf("Republished notification %d for subscription %d", res.NotificationMessage.SequenceNumber, req.SubscriptionID)

				if len(availableSeq) > 0 && !slices.Contains(availableSeq, nextSeq) {
					debug.Printf("Republishing subscription %d complete - no more sequences in buffer", req.SubscriptionID)
					return nil
				}
			}
		}

		time.Sleep(time.Second)
	}
}

// republish sends req on the client's secure channel and returns its
// answer. It is the default republishFunc; tests replace that to answer
// without a server.
func (c *Client) republish(ctx context.Context, req *ua.RepublishRequest) (*ua.RepublishResponse, error) {
	s := c.Session()
	if s == nil {
		debug.Printf("Republishing subscription %d aborted", req.SubscriptionID)
		return nil, ua.StatusBadSessionClosed
	}

	sc := c.SecureChannel()
	if sc == nil {
		debug.Printf("Republishing subscription %d aborted", req.SubscriptionID)
		return nil, ua.StatusBadNotConnected
	}

	var res *ua.RepublishResponse
	err := sc.SendRequest(ctx, req, s.resp.AuthenticationToken, func(v ua.Response) error {
		return safeAssign(v, &res)
	})
	return res, err
}

// registerSubscription_NeedsSubMuxLock registers a subscription while subMux is held.
func (c *Client) registerSubscription_NeedsSubMuxLock(sub *Subscription) error {
	if sub.SubscriptionID == 0 {
		return ua.StatusBadSubscriptionIDInvalid
	}

	if _, ok := c.subs[sub.SubscriptionID]; ok {
		return errors.Errorf("SubscriptionID %d already registered", sub.SubscriptionID)
	}

	c.subs[sub.SubscriptionID] = sub
	c.updatePublishTimeout_NeedsSubMuxLock()
	return nil
}

func (c *Client) ForgetSubscription(ctx context.Context, id uint32) {
	c.subMux.Lock()
	c.forgetSubscription_NeedsSubMuxLock(ctx, id)
	c.subMux.Unlock()
}

func (c *Client) forgetSubscription_NeedsSubMuxLock(ctx context.Context, id uint32) {
	delete(c.subs, id)
	// The entry dies with the subscription: from here the filter drops the
	// subscription's still-queued acknowledgements, which name a retransmission
	// queue the server no longer has.
	delete(c.availSeqs, id)
	c.updatePublishTimeout_NeedsSubMuxLock()
	stats.Subscription().Add("Count", -1)

	if len(c.subs) == 0 {
		// todo(fs): are we holding the lock too long here?
		// todo(fs): consider running this as a go routine
		c.pauseSubscriptions(ctx)
	}
}

func (c *Client) updatePublishTimeout_NeedsSubMuxLock() {
	maxTimeout := uasc.MaxTimeout
	for _, s := range c.subs {
		if d := s.publishTimeout(); d < maxTimeout {
			maxTimeout = d
		}
	}
	c.setPublishTimeout(maxTimeout)
}

func (c *Client) notifySubscriptionOfError(ctx context.Context, subID uint32, err error) {
	c.subMux.RLock()
	s := c.subs[subID]
	c.subMux.RUnlock()

	if s == nil {
		return
	}
	go s.notify(ctx, &PublishNotificationData{Error: err})
}

func (c *Client) notifyAllSubscriptionsOfError(ctx context.Context, err error) {
	c.subMux.RLock()
	defer c.subMux.RUnlock()

	for _, s := range c.subs {
		go func(s *Subscription) {
			s.notify(ctx, &PublishNotificationData{Error: err})
		}(s)
	}
}

// notifySubscription labels each notification with subID, the ID the
// notifications were published for: a reconnect that recreates sub changes
// sub's ID concurrently.
func (c *Client) notifySubscription(ctx context.Context, sub *Subscription, subID uint32, notif *ua.NotificationMessage) {
	// todo(fs): response.Results contains the status codes of which messages were
	// todo(fs): were successfully removed from the transmission queue on the server.
	// todo(fs): The client sent the list of ids in the *previous* PublishRequest.
	// todo(fs): If we want to handle them then we probably need to keep track
	// todo(fs): of the message ids we have ack'ed.
	// todo(fs): see discussion in https://github.com/gopcua/opcua/issues/337

	if notif == nil {
		sub.notify(ctx, &PublishNotificationData{
			SubscriptionID: subID,
			Error:          errors.Errorf("empty NotificationMessage"),
		})
		return
	}

	// Part 4, 7.21 NotificationMessage
	for _, data := range notif.NotificationData {
		// Part 4, 7.20 NotificationData parameters
		if data == nil || data.Value == nil {
			sub.notify(ctx, &PublishNotificationData{
				SubscriptionID: subID,
				Error:          errors.Errorf("missing NotificationData parameter"),
			})
			continue
		}

		switch data.Value.(type) {
		// Part 4, 7.20.2 DataChangeNotification parameter
		// Part 4, 7.20.3 EventNotificationList parameter
		// Part 4, 7.20.4 StatusChangeNotification parameter
		case *ua.DataChangeNotification,
			*ua.EventNotificationList,
			*ua.StatusChangeNotification:
			sub.notify(ctx, &PublishNotificationData{
				SubscriptionID: subID,
				Value:          data.Value,
			})

		// Error
		default:
			sub.notify(ctx, &PublishNotificationData{
				SubscriptionID: subID,
				Error:          errors.Errorf("unknown NotificationData parameter: %T", data.Value),
			})
		}
	}
}

// pauseSubscriptions suspends the publish loop by setting the desired state
// to paused and nudging the loop to notice.
// It has no effect if the publish loop is already paused.
func (c *Client) pauseSubscriptions(ctx context.Context) {
	c.publishPaused.Store(true)
	c.wake()
}

// resumeSubscriptions restarts the publish loop by setting the desired state
// to running and nudging the loop to notice.
// It has no effect if the publish loop is not paused.
func (c *Client) resumeSubscriptions(ctx context.Context) {
	c.publishStateMu.Lock()
	c.publishPaused.Store(false)
	c.publishResumeGen.Add(1)
	c.publishStateMu.Unlock()
	c.wake()
}

// pauseAfterPublishError pauses the publish loop after a failed publish,
// unless resumeSubscriptions was called since resumeGen was read. That way a
// resume made while the publish was in flight is not undone.
func (c *Client) pauseAfterPublishError(resumeGen uint64) {
	c.publishStateMu.Lock()
	defer c.publishStateMu.Unlock()
	if c.publishResumeGen.Load() != resumeGen {
		// The resume already set publishPaused, and the loop re-reads it at
		// the top of each iteration, so no wake is needed.
		return
	}
	c.publishPaused.Store(true)
}

// wake nudges monitorSubscriptions to re-check publishPaused. The send is
// non-blocking and best-effort: a wake-up already queued is enough.
func (c *Client) wake() {
	select {
	case c.wakech <- struct{}{}:
	default:
	}
}

// monitorSubscriptions sends publish requests and handles publish responses
// for all active subscriptions.
func (c *Client) monitorSubscriptions(ctx context.Context) {
	dlog := debug.NewPrefixLogger("sub: ")
	defer dlog.Print("done")

	for {
		if c.publishPaused.Load() {
			dlog.Print("pause")
			select {
			case <-ctx.Done():
				dlog.Print("pause: ctx.Done()")
				return

			case <-c.wakech:
				// Re-check publishPaused rather than assuming this wake-up
				// means "resume". Trusting the state, not the signal, is what
				// makes the loop immune to wake-ups being coalesced or dropped.
				continue
			}
		}

		select {
		case <-ctx.Done():
			dlog.Println("ctx.Done()")
			return

		case <-c.wakech:
			// state may have changed (e.g. paused again); re-check publishPaused.
			continue

		default:
			// Read the counter before the publish, so a resume during the
			// publish counts. publishFunc blocks until the Publish request is
			// answered or ctx is done.
			resumeGen := c.publishResumeGen.Load()
			if err := c.publishFunc(ctx); err != nil {
				dlog.Print("error: ", err.Error())
				c.pauseAfterPublishError(resumeGen)
			}
		}
	}
}

// Publish-loop pacing.
//
// Part 4, 5.14.5.1 expects the server to queue Publish requests and
// answer each one once data or a keep-alive is due. A server that
// answers each one immediately instead, with a keep-alive or a
// ServiceFault, gets the next request at network speed, so the loop
// waits before sending the next one. The subscription cannot produce
// the next answer before its publishing interval has elapsed (Part 4,
// 5.14.2.2, RevisedPublishingInterval: "The actual publishing interval
// that the Server will use"), so asking again sooner cannot get data
// faster.
const (
	// publishPaceDivisor divides the shortest revised publishing interval
	// into the wait between requests that follow an answer without data.
	publishPaceDivisor = 10

	// publishPaceMinInterval bounds the wait from below so that pacing
	// stays effective for fast subscriptions, and stands in for a revised
	// publishing interval of zero or less, which Part 4, 5.14.2 says the
	// server revises to the fastest interval it supports.
	publishPaceMinInterval = 10 * time.Millisecond

	// publishPaceMaxInterval bounds the wait from above, so a slow
	// publishing interval does not hold the next request minutes away
	// once data is due again.
	publishPaceMaxInterval = 5 * time.Second
)

// publishPaceInterval returns the wait between PublishRequests after an
// answer without data, or zero when there is no subscription to derive
// a wait from.
func (c *Client) publishPaceInterval() time.Duration {
	c.subMux.RLock()
	defer c.subMux.RUnlock()

	pace := time.Duration(0)
	for _, s := range c.subs {
		i := s.RevisedParameters().PublishingInterval
		if i <= 0 {
			i = publishPaceMinInterval
		}
		if pace == 0 || i < pace {
			pace = i
		}
	}
	if pace == 0 {
		return 0
	}
	pace /= publishPaceDivisor
	if pace < publishPaceMinInterval {
		pace = publishPaceMinInterval
	}
	if pace > publishPaceMaxInterval {
		pace = publishPaceMaxInterval
	}
	return pace
}

// pacePublish delays the publish loop after an answer without data, see
// publishPaceInterval. It is a no-op after answers with data and when no
// subscription is registered.
func (c *Client) pacePublish(ctx context.Context) error {
	if c.publishSawData {
		return nil
	}
	if pace := c.publishPaceInterval(); pace > 0 {
		if wait := pace - time.Since(c.publishAt); wait > 0 {
			dlog := debug.NewPrefixLogger("publish: ")
			dlog.Printf("pacing publish loop for %v", wait)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-c.wakech:
				// A wake-up means the pause/resume state changed. Send now
				// and let the loop re-evaluate it at the top of its next
				// iteration.
			case <-time.After(wait):
			}
		}
	}
	return nil
}

// publish sends a publish request and handles the response.
func (c *Client) publish(ctx context.Context) error {
	dlog := debug.NewPrefixLogger("publish: ")

	if err := c.pacePublish(ctx); err != nil {
		return err
	}

	c.subMux.RLock()
	dlog.Printf("pendingAcks=%s", debug.ToJSON(c.pendingAcks))
	c.subMux.RUnlock()

	// Record the send time and assume an answer without data; the
	// default case below sets publishSawData again when the answer
	// carries some.
	c.publishSawData = false
	c.publishAt = time.Now()

	// send the next publish request
	// note that res contains data even if an error was returned
	res, fault, err := c.sendPublishRequest(ctx)
	stats.RecordError(err)
	switch {
	case err == io.EOF:
		dlog.Printf("eof: pausing publish loop")
		return err

	case err == ua.StatusBadSessionNotActivated:
		dlog.Printf("error: session not active. pausing publish loop")
		return err

	case err == ua.StatusBadSessionIDInvalid:
		dlog.Printf("error: session not valid. pausing publish loop")
		return err

	case err == ua.StatusBadServerNotConnected:
		dlog.Printf("error: no connection. pausing publish loop")
		return err

	case err == ua.StatusBadSequenceNumberUnknown:
		// todo(fs): this should only happen per in the status codes
		// todo(fs): lets log this here to see
		dlog.Printf("error: this should only happen when ACK'ing results: %s", err)

	case err == ua.StatusBadTooManyPublishRequests:
		// todo(fs): we have sent too many publish requests
		// todo(fs): we need to slow down
		dlog.Printf("error: sleeping for one second: %s", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}

	case err == ua.StatusBadTimeout:
		// ignore and continue the loop
		dlog.Printf("error: ignoring: %s", err)

	case err == ua.StatusBadNoSubscription:
		// All subscriptions have been deleted, but the publishing loop is still running
		// We should pause publishing until a subscription has been created
		dlog.Printf("error: no subscriptions but the publishing loop is still running: %s", err)
		return err

	case fault != ua.StatusOK && !servicefault.ChannelLost(fault):
		// The fault is the server's answer to this Publish alone
		// (OPC 10000-4 §5.3): the statuses that take the channel or the
		// session away are handled above or park below, and every other
		// one - Bad_TooManyOperations, Bad_ServiceUnsupported and their
		// like - leaves both usable, so slow down and keep publishing
		// rather than parking the loop, which nothing but a later
		// Subscribe or reconnect would resume.
		// res is set only when the server answered with a PublishResponse
		// body carrying a Bad ServiceResult; a real ServiceFault body
		// never assigns into it.
		if res != nil {
			if res.SubscriptionID == 0 {
				c.notifyAllSubscriptionsOfError(ctx, err)
			} else {
				c.notifySubscriptionOfError(ctx, res.SubscriptionID, err)
			}
		}
		// The one-second pause is a flat retry on purpose, matching
		// the Bad_TooManyPublishRequests arm above, so a server that
		// faults every Publish gets one Publish a second.
		dlog.Printf("error: continuing publish loop: %s", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}

	case err != nil && res != nil:
		// irrecoverable error
		// todo(fs): do we need to stop and forget the subscription?
		if res.SubscriptionID == 0 {
			c.notifyAllSubscriptionsOfError(ctx, err)
		} else {
			c.notifySubscriptionOfError(ctx, res.SubscriptionID, err)
		}
		dlog.Printf("error: %s", err)
		return err

	case err != nil:
		dlog.Printf("error: unexpected error. Do we need to stop the publish loop?: %s", err)
		return err

	default:
		c.subMux.Lock()
		// The list is prepared after the server processed the acknowledgements
		// this response answers (Part 4, 5.14.5.2), so record it before
		// handleAcks reads those acknowledgements' results: it describes the
		// retransmission queue as it is now.
		c.recordAvailSeqs_NeedsSubMuxLock(res.SubscriptionID, res.AvailableSequenceNumbers)

		// handle pending acks for all subscriptions
		c.handleAcks_NeedsSubMuxLock(res.Results)

		sub, ok := c.subs[res.SubscriptionID]
		if !ok {
			c.subMux.Unlock()
			// todo(fs): should we return an error here?
			dlog.Printf("error: unknown subscription %d", res.SubscriptionID)
			return nil
		}

		// The answer carries data unless it is a keep-alive, see
		// handleNotification_NeedsSubMuxLock.
		c.publishSawData = len(res.NotificationMessage.NotificationData) > 0

		// handle the publish response for a specific subscription
		dup := c.handleNotification_NeedsSubMuxLock(sub, res)
		c.subMux.Unlock()

		if dup {
			return nil
		}

		c.notifySubscription(ctx, sub, res.SubscriptionID, res.NotificationMessage)
		dlog.Printf("notif: %d", res.NotificationMessage.SequenceNumber)
	}

	return nil
}

func (c *Client) handleAcks_NeedsSubMuxLock(res []ua.StatusCode) {
	dlog := debug.NewPrefixLogger("publish: ")

	// we assume that the number of results in the response match
	// the number of pending acks from the previous PublishRequest.
	if len(c.pendingAcks) != len(res) {
		dlog.Printf("error: got %d results for pending ACKs but want %d", len(res), len(c.pendingAcks))
		c.pendingAcks = []*ua.SubscriptionAcknowledgement{}
	}

	// find the messages which we have received but which we have not acked.
	var notAcked []*ua.SubscriptionAcknowledgement
	for i, ack := range c.pendingAcks {
		err := res[i]
		switch err {
		case ua.StatusOK:
			// message ack'ed
		case ua.StatusBadSubscriptionIDInvalid:
			// old subscription id -> skip
			dlog.Printf("error: subscription id invalid. skipping: %s", err)
		case ua.StatusBadSequenceNumberUnknown:
			// server does not have the message in its retransmission queue anymore
			dlog.Printf("error: notif %d/%d not on server anymore: %s", ack.SubscriptionID, ack.SequenceNumber, err)
		default:
			// otherwise, we try to ack again
			notAcked = append(notAcked, ack)
			dlog.Printf("retrying to ACK notif %d/%d: %s", ack.SubscriptionID, ack.SequenceNumber, err)
		}
	}
	c.pendingAcks = notAcked
	dlog.Printf("notAcked=%v", notAcked)
}

// recordAvailSeqs_NeedsSubMuxLock stores seqs as the sequence numbers the
// server most recently reported as available for retransmission for the
// subscription, replacing any earlier report: the list describes the
// retransmission queue as it is now, not cumulatively (Part 4, 5.14.5.2).
// Subscriptions the client does not have are not recorded, so the map holds
// no entry for a subscription that was never registered or was forgotten.
func (c *Client) recordAvailSeqs_NeedsSubMuxLock(subID uint32, seqs []uint32) {
	if _, ok := c.subs[subID]; !ok {
		return
	}
	c.availSeqs[subID] = seqs
}

// recordTransferredSeqs stores the retransmission queue each transferred
// subscription still has, as the TransferSubscriptions results reported it
// (Part 4, 5.14.7.2). Called on the transfer's answer, it replaces the reports
// recorded from Publish responses before the reconnect, which may no longer
// hold: the queue can have changed while the connection was down.
func (c *Client) recordTransferredSeqs(availableSeqs map[uint32][]uint32) {
	c.subMux.Lock()
	defer c.subMux.Unlock()
	for id, seqs := range availableSeqs {
		c.recordAvailSeqs_NeedsSubMuxLock(id, seqs)
	}
}

// filterAcks_NeedsSubMuxLock drops the pending acknowledgements the server can
// no longer accept, so that we do not provoke BadSequenceNumberUnknown.
//
// An acknowledgement is sent only while the latest report for its subscription
// was non-empty. Part 4, 5.14.5.2: an empty availableSequenceNumbers means the
// server keeps no retransmission queue and the client should not acknowledge;
// Part 4, 5.14.1.1: while the list is non-empty the client is required to
// acknowledge the notifications it receives. A report is missing only for a
// subscription the client forgot — an acknowledgement is queued only in the
// same step that records the report of the response that carried its
// notification — so the missing entry retires the acknowledgements of a
// subscription whose retransmission queue is gone, e.g. one the client
// recreated on a reconnect.
//
// A sequence number missing from a non-empty report is not proof the server
// dropped it: the spec calls the list diagnostic, and withholding the
// acknowledgement would leave the notification in the server's queue. Such an
// acknowledgement is sent, and the server's Bad_SequenceNumberUnknown answer
// drops that one acknowledgement and costs nothing else.
func (c *Client) filterAcks_NeedsSubMuxLock() []*ua.SubscriptionAcknowledgement {
	dlog := debug.NewPrefixLogger("publish: ")

	kept := make([]*ua.SubscriptionAcknowledgement, 0, len(c.pendingAcks))
	for _, ack := range c.pendingAcks {
		if len(c.availSeqs[ack.SubscriptionID]) == 0 {
			dlog.Printf("server retains nothing for sub %d, skipping ack of notif %d",
				ack.SubscriptionID, ack.SequenceNumber)
			continue
		}
		kept = append(kept, ack)
	}
	return kept
}

func (c *Client) handleNotification_NeedsSubMuxLock(sub *Subscription, res *ua.PublishResponse) (alreadyDelivered bool) {
	dlog := debug.NewPrefixLogger("publish: sub %d: ", res.SubscriptionID)

	// keep-alive message
	if len(res.NotificationMessage.NotificationData) == 0 {
		// todo(fs): do we care about the next sequence number?
		sub.nextSeq = res.NotificationMessage.SequenceNumber
		return false
	}

	// The server re-sends a notification whose acknowledgement never took
	// effect, e.g. because the connection dropped while it was in flight
	// (Part 4, 5.14.1.1). Acknowledge the repeat, so the server can drop it
	// from its retransmission queue, but do not deliver it twice.
	if seqAlreadyDelivered(sub.lastSeq, res.NotificationMessage.SequenceNumber) {
		dlog.Printf("error: notif %d was already delivered, last notif was %d. Acknowledging and discarding it",
			res.NotificationMessage.SequenceNumber, sub.lastSeq)
		c.pendingAcks = append(c.pendingAcks, &ua.SubscriptionAcknowledgement{
			SubscriptionID: res.SubscriptionID,
			SequenceNumber: res.NotificationMessage.SequenceNumber,
		})
		return true
	}

	if res.NotificationMessage.SequenceNumber != sub.nextSeq {
		dlog.Printf("error: got notif %d but was expecting notif %d. Data loss?", res.NotificationMessage.SequenceNumber, sub.nextSeq)
	}

	sub.lastSeq = res.NotificationMessage.SequenceNumber
	sub.nextSeq = sub.lastSeq + 1
	c.pendingAcks = append(c.pendingAcks, &ua.SubscriptionAcknowledgement{
		SubscriptionID: res.SubscriptionID,
		SequenceNumber: res.NotificationMessage.SequenceNumber,
	})
	return false
}

// seqAlreadyDelivered reports whether seq names a notification the client
// has already delivered, given lastSeq, the highest sequence number it has
// delivered for the subscription. A server assigns the numbers in order and
// they wrap from 2^32-1 back to 1 (Part 4, 5.14.1.1), so compare them on
// ring: a number at or behind lastSeq was delivered before.
func seqAlreadyDelivered(lastSeq, seq uint32) bool {
	return seq == lastSeq || seq-lastSeq > 0x80000000
}

// advanceSeq_NeedsSubMuxLock moves the subscription's sequence number
// watermark to the number a Republish returned, but never backwards on
// the ring. A Publish still in flight when the publish loop paused may
// have delivered a higher number than the one the walk restores behind
// it, and a watermark moved back to that lower number would let a later
// re-send of the higher one pass seqAlreadyDelivered and be delivered
// twice. The caller must hold the client's subMux, the lock the publish
// loop writes lastSeq and nextSeq under.
func (sub *Subscription) advanceSeq_NeedsSubMuxLock(seq uint32) {
	if !seqAlreadyDelivered(sub.lastSeq, seq) {
		sub.lastSeq = seq
	}
	sub.nextSeq = sub.lastSeq + 1
}

func (c *Client) sendPublishRequest(ctx context.Context) (*ua.PublishResponse, ua.StatusCode, error) {
	dlog := debug.NewPrefixLogger("publish: ")

	// Write lock: the filtered result is stored back into c.pendingAcks. It
	// has to be stored back rather than only filtering the outgoing copy,
	// because handleAcks_NeedsSubMuxLock pairs results with pending acks by
	// index and clears the whole queue when the two lengths disagree.
	c.subMux.Lock()
	c.pendingAcks = c.filterAcks_NeedsSubMuxLock()
	req := &ua.PublishRequest{
		SubscriptionAcknowledgements: c.pendingAcks,
	}
	if req.SubscriptionAcknowledgements == nil {
		req.SubscriptionAcknowledgements = []*ua.SubscriptionAcknowledgement{}
	}
	c.subMux.Unlock()

	dlog.Printf("PublishRequest: %s", debug.ToJSON(req))
	var res *ua.PublishResponse
	// fault is the ServiceResult the answer carried when the server
	// faulted this Publish, and StatusOK when it answered with anything
	// else or with nothing at all. The secure channel hands the response
	// to this handler and the status to the caller, so this is the one
	// place both are visible.
	var fault ua.StatusCode
	err := c.sendWithTimeout(ctx, req, c.publishTimeout(), func(v ua.Response) error {
		if v != nil {
			if h := v.Header(); h != nil && h.ServiceResult != ua.StatusOK {
				fault = h.ServiceResult
			}
		}
		return safeAssign(v, &res)
	})
	stats.RecordError(err)
	dlog.Printf("PublishResponse: %s", debug.ToJSON(res))
	return res, fault, err
}
