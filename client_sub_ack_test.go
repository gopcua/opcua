package opcua

import (
	"context"
	"testing"

	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

func testAck(sub, seq uint32) *ua.SubscriptionAcknowledgement {
	return &ua.SubscriptionAcknowledgement{SubscriptionID: sub, SequenceNumber: seq}
}

func TestRecordAvailSeqs(t *testing.T) {
	c := &Client{
		subs:      map[uint32]*Subscription{7: {SubscriptionID: 7}},
		availSeqs: map[uint32][]uint32{},
	}

	c.recordAvailSeqs_NeedsSubMuxLock(7, []uint32{3, 4})
	require.Equal(t, []uint32{3, 4}, c.availSeqs[7])

	// A later report replaces the earlier one: it describes the server's
	// current retransmission queue, it is not cumulative.
	c.recordAvailSeqs_NeedsSubMuxLock(7, []uint32{5})
	require.Equal(t, []uint32{5}, c.availSeqs[7])

	// A server that retains nothing reports the empty list.
	c.recordAvailSeqs_NeedsSubMuxLock(7, nil)
	require.Empty(t, c.availSeqs[7])

	// A subscription the client does not have is not recorded, so the map
	// holds no entry for a subscription that was never registered or was
	// forgotten.
	c.recordAvailSeqs_NeedsSubMuxLock(9, []uint32{1})
	require.NotContains(t, c.availSeqs, 9)
}

func TestFilterAcks(t *testing.T) {
	t.Run("sends acks while the server reports a non-empty queue", func(t *testing.T) {
		c := &Client{
			availSeqs:   map[uint32][]uint32{7: {4}},
			pendingAcks: []*ua.SubscriptionAcknowledgement{testAck(7, 3), testAck(7, 4)},
		}
		require.Equal(t, []*ua.SubscriptionAcknowledgement{testAck(7, 3), testAck(7, 4)},
			c.filterAcks_NeedsSubMuxLock())
	})

	t.Run("drops acks when the server retains nothing", func(t *testing.T) {
		// Part 4, 5.14.5.2: "If the list is empty, the Client should not
		// acknowledge sequence numbers."
		c := &Client{
			availSeqs:   map[uint32][]uint32{7: {}},
			pendingAcks: []*ua.SubscriptionAcknowledgement{testAck(7, 3)},
		}
		require.Empty(t, c.filterAcks_NeedsSubMuxLock())
	})

	t.Run("drops acks of a subscription with no report", func(t *testing.T) {
		// An acknowledgement is queued only in the same step that records
		// the report of the response that carried its notification, so a
		// missing report means the subscription was forgotten and the
		// acknowledgements name a retransmission queue that is gone, e.g.
		// after the client recreated the subscription on a reconnect.
		c := &Client{
			availSeqs:   map[uint32][]uint32{},
			pendingAcks: []*ua.SubscriptionAcknowledgement{testAck(7, 3)},
		}
		require.Empty(t, c.filterAcks_NeedsSubMuxLock())
	})
}

// TestHandleAcksDropsRejectedAck guards the property the filtering rests on:
// one Bad_SequenceNumberUnknown answers one acknowledgement (Part 4,
// 5.14.5.2 pairs the results with the acknowledgements one to one) and drops
// it, so a stale acknowledgement costs itself and nothing else.
func TestHandleAcksDropsRejectedAck(t *testing.T) {
	c := &Client{
		pendingAcks: []*ua.SubscriptionAcknowledgement{testAck(7, 3), testAck(7, 4)},
	}
	c.handleAcks_NeedsSubMuxLock([]ua.StatusCode{
		ua.StatusBadSequenceNumberUnknown,
		ua.StatusOK,
	})
	require.Empty(t, c.pendingAcks)
}

// TestForgetSubscriptionRetiresAcks guards the recreate path of the
// KEPServerEX loop: the replacement subscription can get the old numeric id
// back, so the acknowledgements still queued for the old subscription must
// not be sent to it.
func TestForgetSubscriptionRetiresAcks(t *testing.T) {
	c := &Client{
		subs:        map[uint32]*Subscription{7: {SubscriptionID: 7}},
		availSeqs:   map[uint32][]uint32{7: {3}},
		pendingAcks: []*ua.SubscriptionAcknowledgement{testAck(7, 3)},
		wakech:      make(chan struct{}, 1),
	}
	c.forgetSubscription_NeedsSubMuxLock(context.Background(), 7)
	require.NotContains(t, c.availSeqs, 7)
	require.Empty(t, c.filterAcks_NeedsSubMuxLock())
}

// TestRecordTransferredSeqs guards the record the reconnect writes on the
// transfer's answer: the reports collected before the reconnect are stale,
// and Part 4, 5.14.7.2 has the TransferSubscriptions result name what the
// retransmission queue still holds, so the acknowledgements queued before
// the reconnect are filtered against that.
func TestRecordTransferredSeqs(t *testing.T) {
	c, err := NewClient("opc.tcp://example.com:4840")
	require.NoError(t, err)
	stub := &stubClient{send: recreateResponder(4711, ua.StatusOK)}
	newTestSubscription(t, c, stub, 42)

	c.recordTransferredSeqs(map[uint32][]uint32{42: {2}, 8: {1}})
	require.Equal(t, []uint32{2}, c.availSeqs[42])
	// The subscription the client does not have gets no entry.
	require.NotContains(t, c.availSeqs, 8)
}
