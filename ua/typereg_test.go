// Copyright 2018-2020 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package ua

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTypeRegistryAcceptsOnlyPointers(t *testing.T) {
	type T struct{ A int32 }
	r := NewTypeRegistry()
	id := NewFourByteNodeID(2, 1)
	require.Error(t, r.Register(id, T{}))
	require.Error(t, r.Register(id, nil))
	require.Error(t, r.Register(id, new(*T)))
	require.Nil(t, r.New(id))
	require.Nil(t, r.Lookup(nil))

	require.NoError(t, r.Register(id, new(T)))
	require.Equal(t, &T{}, r.New(id))
	require.Equal(t, id, r.Lookup(&T{}))
	require.Equal(t, id, r.Lookup(T{}))
}

func TestRegisterPanicsForAValue(t *testing.T) {
	type T struct{ A int32 }
	require.Panics(t, func() { RegisterExtensionObject(NewFourByteNodeID(2, 60003), T{}) })
	require.Panics(t, func() { RegisterService(60003, T{}) })
}

type registeredByPointer struct{ A int32 }

func init() {
	RegisterExtensionObject(NewFourByteNodeID(2, 60004), new(registeredByPointer))
}

func TestExtensionObjectTypeIDOfAValue(t *testing.T) {
	require.Equal(t, NewFourByteNodeID(2, 60004), ExtensionObjectTypeID(registeredByPointer{}).NodeID)
}
