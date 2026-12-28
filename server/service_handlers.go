// Copyright 2018-2019 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package server

import (
	"context"
	"fmt"
	"runtime/debug"
	"time"

	"github.com/gopcua/opcua/errors"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uasc"
)

type Handler func(*uasc.SecureChannel, ua.Request, uint32) (ua.Response, error)

func (s *Server) initHandlers() {
	// s.registerHandlerFunc(id.ServiceFault_Encoding_DefaultBinary, handleServiceFault)

	discovery := &DiscoveryService{s}
	s.RegisterHandler(id.FindServersRequest_Encoding_DefaultBinary, discovery.FindServers)
	s.RegisterHandler(id.FindServersOnNetworkRequest_Encoding_DefaultBinary, discovery.FindServersOnNetwork)
	s.RegisterHandler(id.GetEndpointsRequest_Encoding_DefaultBinary, discovery.GetEndpoints)
	s.RegisterHandler(id.RegisterServerRequest_Encoding_DefaultBinary, discovery.RegisterServer)
	s.RegisterHandler(id.RegisterServer2Request_Encoding_DefaultBinary, discovery.RegisterServer2)

	// SecureChannel service (handled in the uasc stack)
	// s.registerHandlerFunc(id.OpenSecureChannelRequest_Encoding_DefaultBinary, handleOpenSecureChannel)
	// s.registerHandlerFunc(id.CloseSecureChannelRequest_Encoding_DefaultBinary, handleCloseSecureChannel)

	session := &SessionService{s}
	s.RegisterHandler(id.CreateSessionRequest_Encoding_DefaultBinary, session.CreateSession)
	s.RegisterHandler(id.ActivateSessionRequest_Encoding_DefaultBinary, session.ActivateSession)
	s.RegisterHandler(id.CloseSessionRequest_Encoding_DefaultBinary, session.CloseSession)
	s.RegisterHandler(id.CancelRequest_Encoding_DefaultBinary, session.Cancel)

	node := &NodeManagementService{s}
	s.RegisterHandler(id.AddNodesRequest_Encoding_DefaultBinary, node.AddNodes)
	s.RegisterHandler(id.AddReferencesRequest_Encoding_DefaultBinary, node.AddReferences)
	s.RegisterHandler(id.DeleteNodesRequest_Encoding_DefaultBinary, node.DeleteNodes)
	s.RegisterHandler(id.DeleteReferencesRequest_Encoding_DefaultBinary, node.DeleteReferences)

	view := &ViewService{s}
	s.RegisterHandler(id.BrowseRequest_Encoding_DefaultBinary, view.Browse)
	s.RegisterHandler(id.BrowseNextRequest_Encoding_DefaultBinary, view.BrowseNext)
	s.RegisterHandler(id.TranslateBrowsePathsToNodeIDsRequest_Encoding_DefaultBinary, view.TranslateBrowsePathsToNodeIDs)
	s.RegisterHandler(id.RegisterNodesRequest_Encoding_DefaultBinary, view.RegisterNodes)
	s.RegisterHandler(id.UnregisterNodesRequest_Encoding_DefaultBinary, view.UnregisterNodes)

	query := &QueryService{s}
	s.RegisterHandler(id.QueryFirstRequest_Encoding_DefaultBinary, query.QueryFirst)
	s.RegisterHandler(id.QueryNextRequest_Encoding_DefaultBinary, query.QueryNext)

	attr := &AttributeService{s}
	s.RegisterHandler(id.ReadRequest_Encoding_DefaultBinary, attr.Read)
	s.RegisterHandler(id.HistoryReadRequest_Encoding_DefaultBinary, attr.HistoryRead)
	s.RegisterHandler(id.WriteRequest_Encoding_DefaultBinary, attr.Write)
	s.RegisterHandler(id.HistoryUpdateRequest_Encoding_DefaultBinary, attr.HistoryUpdate)

	method := &MethodService{s}
	// s.registerHandler(id.CallMethodRequest_Encoding_DefaultBinary, method.CallMethod) // todo(fs): I think this is bogus
	s.RegisterHandler(id.CallRequest_Encoding_DefaultBinary, method.Call)

	sub := &SubscriptionService{
		srv:  s,
		Subs: make(map[uint32]*Subscription),
	}
	s.SubscriptionService = sub
	s.RegisterHandler(id.CreateSubscriptionRequest_Encoding_DefaultBinary, sub.CreateSubscription)
	s.RegisterHandler(id.ModifySubscriptionRequest_Encoding_DefaultBinary, sub.ModifySubscription)
	s.RegisterHandler(id.SetPublishingModeRequest_Encoding_DefaultBinary, sub.SetPublishingMode)
	s.RegisterHandler(id.PublishRequest_Encoding_DefaultBinary, sub.Publish)
	s.RegisterHandler(id.RepublishRequest_Encoding_DefaultBinary, sub.Republish)
	s.RegisterHandler(id.TransferSubscriptionsRequest_Encoding_DefaultBinary, sub.TransferSubscriptions)
	s.RegisterHandler(id.DeleteSubscriptionsRequest_Encoding_DefaultBinary, sub.DeleteSubscriptions)

	item := &MonitoredItemService{
		SubService: sub,
		Items:      make(map[uint32]*MonitoredItem),
		Nodes:      make(map[string][]*MonitoredItem),
		Subs:       make(map[uint32][]*MonitoredItem),
	}
	s.MonitoredItemService = item
	// s.registerHandler(id.MonitoredItemCreateRequest_Encoding_DefaultBinary, item.MonitoredItemCreate)
	s.RegisterHandler(id.CreateMonitoredItemsRequest_Encoding_DefaultBinary, item.CreateMonitoredItems)
	//s.RegisterHandler(id.CreateMonitoredItemsRequest_Encoding_DefaultBinary, s.CreateMonitoredItems)
	// s.registerHandler(id.MonitoredItemModifyRequest_Encoding_DefaultBinary, item.MonitoredItemModify)
	s.RegisterHandler(id.ModifyMonitoredItemsRequest_Encoding_DefaultBinary, item.ModifyMonitoredItems)
	s.RegisterHandler(id.SetMonitoringModeRequest_Encoding_DefaultBinary, item.SetMonitoringMode)
	s.RegisterHandler(id.SetTriggeringRequest_Encoding_DefaultBinary, item.SetTriggering)
	s.RegisterHandler(id.DeleteMonitoredItemsRequest_Encoding_DefaultBinary, item.DeleteMonitoredItems)
}

// This function allows you to overwrite a handler before you call start.
func (s *Server) RegisterHandler(typeID uint16, h Handler) {
	_, ok := s.handlers[typeID]
	if !ok {
		s.handlers[typeID] = h
	}
}

func (s *Server) handleService(ctx context.Context, sc *uasc.SecureChannel, reqID uint32, req ua.Request) {
	if s.cfg.logger != nil {
		s.cfg.logger.Debug("handleService: Got: %T\n", req)
	}

	var resp ua.Response
	var err error

	typeID := ua.ServiceTypeID(req)
	switch {
	case s.discoveryOnlyChannel(sc) && !isDiscoveryService(typeID):
		// Refused below, with the status the switch on err turns into a
		// ServiceFault.
		err = ua.StatusBadSecurityModeInsufficient
	default:
		h, ok := s.handlers[typeID]
		if !ok {
			if typeID == 0 {
				if s.cfg.logger != nil {
					s.cfg.logger.Warn("unknown service %T. Did you call register?", req)
				}
			}
			err = ua.StatusBadServiceUnsupported
		} else if err = s.sessionGate(typeID, req); err == nil {
			resp, err = s.callHandler(h, sc, req, reqID)
		}
	}

	var handle uint32
	if h := req.Header(); h != nil {
		handle = h.RequestHandle
	}
	if err != nil {
		if statusCode, ok := err.(ua.StatusCode); ok {
			resp = &ua.ServiceFault{ResponseHeader: responseHeader(handle, statusCode)}
		} else {
			resp = &ua.ServiceFault{ResponseHeader: responseHeader(handle, ua.StatusBadUnexpectedError)}
		}
	}

	if resp == nil {
		return
	}

	err = sc.SendResponseWithContext(ctx, reqID, resp)
	if errors.Is(err, ua.StatusBadEncodingError) {
		// Nothing was written: answer the request, or the client waits
		// for its timeout.
		if s.cfg.logger != nil {
			s.cfg.logger.Error(fmt.Sprintf("encoding the response to %T failed: %v", req, err))
		}
		err = sc.SendResponseWithContext(ctx, reqID, &ua.ServiceFault{ResponseHeader: responseHeader(handle, ua.StatusBadEncodingError)})
	}
	if err != nil {
		if s.cfg.logger != nil {
			s.cfg.logger.Warn("Error sending response: %s\n", err)
		}
	}
}

// callHandler calls h and turns a panic in it into Bad_InternalError, so
// that it fails only this request and not the server.
func (s *Server) callHandler(h Handler, sc *uasc.SecureChannel, req ua.Request, reqID uint32) (resp ua.Response, err error) {
	defer func() {
		if r := recover(); r != nil {
			if s.cfg.logger != nil {
				s.cfg.logger.Error(fmt.Sprintf("handling %T panicked: %v\n%s", req, r, debug.Stack()))
			}
			resp, err = nil, ua.StatusBadInternalError
		}
	}()
	return h(sc, req, reqID)
}

// discoveryOnlyChannel reports whether sc is a None channel the server does
// not offer as one of its endpoints. A client may always open such a channel
// to run the discovery services, because OPC 10000-4 v1.05 §5.5.4.1
// (GetEndpoints), §5.5.3.1 (FindServersOnNetwork) and §5.5.2.1 (FindServers)
// all say:
//
//	"This Service shall not require message security but it may require
//	 transport layer security."
//
// On it the server answers the discovery services only; every other service
// is refused with Bad_SecurityModeInsufficient, which OPC 10000-4 §7.38.2
// defines exactly for that case:
//
//	"Bad_SecurityModeInsufficient The SecurityPolicy and/or
//	 MessageSecurityMode do not match the Server requirements to complete
//	 the operation."
//
// A server that offers the None pair on an endpoint serves everything on a
// None channel, and a server without any security enabled does too.
func (s *Server) discoveryOnlyChannel(sc *uasc.SecureChannel) bool {
	if len(s.cfg.enabledSec) == 0 {
		return false
	}
	if sc.HasMessageSecurity() {
		return false
	}
	for _, sec := range s.cfg.enabledSec {
		if sec.secPolicy == ua.SecurityPolicyURINone && sec.secMode == ua.MessageSecurityModeNone {
			return false
		}
	}
	return true
}

// isDiscoveryService reports whether typeID is one of the discovery services
// a client may run without message security (OPC 10000-4 §5.5.2 FindServers,
// §5.5.3 FindServersOnNetwork, §5.5.4 GetEndpoints).
func isDiscoveryService(typeID uint16) bool {
	switch typeID {
	case id.FindServersRequest_Encoding_DefaultBinary,
		id.FindServersOnNetworkRequest_Encoding_DefaultBinary,
		id.GetEndpointsRequest_Encoding_DefaultBinary:
		return true
	}
	return false
}

// sessionGate faults a request that names no usable session, before its
// handler runs. A token the server never issued answers
// Bad_SessionIdInvalid. A session that was never activated answers
// Bad_SessionNotActivated and is closed (OPC 10000-4 §5.7.3.1: a Service
// request before ActivateSession shall cause the Server to close the
// Session), so the token names no session on any request after that.
func (s *Server) sessionGate(typeID uint16, req ua.Request) error {
	if !isSessionGated(typeID) {
		return nil
	}

	hdr := req.Header()
	if hdr == nil {
		return ua.StatusBadSessionIDInvalid
	}

	sess := s.sb.Session(hdr.AuthenticationToken)
	if sess == nil {
		return ua.StatusBadSessionIDInvalid
	}
	if !sess.activated {
		_ = s.sb.Close(hdr.AuthenticationToken)
		return ua.StatusBadSessionNotActivated
	}
	return nil
}

// isSessionGated reports whether the service runs only on a session that
// ActivateSession activated. The discovery services ignore the request's
// AuthenticationToken, and CreateSession, ActivateSession and CloseSession
// run without an activated session.
func isSessionGated(typeID uint16) bool {
	switch typeID {
	case id.FindServersRequest_Encoding_DefaultBinary,
		id.FindServersOnNetworkRequest_Encoding_DefaultBinary,
		id.GetEndpointsRequest_Encoding_DefaultBinary,
		id.RegisterServerRequest_Encoding_DefaultBinary,
		id.RegisterServer2Request_Encoding_DefaultBinary,
		id.CreateSessionRequest_Encoding_DefaultBinary,
		id.ActivateSessionRequest_Encoding_DefaultBinary,
		id.CloseSessionRequest_Encoding_DefaultBinary:
		return false
	}
	return true
}

func responseHeader(reqID uint32, statusCode ua.StatusCode) *ua.ResponseHeader {
	return &ua.ResponseHeader{
		Timestamp:          time.Now(),
		RequestHandle:      reqID,
		ServiceResult:      statusCode,
		ServiceDiagnostics: &ua.DiagnosticInfo{},
		StringTable:        []string{},
		AdditionalHeader:   ua.NewExtensionObject(nil),
	}
}

func serviceUnsupported(hdr *ua.RequestHeader) ua.Response {
	return &ua.ServiceFault{
		ResponseHeader: responseHeader(hdr.RequestHandle, ua.StatusBadServiceUnsupported),
	}
}

func safeReq[T ua.Request](r ua.Request) (T, error) {
	var t T
	req, ok := r.(T)
	if !ok {
		//debug.Printf("expected %T, got %T", t, r)
		return t, ua.StatusBadRequestTypeInvalid
	}
	return req, nil
}

// func handleServiceFault(s *Server, sc *uasc.SecureChannel, r ua.Request) (ua.Response, error) {
// 	debug.Printf("Handling %T", r)

// 	req, ok := r.(*ua.ServiceFault)
// 	if !ok {
// 		debug.Printf("handleServiceFault: Expected *ua.ServiceFault, got %T", r)
// 		return nil, ua.StatusBadRequestTypeInvalid
// 	}
// 	debug.Printf("Got ServiceFault: %s", req.ResponseHeader.ServiceResult)

// 	// No response required
// 	return nil, nil
// }
