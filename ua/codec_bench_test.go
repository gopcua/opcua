// Copyright 2018-2020 opcua authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package ua

import (
	"reflect"
	"testing"
	"time"
)

// BenchmarkCodec encodes and decodes service messages that carry 1000 nodes.
// Their types have no Encode and Decode methods, so the reflection codec
// visits every field of every node.
func BenchmarkCodec(b *testing.B) {
	const nodes = 1000

	now := time.Date(2018, time.August, 10, 23, 0, 0, 0, time.UTC)

	read := &ReadRequest{
		RequestHeader: &RequestHeader{
			AuthenticationToken: NewTwoByteNodeID(0),
			Timestamp:           now,
			AdditionalHeader:    NewExtensionObject(nil),
		},
		TimestampsToReturn: TimestampsToReturnBoth,
	}
	result := &BrowseResult{}
	for i := uint32(0); i < nodes; i++ {
		read.NodesToRead = append(read.NodesToRead, &ReadValueID{
			NodeID:       NewNumericNodeID(2, i),
			AttributeID:  AttributeIDValue,
			DataEncoding: &QualifiedName{},
		})
		result.References = append(result.References, &ReferenceDescription{
			ReferenceTypeID: NewTwoByteNodeID(35),
			IsForward:       true,
			NodeID:          NewExpandedNodeID(NewNumericNodeID(2, i), "", 0),
			BrowseName:      &QualifiedName{NamespaceIndex: 2, Name: "Temperature"},
			DisplayName:     NewLocalizedText("Temperature"),
			NodeClass:       NodeClassVariable,
			TypeDefinition:  NewExpandedNodeID(NewTwoByteNodeID(63), "", 0),
		})
	}
	browse := &BrowseResponse{
		ResponseHeader: &ResponseHeader{
			Timestamp:          now,
			ServiceDiagnostics: &DiagnosticInfo{},
			AdditionalHeader:   NewExtensionObject(nil),
		},
		Results: []*BrowseResult{result},
	}

	for _, msg := range []interface{}{read, browse} {
		typ := reflect.TypeOf(msg).Elem()
		data, err := Encode(msg)
		if err != nil {
			b.Fatal(err)
		}

		b.Run(typ.Name()+"/encode", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(data)))
			for i := 0; i < b.N; i++ {
				if _, err := Encode(msg); err != nil {
					b.Fatal(err)
				}
			}
		})

		b.Run(typ.Name()+"/decode", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(data)))
			for i := 0; i < b.N; i++ {
				if _, err := Decode(data, reflect.New(typ).Interface()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
