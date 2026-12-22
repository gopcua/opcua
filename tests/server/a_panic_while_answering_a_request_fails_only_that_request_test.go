//go:build conformance

// A panic in application code the server calls while it answers a request
// fails only that request: a value function that panics is answered with
// Bad_InternalError, a value whose encoder panics is answered with
// Bad_EncodingError, and the server goes on answering the next request on
// the same connection.
//
// No OPC UA clause speaks of panics. The nearest is OPC 10000-4 §7.38.2,
// which defines Bad_InternalError as "An internal error occurred as a
// result of a programming or configuration error", and Bad_EncodingError
// as "Encoding halted because of invalid data in the objects being
// serialized"; a ServiceFault carrying either answers the request. No
// conformance unit covers it. gopcua passes it since this row's change:
// until it, nothing in server/ or uasc/ recovered a panic, and the panic
// ended the server process.
//
// Neighbouring rows: none in this package scores a panic. The unit tests
// in server/recover_test.go hold the same two cases in-process, and three
// this row leaves out: a request whose decoder panics drops only the
// connection it arrived on, and the two notification cases.
//
// The row runs against the in-tree gopcua server and a real gopcua client
// connected over the wire - the shared fixture - with a NodeNameSpace of
// the row's own added to the fixture's server, holding the two variables
// the row reads. See harness.go. The fixture runs in a child of the test
// binary, selected by an environment variable: on a server that does not
// recover, the panic ends the process the server runs in, and a child
// keeps that from ending the parent and every other row with it.
//
// The row asserts the status each of the two reads fails with, and that a
// third read on the same client returns the fixture's tag with status
// Good. The third read is what scores "only that request": a server that
// answered the first two and then dropped the connection, or sent the
// next response with a sequence number the client refuses, fails it. The
// row deliberately asserts nothing about what the server logs.
//
// No reference stack has been read for this row. The child's exit and its
// output are the instrument for the half the row is named after: a server
// that does not recover ends the child with Go's "panic:" line. The three
// statuses are a round trip through two gopcua codecs, so a bug symmetric
// on both halves of the wire is invisible to them.

package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
)

const (
	// The child prints the marker and the decline line, and the parent
	// parses both, so each is spelled once for both sides of the exec.
	panicRowChildEnv    = "GOPCUA_PANIC_ROW_CHILD"
	panicRowAnswered    = "panic_row_answered_all_three"
	panicRowDeclineLine = "could not set the test up: "
)

// panicEncoder is application code whose encoder panics.
type panicEncoder struct{}

func (panicEncoder) Encode() ([]byte, error) { panic("panicEncoder.Encode") }

func TestAPanicWhileAnsweringARequestFailsOnlyThatRequest(t *testing.T) {
	if os.Getenv(panicRowChildEnv) != "" {
		h, teardown, why := startServerAndClient()
		defer teardown()
		if why != "" {
			t.Fatalf(panicRowDeclineLine+"%s", why)
		}

		ns := server.NewNodeNameSpace(h.srv, "PanicNS")
		add := func(name string, f server.ValueFunc) *ua.NodeID {
			n := ns.AddNewVariableNode(name, f)
			ns.Objects().AddRef(n, server.RefTypeIDHasComponent, true)
			return n.ID()
		}
		valuePanics := add("valuePanics", func() *ua.DataValue { panic("valuePanics") })
		encoderPanics := add("encoderPanics", func() *ua.DataValue {
			return server.DataValueFromValue(&ua.ExtensionObject{
				TypeID:       ua.NewNumericExpandedNodeID(ns.ID(), 1),
				EncodingMask: ua.ExtensionObjectBinary,
				Value:        panicEncoder{},
			})
		})

		ctx, cancel := context.WithTimeout(context.Background(), 3*respond)
		defer cancel()
		read := func(id *ua.NodeID) (*ua.ReadResponse, error) {
			return h.client.Read(ctx, &ua.ReadRequest{NodesToRead: []*ua.ReadValueID{{NodeID: id, AttributeID: ua.AttributeIDValue}}})
		}

		if _, err := read(valuePanics); !errors.Is(err, ua.StatusBadInternalError) {
			t.Errorf("the read of the value that panics returned %v, want %v", err, ua.StatusBadInternalError)
			return
		}
		if _, err := read(encoderPanics); !errors.Is(err, ua.StatusBadEncodingError) {
			t.Errorf("the read of the value whose encoder panics returned %v, want %v", err, ua.StatusBadEncodingError)
			return
		}
		resp, err := read(ua.NewStringNodeID(h.ns.ID(), tag))
		if err != nil {
			t.Errorf("the next read on the connection failed: %v", err)
			return
		}
		if got := resp.Results[0].Status; got != ua.StatusOK {
			t.Errorf("the next read on the connection returned status %v, want %v", got, ua.StatusOK)
			return
		}
		fmt.Println(panicRowAnswered)
		return
	}

	const budget = 60 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAPanicWhileAnsweringARequestFailsOnlyThatRequest$", "-test.v")
	cmd.Env = append(os.Environ(), panicRowChildEnv+"=1")
	b, err := cmd.CombinedOutput()
	out := string(b)

	switch {
	case err == nil && strings.Contains(out, panicRowAnswered):
		t.Logf("both requests failed with their status, and the next request on the connection was answered")
	case strings.Contains(out, "\npanic: "):
		t.Errorf("the server process ended on the panic: %s", excerpt(out))
	case strings.Contains(out, panicRowDeclineLine):
		t.Fatalf(panicRowDeclineLine+"the child's fixture did not start (%v): %s", err, excerpt(out))
	case err != nil && ctx.Err() != nil:
		t.Fatalf(panicRowDeclineLine+"the child was lost at the %v budget before it reported anything (output: %s)", budget, excerpt(out))
	case err != nil:
		t.Errorf("the child failed one of its checks (%v): %s", err, excerpt(out))
	default:
		t.Fatalf(panicRowDeclineLine+"the child exited without its marker (output: %s)", excerpt(out))
	}
}
