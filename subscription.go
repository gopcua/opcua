package opcua

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/gopcua/opcua/debug"
	"github.com/gopcua/opcua/errors"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/stats"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uasc"
)

const (
	DefaultSubscriptionMaxNotificationsPerPublish = 10000
	DefaultSubscriptionLifetimeCount              = 10000
	DefaultSubscriptionMaxKeepAliveCount          = 3000
	DefaultSubscriptionInterval                   = 100 * time.Millisecond
	DefaultSubscriptionPriority                   = 0
)

type Subscription struct {
	// SubscriptionID is retained for compatibility. Use ID for concurrent access.
	SubscriptionID uint32
	// The Revised* fields are retained for compatibility. Use
	// RevisedParameters for concurrent access.
	RevisedPublishingInterval time.Duration
	RevisedLifetimeCount      uint32
	RevisedMaxKeepAliveCount  uint32
	Notifs                    chan<- *PublishNotificationData
	params                    *SubscriptionParameters
	paramsMu                  sync.Mutex
	// generation counts the client's recreations of the subscription
	// (guarded by paramsMu). A server restart can hand the replacement the
	// old numeric ID, so only the generation tells the two apart.
	generation uint64
	// recreateMu is held for writing while the client recreates the
	// subscription; a cleanup of monitored items holds it for reading, so
	// its check and its delete cannot straddle a recreation.
	recreateMu sync.RWMutex
	items      map[uint32]*monitoredItem
	itemsMu    sync.Mutex
	lastSeq    uint32
	nextSeq    uint32
	c          ClientInterface
}

type SubscriptionParameters struct {
	Interval                   time.Duration
	LifetimeCount              uint32
	MaxKeepAliveCount          uint32
	MaxNotificationsPerPublish uint32
	Priority                   uint8
}

// RevisedSubscriptionParameters holds the subscription parameters as the
// server revised them in its last CreateSubscription or ModifySubscription
// response.
type RevisedSubscriptionParameters struct {
	PublishingInterval time.Duration
	LifetimeCount      uint32
	MaxKeepAliveCount  uint32
}

type monitoredItem struct {
	req *ua.MonitoredItemCreateRequest
	res *ua.MonitoredItemCreateResult
	ts  ua.TimestampsToReturn
}

func NewMonitoredItemCreateRequestWithDefaults(nodeID *ua.NodeID, attributeID ua.AttributeID, clientHandle uint32) *ua.MonitoredItemCreateRequest {
	if attributeID == 0 {
		attributeID = ua.AttributeIDValue
	}
	return &ua.MonitoredItemCreateRequest{
		ItemToMonitor: &ua.ReadValueID{
			NodeID:       nodeID,
			AttributeID:  attributeID,
			DataEncoding: &ua.QualifiedName{},
		},
		MonitoringMode: ua.MonitoringModeReporting,
		RequestedParameters: &ua.MonitoringParameters{
			ClientHandle:     clientHandle,
			DiscardOldest:    true,
			Filter:           nil,
			QueueSize:        10,
			SamplingInterval: 0.0,
		},
	}
}

type PublishNotificationData struct {
	SubscriptionID uint32
	Error          error
	Value          interface{}
}

// ID returns the current server-assigned subscription ID. It may change when
// automatic reconnect recreates the subscription.
func (s *Subscription) ID() uint32 {
	s.paramsMu.Lock()
	defer s.paramsMu.Unlock()
	return s.SubscriptionID
}

// idAndGeneration returns ID and the recreation generation in one step.
func (s *Subscription) idAndGeneration() (uint32, uint64) {
	s.paramsMu.Lock()
	defer s.paramsMu.Unlock()
	return s.SubscriptionID, s.generation
}

// Cancel stops the subscription and removes it
// from the client and the server.
func (s *Subscription) Cancel(ctx context.Context) error {
	stats.Subscription().Add("Cancel", 1)
	s.c.ForgetSubscription(ctx, s.ID())
	return s.delete(ctx)
}

// delete removes the subscription from the server.
func (s *Subscription) delete(ctx context.Context) error {
	req := &ua.DeleteSubscriptionsRequest{
		SubscriptionIDs: []uint32{s.ID()},
	}

	var res *ua.DeleteSubscriptionsResponse
	err := s.c.Send(ctx, req, func(v ua.Response) error {
		return safeAssign(v, &res)
	})

	if err != nil {
		return err
	}
	// Part 4, 5.14.8.2: the size and order of the results match
	// the subscriptionIds in the request.
	if err := checkResultCount(len(res.Results), 1); err != nil {
		return err
	}
	if res.Results[0] == ua.StatusOK {
		s.itemsMu.Lock()
		s.items = make(map[uint32]*monitoredItem)
		s.itemsMu.Unlock()
		return nil
	}
	return res.Results[0]
}

func (s *Subscription) ModifySubscription(ctx context.Context, params SubscriptionParameters) (*ua.ModifySubscriptionResponse, error) {
	stats.Subscription().Add("ModifySubscription", 1)

	params.setDefaults()
	req := &ua.ModifySubscriptionRequest{
		SubscriptionID:              s.ID(),
		RequestedPublishingInterval: float64(params.Interval.Milliseconds()),
		RequestedLifetimeCount:      params.LifetimeCount,
		RequestedMaxKeepAliveCount:  params.MaxKeepAliveCount,
		MaxNotificationsPerPublish:  params.MaxNotificationsPerPublish,
		Priority:                    params.Priority,
	}

	var res *ua.ModifySubscriptionResponse
	err := s.c.Send(ctx, req, func(v ua.Response) error {
		return safeAssign(v, &res)
	})

	if err != nil {
		return nil, err
	}

	// Update the parameters and the revised parameters under the same
	// lock: a reader that takes paramsMu must see the pair from one
	// server response, and both readers take it — publishTimeout here,
	// publishPaceInterval from the publish goroutine.
	s.paramsMu.Lock()
	s.params = &params
	s.RevisedPublishingInterval = time.Duration(res.RevisedPublishingInterval) * time.Millisecond
	s.RevisedLifetimeCount = res.RevisedLifetimeCount
	s.RevisedMaxKeepAliveCount = res.RevisedMaxKeepAliveCount
	s.paramsMu.Unlock()

	return res, nil
}

// Monitor creates monitored items and retains only successful, structurally valid results.
func (s *Subscription) Monitor(ctx context.Context, ts ua.TimestampsToReturn, items ...*ua.MonitoredItemCreateRequest) (*ua.CreateMonitoredItemsResponse, error) {
	stats.Subscription().Add("Monitor", 1)
	stats.Subscription().Add("MonitoredItems", int64(len(items)))

	// Part 4, 5.13.2.2 CreateMonitoredItems Service Parameters
	subID, gen := s.idAndGeneration()
	req := &ua.CreateMonitoredItemsRequest{
		SubscriptionID:     subID,
		TimestampsToReturn: ts,
		ItemsToCreate:      items,
	}

	var res *ua.CreateMonitoredItemsResponse
	err := s.c.Send(ctx, req, func(v ua.Response) error {
		return safeAssign(v, &res)
	})

	// A failed request provides no usable item results.
	if err != nil {
		return nil, err
	}

	// Validate the complete response before locking or mutating reconnect state.
	if res == nil || res.ResponseHeader == nil {
		return nil, errors.New("monitor returned no response header")
	}

	// Service failures are not operation-level results.
	if res.ResponseHeader.ServiceResult != ua.StatusOK {
		return nil, res.ResponseHeader.ServiceResult
	}

	// Part 4 requires one result in request order for each requested item.
	if err := checkResultCount(len(res.Results), len(items)); err != nil {
		return nil, s.deleteUnreportedItems(ctx, subID, gen, res, err)
	}

	// Reject nil entries before an earlier valid entry can change the item map.
	for i, result := range res.Results {
		// A nil result cannot provide status or a server-assigned item identity.
		if result == nil {
			return nil, s.deleteUnreportedItems(ctx, subID, gen, res, errors.Errorf("monitor returned nil result at index %d", i))
		}
	}

	// Retain the lock only for publishing the validated successful item records.
	s.itemsMu.Lock()
	defer s.itemsMu.Unlock()

	// Rejected operations must not be replayed as accepted monitors on reconnect.
	for i, item := range items {
		result := res.Results[i]

		// A failed operation has no usable server-assigned monitored item ID.
		if result.StatusCode != ua.StatusOK {
			continue
		}
		s.items[result.MonitoredItemID] = &monitoredItem{
			req: item,
			res: result,
			ts:  ts,
		}
	}
	return res, nil
}

// deleteUnreportedItems deletes on the server the items a malformed
// CreateMonitoredItems reply reports as created. Monitor returns an error for
// such a reply and keeps none of its items, so a caller that retries would
// otherwise leave these behind on the server as duplicates. subID is the
// subscription the items were created on: when a reconnect has recreated the
// subscription since, its old items are gone with it and an ID in the reply
// may belong to a restored item, so nothing is deleted. An ID the subscription
// already monitors is left alone too. Items the server created but did not
// report cannot be found and stay until the subscription is deleted. gen is
// the recreation generation the items were created in: a server restart can
// give the replacement the old subID, and the cleanup holds recreateMu, so
// no recreation can start between its check and its delete.
//
// The delete gets its own request timeout, so a caller whose context expired
// with the reply still has the items removed. It returns cause, joined with
// an error when the cleanup failed or the server kept some of the items.
func (s *Subscription) deleteUnreportedItems(ctx context.Context, subID uint32, gen uint64, res *ua.CreateMonitoredItemsResponse, cause error) error {
	s.recreateMu.RLock()
	defer s.recreateMu.RUnlock()
	seen := make(map[uint32]bool)
	var ids []uint32
	s.itemsMu.Lock()
	for _, result := range res.Results {
		if result == nil || result.StatusCode != ua.StatusOK || seen[result.MonitoredItemID] {
			continue
		}
		seen[result.MonitoredItemID] = true
		if _, known := s.items[result.MonitoredItemID]; known {
			continue
		}
		ids = append(ids, result.MonitoredItemID)
	}
	s.itemsMu.Unlock()
	if len(ids) == 0 {
		return cause
	}
	if id, g := s.idAndGeneration(); id != subID || g != gen {
		return errors.Join(cause, errors.Errorf("subscription %d was recreated as %d: not deleting the %d monitored items the reply reported", subID, id, len(ids)))
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.c.RequestTimeout())
	defer cancel()
	req := &ua.DeleteMonitoredItemsRequest{
		SubscriptionID:   subID,
		MonitoredItemIDs: ids,
	}
	var dres *ua.DeleteMonitoredItemsResponse
	err := s.c.Send(ctx, req, func(v ua.Response) error {
		return safeAssign(v, &dres)
	})
	if err != nil {
		return errors.Join(cause, errors.Errorf("deleting the %d monitored items the reply reported: %w", len(ids), err))
	}
	if dres == nil || len(dres.Results) != len(ids) {
		return errors.Join(cause, errors.Errorf("deleting the %d monitored items the reply reported: malformed reply", len(ids)))
	}
	var kept []uint32
	for i, status := range dres.Results {
		// Bad_MonitoredItemIdInvalid: the server does not hold the item, which is what the delete is for.
		if status != ua.StatusOK && status != ua.StatusBadMonitoredItemIDInvalid {
			kept = append(kept, ids[i])
		}
	}
	if len(kept) > 0 {
		return errors.Join(cause, errors.Errorf("the server kept monitored items %v the reply reported", kept))
	}
	return cause
}

func (s *Subscription) Unmonitor(ctx context.Context, monitoredItemIDs ...uint32) (*ua.DeleteMonitoredItemsResponse, error) {
	stats.Subscription().Add("Unmonitor", 1)
	stats.Subscription().Add("UnmonitoredItems", int64(len(monitoredItemIDs)))

	req := &ua.DeleteMonitoredItemsRequest{
		MonitoredItemIDs: monitoredItemIDs,
		SubscriptionID:   s.ID(),
	}

	var res *ua.DeleteMonitoredItemsResponse
	err := s.c.Send(ctx, req, func(v ua.Response) error {
		return safeAssign(v, &res)
	})
	if err != nil {
		return nil, err
	}

	// remove monitored items
	s.itemsMu.Lock()
	for _, id := range monitoredItemIDs {
		delete(s.items, id)
	}
	s.itemsMu.Unlock()

	return res, nil
}

func (s *Subscription) ModifyMonitoredItems(ctx context.Context, ts ua.TimestampsToReturn, items ...*ua.MonitoredItemModifyRequest) (*ua.ModifyMonitoredItemsResponse, error) {
	stats.Subscription().Add("ModifyMonitoredItems", 1)
	stats.Subscription().Add("ModifiedMonitoredItems", int64(len(items)))

	subID := s.ID()
	var err error
	s.itemsMu.Lock()
	for _, item := range items {
		id := item.MonitoredItemID
		if _, exists := s.items[id]; !exists {
			err = fmt.Errorf("sub %d: cannot modify unknown monitored item id: %d", subID, id)
			break
		}
	}
	s.itemsMu.Unlock()

	if err != nil {
		return nil, err
	}

	req := &ua.ModifyMonitoredItemsRequest{
		SubscriptionID:     subID,
		TimestampsToReturn: ts,
		ItemsToModify:      items,
	}
	var res *ua.ModifyMonitoredItemsResponse

	err = s.c.Send(ctx, req, func(v ua.Response) error {

		return safeAssign(v, &res)
	})
	if err != nil {
		return nil, err
	}

	// Part 4, 5.13.4.2: the size and order of the results match the size
	// and order of itemsToModify.
	if err := checkResultCount(len(res.Results), len(items)); err != nil {
		return nil, err
	}

	// update monitored items
	s.itemsMu.Lock()
	for i, res := range res.Results {
		if res.StatusCode != ua.StatusOK {
			continue
		}

		id := req.ItemsToModify[i].MonitoredItemID
		item := s.items[id]
		item.ts = req.TimestampsToReturn
		item.req.RequestedParameters = req.ItemsToModify[i].RequestedParameters
		item.res.StatusCode = res.StatusCode
		item.res.RevisedSamplingInterval = res.RevisedSamplingInterval
		item.res.RevisedQueueSize = res.RevisedQueueSize
		item.res.FilterResult = res.FilterResult
	}
	s.itemsMu.Unlock()

	return res, nil
}

func (s *Subscription) SetMonitoringMode(ctx context.Context, monitoringMode ua.MonitoringMode, monitoredItemIDs ...uint32) (*ua.SetMonitoringModeResponse, error) {
	stats.Subscription().Add("SetMonitoringMode", 1)
	stats.Subscription().Add("SetMonitoringModeMonitoredItems", int64(len(monitoredItemIDs)))

	subID := s.ID()
	var err error
	s.itemsMu.Lock()
	for _, id := range monitoredItemIDs {
		if _, exists := s.items[id]; !exists {
			err = fmt.Errorf("sub %d: cannot set monitoring mode for unknown monitored item id: %d", subID, id)
			break
		}
	}
	s.itemsMu.Unlock()

	if err != nil {
		return nil, err
	}

	req := &ua.SetMonitoringModeRequest{
		SubscriptionID:   subID,
		MonitoringMode:   monitoringMode,
		MonitoredItemIDs: monitoredItemIDs,
	}
	var res *ua.SetMonitoringModeResponse
	err = s.c.Send(ctx, req, func(v ua.Response) error {
		return safeAssign(v, &res)
	})
	if err != nil {
		return nil, err
	}

	return res, nil
}

// SetTriggering sends a request to the server to add and/or remove triggering links from a triggering item.
// To add links from a triggering item to an item to report provide the server assigned ID(s) in the `add` argument.
// To remove links from a triggering item to an item to report provide the server assigned ID(s) in the `remove` argument.
func (s *Subscription) SetTriggering(ctx context.Context, triggeringItemID uint32, add, remove []uint32) (*ua.SetTriggeringResponse, error) {
	stats.Subscription().Add("SetTriggering", 1)

	// Part 4, 5.13.5.2 SetTriggering Service Parameters
	req := &ua.SetTriggeringRequest{
		SubscriptionID:   s.ID(),
		TriggeringItemID: triggeringItemID,
		LinksToAdd:       add,
		LinksToRemove:    remove,
	}

	var res *ua.SetTriggeringResponse
	err := s.c.Send(ctx, req, func(v ua.Response) error {
		return safeAssign(v, &res)
	})
	return res, err
}

// RevisedParameters returns the parameters the server revised for the
// subscription. They may change when ModifySubscription runs or when automatic
// reconnect recreates the subscription; the three values always come from the
// same server response.
func (s *Subscription) RevisedParameters() RevisedSubscriptionParameters {
	s.paramsMu.Lock()
	defer s.paramsMu.Unlock()
	return RevisedSubscriptionParameters{
		PublishingInterval: s.RevisedPublishingInterval,
		LifetimeCount:      s.RevisedLifetimeCount,
		MaxKeepAliveCount:  s.RevisedMaxKeepAliveCount,
	}
}

func (s *Subscription) publishTimeout() time.Duration {
	revised := s.RevisedParameters()
	keepAlive := time.Duration(revised.MaxKeepAliveCount) * revised.PublishingInterval
	// The timeout below is one and a half keep-alive periods, so this cap
	// keeps it, and the timeoutHint the Publish carries, within MaxTimeout.
	if keepAlive > uasc.MaxTimeout/3*2 {
		return uasc.MaxTimeout
	}
	// Half a keep-alive period of headroom, so an answer the server sends late is still received.
	timeout := keepAlive + keepAlive/2
	if requestTimeout := s.c.RequestTimeout(); timeout < requestTimeout {
		return requestTimeout
	}
	return timeout
}

func (s *Subscription) notify(ctx context.Context, data *PublishNotificationData) {
	select {
	case <-ctx.Done():
		return
	case s.Notifs <- data:
	}
}

// Stats returns a diagnostic struct with metadata about the current subscription
func (s *Subscription) Stats(ctx context.Context) (*ua.SubscriptionDiagnosticsDataType, error) {
	subscriptionID := s.ID()
	// TODO(kung-foo): once browsing feature is merged, attempt to get direct access to the
	// diagnostics node. for example, Prosys lists them like:
	// i=2290/ns=1;g=918ee6f4-2d25-4506-980d-e659441c166d
	// maybe cache the nodeid to speed up future stats queries
	node := s.c.Node(ua.NewNumericNodeID(0, id.Server_ServerDiagnostics_SubscriptionDiagnosticsArray))
	v, err := node.Value(ctx)
	if err != nil {
		return nil, err
	}

	if v == nil {
		return nil, errors.Errorf("empty SubscriptionDiagnostics for sub=%d", subscriptionID)
	}

	eos, ok := v.Value().([]*ua.ExtensionObject)
	if !ok {
		return nil, errors.Errorf("invalid type for SubscriptionDiagnosticsArray. Want []*ua.ExtensionObject. subID=%d nodeID=%s type=%T", subscriptionID, node.String(), v.Value())
	}

	for _, eo := range eos {
		stat, ok := eo.Value.(*ua.SubscriptionDiagnosticsDataType)
		if !ok {
			continue
		}

		if stat.SubscriptionID == subscriptionID {
			return stat, nil
		}
	}

	return nil, errors.Errorf("unable to find SubscriptionDiagnostics for sub=%d", subscriptionID)
}

func (p *SubscriptionParameters) setDefaults() {
	if p.MaxNotificationsPerPublish == 0 {
		p.MaxNotificationsPerPublish = DefaultSubscriptionMaxNotificationsPerPublish
	}
	if p.LifetimeCount == 0 {
		p.LifetimeCount = DefaultSubscriptionLifetimeCount
	}
	if p.MaxKeepAliveCount == 0 {
		p.MaxKeepAliveCount = DefaultSubscriptionMaxKeepAliveCount
	}
	if p.Interval == 0 {
		p.Interval = DefaultSubscriptionInterval
	}
	if p.Priority == 0 {
		// DefaultSubscriptionPriority is 0 at the time of writing, so this redundant assignment is
		// made only to allow for a one-liner change of default priority should a need arise
		// and to explicitly expose the default priority as a constant
		p.Priority = DefaultSubscriptionPriority
	}
}

// recreate_delete is called by the client when it is trying to
// recreate an existing subscription. This function deletes the
// existing subscription from the server.
func (s *Subscription) recreate_delete(ctx context.Context) error {
	dlog := debug.NewPrefixLogger("sub %d: recreate_delete: ", s.ID())
	req := &ua.DeleteSubscriptionsRequest{
		SubscriptionIDs: []uint32{s.ID()},
	}
	var res *ua.DeleteSubscriptionsResponse
	_ = s.c.Send(ctx, req, func(v ua.Response) error {
		return safeAssign(v, &res)
	})
	dlog.Print("subscription deleted")
	return nil
}

// recreate_create is called by the client when it is trying to
// recreate an existing subscription. This function creates a
// new subscription with the same parameters as the previous one.
// The client registers the recreated subscription immediately afterwards.
func (s *Subscription) recreate_create(ctx context.Context) error {
	dlog := debug.NewPrefixLogger("sub %d: recreate_create: ", s.ID())

	s.paramsMu.Lock()
	params := s.params
	s.paramsMu.Unlock()

	req := &ua.CreateSubscriptionRequest{
		RequestedPublishingInterval: float64(params.Interval / time.Millisecond),
		RequestedLifetimeCount:      params.LifetimeCount,
		RequestedMaxKeepAliveCount:  params.MaxKeepAliveCount,
		PublishingEnabled:           true,
		MaxNotificationsPerPublish:  params.MaxNotificationsPerPublish,
		Priority:                    params.Priority,
	}
	var res *ua.CreateSubscriptionResponse
	err := s.c.Send(ctx, req, func(v ua.Response) error {
		return safeAssign(v, &res)
	})
	if err != nil {
		dlog.Printf("failed to recreate subscription")
		return err
	}
	// todo (unknownet): check if necessary
	if status := res.ResponseHeader.ServiceResult; status != ua.StatusOK {
		return status
	}
	dlog.Printf("recreated as subscription %d", res.SubscriptionID)
	dlog.SetPrefix(fmt.Sprintf("sub %d: recreate: ", res.SubscriptionID))

	s.paramsMu.Lock()
	s.SubscriptionID = res.SubscriptionID
	s.RevisedPublishingInterval = time.Duration(res.RevisedPublishingInterval) * time.Millisecond
	s.RevisedLifetimeCount = res.RevisedLifetimeCount
	s.RevisedMaxKeepAliveCount = res.RevisedMaxKeepAliveCount
	s.paramsMu.Unlock()
	s.lastSeq = 0
	s.nextSeq = 1

	return nil
}

// recreate_monitoredItems restores monitored items after the recreated
// subscription has been registered by the client.
//
// Part 4, 5.13.2.4 (Table 65) defines the status code of a
// MonitoredItemCreateResult as an operation-level result for that item: an
// item the server rejects, e.g. with Bad_NodeIdUnknown because the node is
// gone, does not fail the restore. It is dropped and logged and the remaining
// items are restored.
func (s *Subscription) recreate_monitoredItems(ctx context.Context) error {
	dlog := debug.NewPrefixLogger("sub %d: recreate_monitoredItems: ", s.ID())

	// Sort by timestamp to return
	itemsByTimestamps := make(map[ua.TimestampsToReturn][]*ua.MonitoredItemCreateRequest)
	s.itemsMu.Lock()
	for _, mi := range s.items {
		itemsByTimestamps[mi.ts] = append(itemsByTimestamps[mi.ts], mi.req)
	}
	prevCount := len(s.items)
	s.itemsMu.Unlock()

	// the previous items stay in place until every request has been answered so
	// that a failed request leaves them for the next reconnect attempt to send.
	restored := make(map[uint32]*monitoredItem, prevCount)

	for ts, items := range itemsByTimestamps {
		req := &ua.CreateMonitoredItemsRequest{
			SubscriptionID:     s.ID(),
			TimestampsToReturn: ts,
			ItemsToCreate:      items,
		}

		var res *ua.CreateMonitoredItemsResponse
		err := s.c.Send(ctx, req, func(v ua.Response) error {
			return safeAssign(v, &res)
		})
		if err != nil {
			dlog.Printf("failed to create monitored items: %v", err)
			return err
		}

		// Part 4, 5.13.2.2: the size and order of the results match the size
		// and order of itemsToCreate.
		if err := checkResultCount(len(res.Results), len(items)); err != nil {
			// wrap the status to keep the subscription id and the counts
			// in the recreate diagnostics.
			return errors.Errorf("sub %d: got %d results for %d monitored items: %w",
				s.ID(), len(res.Results), len(items), err)
		}

		for i, item := range items {
			result := res.Results[i]
			if status := result.StatusCode; status != ua.StatusOK {
				// not dlog: losing a monitored item across a reconnect is
				// data the caller stops receiving, so it has to be visible
				// without debug logging turned on.
				log.Printf("sub %d: dropping monitored item %s on recreate: %v", s.ID(), monitoredNodeID(item), status)
				continue
			}
			restored[result.MonitoredItemID] = &monitoredItem{
				req: item,
				res: result,
				ts:  ts,
			}
		}
	}

	s.itemsMu.Lock()
	s.items = restored
	s.itemsMu.Unlock()

	if len(restored) != prevCount {
		dlog.Printf("recreated with %d of %d monitored items", len(restored), prevCount)
		return nil
	}
	dlog.Printf("subscription successfully recreated")

	return nil
}

// monitoredNodeID returns the node id a monitored item watches for logging.
func monitoredNodeID(item *ua.MonitoredItemCreateRequest) *ua.NodeID {
	if item == nil || item.ItemToMonitor == nil {
		return nil
	}
	return item.ItemToMonitor.NodeID
}
