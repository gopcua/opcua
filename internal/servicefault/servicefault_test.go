// Copyright 2018-2020 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package servicefault

import (
	"testing"

	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

func TestChannelLost(t *testing.T) {
	for _, code := range []ua.StatusCode{
		ua.StatusBadSecureChannelIDInvalid,
		ua.StatusBadSecureChannelClosed,
		ua.StatusBadSecureChannelTokenUnknown,
		ua.StatusBadSessionIDInvalid,
		ua.StatusBadSessionClosed,
		ua.StatusBadSessionNotActivated,
		ua.StatusBadSubscriptionIDInvalid,
		ua.StatusBadCertificateInvalid,
		ua.StatusBadConnectionClosed,
	} {
		require.True(t, ChannelLost(code), "%s", code)
	}
	for _, code := range []ua.StatusCode{
		ua.StatusBadTooManyOperations,
		ua.StatusBadServiceUnsupported,
		ua.StatusBadUserAccessDenied,
		ua.StatusBadNodeIDUnknown,
		ua.StatusBadTimeout,
		ua.StatusBadInternalError,
	} {
		require.False(t, ChannelLost(code), "%s", code)
	}
}
