// Copyright 2018-2020 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

// Package servicefault holds the classification of the service fault
// status codes a server answers with on an otherwise open secure
// channel. It is shared by the secure channel dispatcher (package uasc)
// and the client's publish loop (package opcua).
package servicefault

import (
	"github.com/gopcua/opcua/ua"
)

// ChannelLost reports whether a service result means the secure channel
// or the session it carried can no longer be used by whoever sent the
// request that drew it. Every other service-level status is the answer
// to that request alone: Bad_TooManyOperations,
// Bad_ServiceUnsupported, Bad_UserAccessDenied and their like leave the
// channel exactly as it was.
func ChannelLost(code ua.StatusCode) bool {
	switch code {
	case ua.StatusBadSecureChannelIDInvalid,
		ua.StatusBadSecureChannelClosed,
		ua.StatusBadSecureChannelTokenUnknown,
		ua.StatusBadSessionIDInvalid,
		ua.StatusBadSessionClosed,
		ua.StatusBadSessionNotActivated,
		ua.StatusBadSubscriptionIDInvalid,
		ua.StatusBadCertificateInvalid,
		ua.StatusBadConnectionClosed:
		return true
	}
	return false
}
