//go:build conformance

// The client reports each connection state once per change. StateChangedFunc
// is documented as receiving "client connection state changes", so passing
// it the state the client is already in is not a change. No OPC UA clause
// covers the callback; this is gopcua's own contract. Issue #982 measured
// 4776 Reconnecting callbacks during one six second outage.
//
// No neighbouring row reads the state callback. The other rows read what the
// client sent and what its notification callback received.
//
// It runs against the default scripted server: one drop, then every
// connection and activation is granted, so the client reconnects once and
// restores its Session. The states are what the client passed to
// StateChangedFunc during the run. See harness.go.
//
// It asserts that no state is reported twice in a row, and that the client
// reported Reconnecting and then Connected after the drop. It does not
// assert the full sequence, which depends on how far the client got before
// the drop was noticed.
//
// No other stack was read for this row.
//
// gopcua passes it since this row's change: until it, setState reported
// every call, and this row measured Reconnecting and Closed twice each on
// main.

package reconnect

import (
	"testing"

	"github.com/gopcua/opcua"
)

func TestStateReportedOncePerChange(t *testing.T) {
	run := runScenario(runOptions{})
	if why := setupFailed(run); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}
	if why := reconnectSetupFailed(run); why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	for i := 1; i < len(run.States); i++ {
		if run.States[i] == run.States[i-1] {
			t.Errorf("the client reported %s twice in a row, which is not a state change (states: %v)",
				run.States[i], run.States)
			return
		}
	}

	reconnecting := -1
	for i, st := range run.States {
		if st == opcua.Reconnecting {
			reconnecting = i
		}
	}
	if reconnecting < 0 {
		t.Errorf("the client reconnected without reporting Reconnecting (states: %v)", run.States)
		return
	}
	connected := false
	for _, st := range run.States[reconnecting:] {
		if st == opcua.Connected {
			connected = true
		}
	}
	if !connected {
		t.Errorf("the client never reported Connected after Reconnecting (states: %v)", run.States)
	}
	t.Logf("states: %v", run.States)
}
