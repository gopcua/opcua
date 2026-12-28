//go:build conformance

// Browse, Write and BrowseNext answer the same two faults Read does:
// the request's AuthenticationToken is checked once, in the
// dispatcher, before any handler runs - not handler by handler, where
// a fix could miss one.
//
// The clauses: OPC 10000-4 §5.7.2.1 - "The Session created with this
// Service shall not be used until the Client calls the ActivateSession
// Service and proves possession of its ApplicationInstanceCertificate
// and any user identity token that it provided." - and OPC 10000-4
// §5.7.3.1 - "This Service request shall be issued by the Client before
// it issues any Service request other than CloseSession after
// CreateSession." - put every service but CloseSession behind
// ActivateSession, Browse, Write and BrowseNext among them. The two
// answers are the ones OPC 10000-4 §7.38.2 Table 178 defines:
//
//	"Bad_SessionIdInvalid The Session id is not valid."
//	"Bad_SessionNotActivated The Session cannot be used because
//	 ActivateSession has not been called."
//
// The unknown token names no session, so it is owed
// Bad_SessionIdInvalid; the never-activated token names one the server
// minted but no ActivateSession activated, so it is owed
// Bad_SessionNotActivated. No conformance unit covers this.
//
// Neighbouring rows:
// read_with_an_unknown_token_answers_bad_session_id_invalid_test.go and
// read_on_a_never_activated_session_answers_bad_session_not_activated_
// test.go score Read alone, one token class each, and this row holds
// their two demands against three more services to catch a gate that
// grew per handler instead of in the dispatcher;
// publish_without_subscriptions_answers_bad_no_subscription_test.go
// drives a Publish through the same raw-call path on a valid session,
// where this row's requests never hold one.
//
// The row runs against the in-tree gopcua server of the shared fixture
// in harness.go, over the row's own sessionless client brought up by
// dialSessionless, and adds one node namespace of its own through the
// public API an application uses, because the BrowseNext arms need a
// real continuation point: one minted by the server's own Browse, driven
// through the fixture client's activated session so it exists on the
// wire before the gate is scored - a BrowseNext is only meaningfully
// gated when the request it would have resumed is real. Each
// never-activated arm mints its own session on the sessionless
// client's channel by neverActivatedToken, right before its request:
// the gate closes a never-activated session on the first service that
// names it - the §5.7.3.1 closure
// read_on_a_never_activated_session_answers_bad_session_not_activated_
// test.go scores with its second Read, and open62541 (ua_services.c)
// and UA-.NETStandard (SessionManager.cs) both perform - so one
// session shared across the three arms would answer
// Bad_SessionIdInvalid on the arms after the first. See harness.go.
//
// The row asserts that each of the six requests is answered within
// respond, and that each answer's ServiceResult is the fault its token
// class owes. It deliberately does not assert what a served request
// would have done - the references a Browse returned, the value a Write
// changed - because the gate's answer is the verdict; the Write targets
// the fixture's tag and nothing subscribes to it, so a served write
// has no side effect another row could see. The continuation point is
// a real one, minted under a valid session, so a BrowseNext answered
// Good can only be a gate that did not fire, not a request the server
// could not decode.
//
// No reference stack has been read for this behaviour; what one would
// mean here - another server's dispatcher gating a service set, rather
// than handlers checking one by one - is in README.md.

package server

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
)

// The node ids of the row's own namespace: a container object holding
// two variable nodes. NewNodeNameSpace seeds its own Objects folder at
// the ObjectsFolder id and its id counter starts at 100, so 1000 and up
// name nothing else (the numbering follows
// browse_returns_references_with_null_fields_test.go).
const (
	gateNSName      = "SessionGateNS"
	gateContainerID = 1000
	gateFirstVarID  = 1001
	gateSecondVarID = 1002
)

func TestBrowseWriteAndBrowseNextAreGatedLikeRead(t *testing.T) {
	h, teardown, why := startServerAndClient()
	defer teardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	c, cTeardown, why := dialSessionless(h.endpoint)
	defer cTeardown()
	if why != "" {
		t.Fatalf("could not set the test up: %s", why)
	}

	ns := addGateNamespace(h.srv)

	// The continuation point is minted through the fixture client's own
	// activated session, so the BrowseNext arms carry a real one: the
	// answer they score cannot be an artefact of a request the server had
	// no continuation point for.
	cp, why := mintContinuationPoint(h.client, ns.ID())
	if why != "" {
		t.Errorf("gopcua's own behaviour made this run unscoreable: %s", why)
		return
	}

	// One request per service and token class: the gate owes each the
	// fault its token names. The never-activated class is minted per
	// arm - the gate closes a never-activated session on the first
	// service that names it, so a session shared across arms would
	// name nothing on the arms after the first - and the unknown token
	// names nothing already, so one shared token serves all its arms.
	requests := []struct {
		service        string
		tokenName      string
		neverActivated bool
		want           ua.StatusCode
		req            ua.Request
	}{
		{"Browse", "an unknown token", false, ua.StatusBadSessionIDInvalid,
			gateBrowseRequest(ns.ID())},
		{"Browse", "a never-activated session", true, ua.StatusBadSessionNotActivated,
			gateBrowseRequest(ns.ID())},
		{"Write", "an unknown token", false, ua.StatusBadSessionIDInvalid,
			gateWriteRequest(h.ns.ID(), int32(1))},
		{"Write", "a never-activated session", true, ua.StatusBadSessionNotActivated,
			gateWriteRequest(h.ns.ID(), int32(2))},
		{"BrowseNext", "an unknown token", false, ua.StatusBadSessionIDInvalid,
			&ua.BrowseNextRequest{
				ContinuationPoints: [][]byte{cp},
			}},
		{"BrowseNext", "a never-activated session", true, ua.StatusBadSessionNotActivated,
			&ua.BrowseNextRequest{
				ContinuationPoints: [][]byte{cp},
			}},
	}

	var unanswered, wrong []string
	for _, r := range requests {
		token := unknownToken
		if r.neverActivated {
			fresh, why := neverActivatedToken(c, h.endpoint)
			if why != "" {
				t.Fatalf("could not set the test up: minting the never-activated "+
					"session for the %s arm: %s", r.service, why)
			}
			token = fresh
		}
		status, _, awhy := serviceAnswer(c, r.req, token)
		switch {
		case awhy != "":
			unanswered = append(unanswered, fmt.Sprintf("%s with %s: %s",
				r.service, r.tokenName, awhy))
		case status != r.want:
			wrong = append(wrong, fmt.Sprintf("%s with %s was answered with %v, not %v",
				r.service, r.tokenName, status, r.want))
		}
	}

	switch {
	case len(unanswered) > 0:
		t.Errorf("service requests naming no usable session got no answer the client "+
			"could see: %s", strings.Join(unanswered, "; "))
	case len(wrong) > 0:
		t.Errorf("the session gate answered wrongly: %s", strings.Join(wrong, "; "))
	default:
		t.Log("Browse, Write and BrowseNext were each answered with the fault their " +
			"token class owes")
	}
}

// addGateNamespace creates the row's node namespace on srv: a container
// object holding two variable nodes, the shape whose browse pages, so a
// real continuation point exists to be minted.
func addGateNamespace(srv *server.Server) *server.NodeNameSpace {
	ns := server.NewNodeNameSpace(srv, gateNSName)

	first := server.NewVariableNode(
		ua.NewNumericNodeID(ns.ID(), gateFirstVarID), "First", int32(1))
	second := server.NewVariableNode(
		ua.NewNumericNodeID(ns.ID(), gateSecondVarID), "Second", int32(2))
	ns.AddNode(first)
	ns.AddNode(second)

	container := server.NewNode(
		ua.NewNumericNodeID(ns.ID(), gateContainerID),
		server.Attributes{
			ua.AttributeIDNodeClass:  server.DataValueFromValue(uint32(ua.NodeClassObject)),
			ua.AttributeIDBrowseName: server.DataValueFromValue(&ua.QualifiedName{NamespaceIndex: ns.ID(), Name: "Container"}),
		},
		server.References{
			{
				ReferenceTypeID: ua.NewNumericNodeID(0, id.HasComponent),
				IsForward:       true,
				NodeID:          ua.NewNumericExpandedNodeID(ns.ID(), gateFirstVarID),
				BrowseName:      &ua.QualifiedName{NamespaceIndex: ns.ID(), Name: "First"},
				DisplayName:     ua.NewLocalizedText("First"),
				NodeClass:       ua.NodeClassVariable,
				TypeDefinition:  ua.NewNumericExpandedNodeID(0, id.BaseDataVariableType),
			},
			{
				ReferenceTypeID: ua.NewNumericNodeID(0, id.HasComponent),
				IsForward:       true,
				NodeID:          ua.NewNumericExpandedNodeID(ns.ID(), gateSecondVarID),
				BrowseName:      &ua.QualifiedName{NamespaceIndex: ns.ID(), Name: "Second"},
				DisplayName:     ua.NewLocalizedText("Second"),
				NodeClass:       ua.NodeClassVariable,
				TypeDefinition:  ua.NewNumericExpandedNodeID(0, id.BaseDataVariableType),
			},
		},
		nil,
	)
	ns.AddNode(container)
	return ns
}

// mintContinuationPoint browses the row's container node through c -
// the fixture client, which holds an activated session - with one
// reference per page, and returns the continuation point the answer
// carried, or the reason none arrived. The reason is gopcua's own
// doing, both halves of it.
func mintContinuationPoint(c *opcua.Client, ns uint16) ([]byte, string) {
	resp, err := c.Browse(context.Background(), &ua.BrowseRequest{
		View:                          &ua.ViewDescription{ViewID: ua.NewTwoByteNodeID(0)},
		RequestedMaxReferencesPerNode: 1,
		NodesToBrowse: []*ua.BrowseDescription{{
			NodeID:          ua.NewNumericNodeID(ns, gateContainerID),
			BrowseDirection: ua.BrowseDirectionForward,
			ReferenceTypeID: ua.NewNumericNodeID(0, id.HasComponent),
			IncludeSubtypes: false,
			NodeClassMask:   0,
			ResultMask:      uint32(ua.BrowseResultMaskAll),
		}},
	})
	if err != nil {
		return nil, fmt.Sprintf("the browse of the container node failed: %v", err)
	}
	if len(resp.Results) != 1 || resp.Results[0].StatusCode != ua.StatusOK {
		return nil, fmt.Sprintf("the browse of the container node was not answered "+
			"Good: %+v", resp.Results)
	}
	if len(resp.Results[0].References) == 0 {
		return nil, "the browse of the container node returned no references, so there " +
			"is nothing to page and no continuation point to mint"
	}
	if len(resp.Results[0].ContinuationPoint) == 0 {
		return nil, "the browse of the container node carried no continuation point, " +
			"so the BrowseNext arms would be answered for a request the server could " +
			"not resume"
	}
	return resp.Results[0].ContinuationPoint, ""
}

// gateBrowseRequest returns a Browse of the row's container node, the
// request the Browse arms send.
func gateBrowseRequest(ns uint16) *ua.BrowseRequest {
	return &ua.BrowseRequest{
		View: &ua.ViewDescription{ViewID: ua.NewTwoByteNodeID(0)},
		NodesToBrowse: []*ua.BrowseDescription{{
			NodeID:          ua.NewNumericNodeID(ns, gateContainerID),
			BrowseDirection: ua.BrowseDirectionForward,
			ReferenceTypeID: ua.NewNumericNodeID(0, id.HasComponent),
			IncludeSubtypes: false,
			NodeClassMask:   0,
			ResultMask:      uint32(ua.BrowseResultMaskAll),
		}},
	}
}

// gateWriteRequest returns a Write of the fixture's tag value: the
// request the Write arms send.
func gateWriteRequest(ns uint16, v int32) *ua.WriteRequest {
	return &ua.WriteRequest{
		NodesToWrite: []*ua.WriteValue{{
			NodeID:      ua.NewStringNodeID(ns, tag),
			AttributeID: ua.AttributeIDValue,
			Value: &ua.DataValue{
				EncodingMask: ua.DataValueValue,
				Value:        ua.MustVariant(v),
			},
		}},
	}
}
