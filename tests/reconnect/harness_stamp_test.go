//go:build conformance

// This is a test of the harness and not a row. It pins recorder.stamp: two
// events recorded in one clock tick still compare in the order they were
// recorded. On Windows the clock can return the same time for the drop and
// for a delivery a millisecond later, and the rows that count deliveries or
// accepts after the drop compare with After.
//
// The recorder's clock is stopped at one instant, as it is for every event
// inside one coarse tick.

package reconnect

import (
	"testing"
	"time"
)

func TestFixtureStampsEventsInOneTickInRecordedOrder(t *testing.T) {
	tick := time.Now()
	rec := &recorder{now: func() time.Time { return tick }}

	rec.recordDropStarted()
	rec.recordDelivery(2)
	rec.recordConn()

	dropAt := rec.dropStartedAt()
	delivered := rec.deliveries[0].At
	if !delivered.After(dropAt) {
		t.Errorf("a delivery recorded after the drop was stamped %v, not after the drop's %v", delivered, dropAt)
	}
	if accepted := rec.accepts[0]; !accepted.After(delivered) {
		t.Errorf("an accept recorded after the delivery was stamped %v, not after the delivery's %v", accepted, delivered)
	}
}
