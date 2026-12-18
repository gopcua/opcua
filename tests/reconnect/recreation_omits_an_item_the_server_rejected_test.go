//go:build conformance

// A client that puts its MonitoredItems back on a replacement subscription
// does not put back an item the server refused to create. OPC 10000-4 §6.7
// has the client create the replacement when the server disowns the old one
// - "If the Republish returns Bad_SubscriptionIdInvalid, then the Client
// needs to create a new Subscription" - and what goes on it is the
// MonitoredItems; §5.13.2.2 (Table 63) says what one of those is, on the
// monitoredItemId of a create result: "This parameter is present only if
// the statusCode indicates that the MonitoredItem was successfully
// created." An item answered with the operation-level Bad_NodeIdUnknown
// (§5.13.2.4, Table 65) was not created, so it is not one of the
// Subscription's MonitoredItems, and a create request for it on the
// replacement asks the server again for something it has already said it
// does not have. No conformance unit is named: v1.05 moved OPC 10000-7's
// units to the profiles website, and the clause is the table's own
// sentence.
//
// The row beside this one on the replacement is
// data_resumes_on_recreated_subscription_test.go, which scores that data
// arrives on it at all and reads only whether a CreateMonitoredItems
// followed the replacement; this row reads WHICH nodes that request asked
// to create. Whether the client replaces a disowned subscription at all is
// new_subscription_after_republish_returns_invalid_id_test.go's, and the
// two are separate: a client can replace the subscription and still put the
// wrong items on it.
//
// The scripted server is the one in
// data_resumes_on_recreated_subscription_test.go - every Republish answered
// Bad_SubscriptionIdInvalid, so the client has to create the replacement -
// with the RejectsMonitoredNode option, which this row owns: every create
// that names the option's node is answered with Bad_NodeIdUnknown and no
// server id, and the service call itself is answered Good, so the refusal
// travels only in the result, the way Table 63 and Table 65 say it does. The
// scenario is this row's own, because runScenario's shape monitors one item
// and the row needs the accepted node's stream live beside the refused one:
// two items are created in one call, the first the stream's node and the
// second the refused node. See harness.go.
//
// The row asserts every CreateMonitoredItems the client sends after the
// drop names the accepted node and not the refused one. It does not assert
// how many requests the recreation took, or that data resumed on the
// replacement, which is data_resumes_on_recreated_subscription_test.go's
// subject; and it does not assert what the client did with the refusal at
// creation time, which no wire reading can see - only that the item never
// comes back as a create request. A client that sent no create at all after
// the drop is declined rather than scored, and so is one whose create named
// neither node: it was never asked the question, and a row that scored its
// silence would score nothing. The arm keys on the presence of the refused
// node in the request, a presence a fixed client does not show, and that
// presence is itself the misbehaviour, so the row carries no further arm
// for it.
//
// The reference stacks, read from source and not run: open62541's
// Client_MonitoredItems_create (src/client/ua_client_subscriptions.c)
// deletes the client-side MonitoredItem when a create result's status is
// not Good, so a refused item never reaches a list it could be replayed
// from; node-opcua's ClientMonitoredItemImpl._after_create
// (packages/node-opcua-client/source/private/client_monitored_item_impl.ts)
// terminates the item and takes it out of the subscription's map when the
// status is bad, so the recreation that walks that map does not carry it
// either. Neither stack fails this row. Eclipse Milo and UA-.NETStandard
// were not read.

package reconnect

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

func TestRecreationOmitsAnItemTheServerRejected(t *testing.T) {
	// refusedNode is the node the run's server refuses to create an item
	// for. It has no place in harness.go's own state: the option is a node
	// the run chooses, and only this row chooses one.
	refusedNode := ua.NewStringNodeID(1, "reconnect.refused")

	run := runRefusedItemScenario(refusedNode)

	if why := setupFailed(run); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}
	if why := reconnectSetupFailed(run); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	accepted, refused := monitoredNode.String(), refusedNode.String()
	if why := recreationSetupFailed(run, accepted); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	nodes := recreatedNodes(run)

	if !slices.Contains(nodes, refused) {
		t.Logf("the client replaced the disowned subscription and asked the replacement to carry %v, "+
			"and the item the server refused to create was not among them", nodes)
		return
	}
	t.Errorf("the server refused to create %s and said so in the create result's statusCode, "+
		"and the client asked the replacement subscription to carry it anyway (%v)", refused, nodes)
}

// runRefusedItemScenario drives the drop run's shape with two items where
// runScenario drives it with one: the stream's node and a node the server
// refuses to create, created in a single call so the refusal arrives as an
// operation-level result beside a success. It is this row's own for the
// same reason runImmediateKeepaliveScenario is: the shared scenario's shape
// is the one it is, and the row's reading needs the second item the shared
// one never creates. The stages and their bounds are runScenario's own,
// because the run is the same run until the drop: a live stream, one held
// Publish, the commanded loss, and a settle long enough for the reconnect,
// the Republish answer that disowns the subscription and the
// replacement's own requests.
func runRefusedItemScenario(refused *ua.NodeID) runRecord {
	var out runRecord

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := newServer(ctx, runOptions{RepublishSubInvalid: true, RejectsMonitoredNode: refused})
	if err != nil {
		out.HarnessErr = fmt.Sprintf("the scripted server could not start: %v", err)
		return out
	}
	defer func() { srv.ln.Close() }()

	c, err := opcua.NewClient(srv.endpoint,
		opcua.SecurityMode(ua.MessageSecurityModeNone),
		opcua.AutoReconnect(true),
		opcua.ReconnectInterval(100*time.Millisecond),
		opcua.RequestTimeout(3*time.Second),
		opcua.DialTimeout(3*time.Second),
	)
	if err != nil {
		out.HarnessErr = fmt.Sprintf("constructing the client: %v", err)
		return out
	}
	if err := c.Connect(ctx); err != nil {
		out.HarnessErr = fmt.Sprintf("the initial connect failed: %v", err)
		return out
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = c.Close(closeCtx)
		closeCancel()
	}()

	notifs := make(chan *opcua.PublishNotificationData, 32)
	sub, err := c.Subscribe(ctx, &opcua.SubscriptionParameters{Interval: 200 * time.Millisecond}, notifs)
	if err != nil {
		out.HarnessErr = fmt.Sprintf("subscribing: %v", err)
		return out
	}
	go func() {
		for n := range notifs {
			dcn, ok := n.Value.(*ua.DataChangeNotification)
			if !ok || len(dcn.MonitoredItems) == 0 {
				continue
			}
			if seq, ok := dcn.MonitoredItems[0].Value.Value.Value().(int32); ok {
				srv.rec.recordDelivery(uint32(seq))
			}
		}
	}()

	// One call, two items: the service answers Good with one Good result
	// and one Bad_NodeIdUnknown, so neither tree's client call returns an
	// error and the run reaches the drop on both. The stream's node is
	// asked first so the notifications the fixture manufactures - which
	// carry the first item's ClientHandle - are the accepted item's.
	items := []*ua.MonitoredItemCreateRequest{
		opcua.NewMonitoredItemCreateRequestWithDefaults(monitoredNode, ua.AttributeIDValue, 1),
		opcua.NewMonitoredItemCreateRequestWithDefaults(refused, ua.AttributeIDValue, 2),
	}
	if _, err := sub.Monitor(ctx, ua.TimestampsToReturnBoth, items...); err != nil {
		out.HarnessErr = fmt.Sprintf("monitoring the items: %v", err)
		return out
	}

	// Wait until the stream is live: the application's callback has
	// received a notification for the accepted item.
	deadline := time.After(10 * time.Second)
	for {
		if srv.rec.deliveryCount() > 0 {
			break
		}
		select {
		case <-deadline:
			out.HarnessErr = "no notification reached the application before the drop command"
			return out
		case <-time.After(20 * time.Millisecond):
		}
	}

	// Wait until the server is holding a Publish, so that its notification
	// cannot reach the client before the drop.
	heldDeadline := time.After(10 * time.Second)
	for {
		if srv.rec.heldPublishSeq() != 0 {
			break
		}
		select {
		case <-heldDeadline:
			out.HarnessErr = "the client never left a publish outstanding for the server to hold; the loss could not be constructed"
			return out
		case <-time.After(10 * time.Millisecond):
		}
	}

	srv.drop()
	dropDeadline := time.After(2 * time.Second)
	for {
		if srv.rec.isDropApplied() {
			out.DropAt = srv.rec.dropStartedAt()
			out.DropConn = srv.rec.heldPublishConn()
			break
		}
		select {
		case <-dropDeadline:
			out.HarnessErr = "the commanded transport drop never applied"
			return out
		case <-time.After(10 * time.Millisecond):
		}
	}

	// The fixture's own one-lost check, in runScenario's words: a held
	// notification that is not the last one created means the fixture
	// created more than the one notification the run describes.
	if held, created := srv.rec.heldPublishSeq(), srv.rec.seqCreatedAtDrop(); held != created {
		out.HarnessErr = fmt.Sprintf("the server held notification %d back and created %d more before the "+
			"drop, so more than the one notification the tests describe was lost (requests up to "+
			"the drop: %s)",
			held, created-held, srv.rec.requestTimelineAtDrop())
		return out
	}

	time.Sleep(settleDefault)
	srv.snapshot(&out)
	return out
}

// recreatedNodes is what the client asked the replacement to carry: the
// NodeID strings of every CreateMonitoredItems the client sent on a
// connection it opened after the drop, in the order they went over the
// wire. Requests the server never saw - a connection that died before its
// own activation - are not on the record, and the replay this row scores
// only ever goes out on a connection the server accepted and activated.
func recreatedNodes(run runRecord) []string {
	var out []string
	for _, r := range afterDrop(run) {
		if r.Service == "CreateMonitoredItemsRequest" {
			out = append(out, r.Monitored...)
		}
	}
	return out
}

// recreationSetupFailed reports why the run never reached the question this
// row asks, or "" if it did. The question is what the client put on the
// replacement, so a run with no create request after the drop has nothing
// for the row to read, and so does a run whose creates never named the
// accepted node: a client that recreated nothing it was given
// was never asked what it does with the item the server refused, and
// scoring its silence would be scoring an empty set.
func recreationSetupFailed(run runRecord, accepted string) string {
	nodes := recreatedNodes(run)
	if len(nodes) == 0 {
		return "the client sent no CreateMonitoredItems after the drop, so it put nothing on the " +
			"replacement and there is no request to read"
	}
	for _, n := range nodes {
		if n == accepted {
			return ""
		}
	}
	return fmt.Sprintf("the client asked the replacement to carry %v, and the accepted item the server "+
		"created was not among them, so the run never reached the refused item it scores", nodes)
}
