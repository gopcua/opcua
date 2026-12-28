package ua

import (
	"runtime"
	"testing"
)

// TestVariantArrayLengthExceedingTheRemainingBytesIsRefused guards the
// element-count bound the sibling guards (decode.go's generic array and
// variant.go's dimensions) already enforce: a Variant whose array header
// declares more elements than the bytes remaining is refused before
// MakeSlice, so the allocation is bounded by the actual input. A
// well-formed array whose bytes are present passes unchanged.
//
// OPC 10000-6 v1.05 Table 79 classifies a count the buffer cannot
// satisfy as Bad_DecodingError; the generic array guard
// (decode.go:161-169, from GHSA-798p) is the reference implementation.
//
// See harness.go. (The test does not use the conformance-row header
// because ua/ has no conformance suite; the sibling test
// TestReceiveAcceptsMaxMessageSizeAboveInt32 is the shape.)
//
// Reference stack read: open62541 v1.4.11 ua_types_encoding_binary.c,
// Array_decodeBinary rejects when ctx->pos + (memSize*length)/128 >
// ctx->end — the same input-proportionality bound, applied before
// calloc. No conformance unit covers this.
func TestVariantArrayLengthExceedingTheRemainingBytesIsRefused(t *testing.T) {
	// mask 0x98 = TypeIDVariant (24) | VariantArrayValues (0x80),
	// array length 65535, no element bytes follow.
	// Five bytes in: the guard must reject before the 4.5 MiB MakeSlice.
	pkt := []byte{0x98, 0xff, 0xff, 0x00, 0x00}

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	var v Variant
	_, err := v.Decode(pkt)
	runtime.ReadMemStats(&after)

	if err == nil {
		t.Fatalf("the 5-byte header declaring 65535 elements was accepted")
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 1024 {
		t.Fatalf("the refused decode allocated %d bytes (want < 1 KiB)", alloc)
	}
	t.Logf("refused %d-byte header with %d bytes of allocation", len(pkt), after.TotalAlloc-before.TotalAlloc)

	// The well-formed control: an Int32 array whose bytes are present.
	// mask 0x86 = TypeIDInt32 (6) | VariantArrayValues (0x80),
	// arrayLength 5, then 5 x 4 bytes of Int32 values.
	good := []byte{
		0x86, 0x05, 0x00, 0x00, 0x00,
		0x01, 0x00, 0x00, 0x00,
		0x02, 0x00, 0x00, 0x00,
		0x03, 0x00, 0x00, 0x00,
		0x04, 0x00, 0x00, 0x00,
		0x05, 0x00, 0x00, 0x00,
	}
	var v2 Variant
	if _, err := v2.Decode(good); err != nil {
		t.Fatalf("the well-formed Int32 array was refused: %v", err)
	}
	if vals, ok := v2.Value().([]int32); !ok || len(vals) != 5 {
		t.Fatalf("the well-formed Int32 array decoded to %T (want []int32 of 5)", v2.Value())
	}
	t.Logf("well-formed Int32 array decoded without error")
}
