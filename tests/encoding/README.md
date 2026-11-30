# Encoding tests

The shared contract for these suites is in `../README.md`; this file holds
only what is specific to encoding.

There is no scripted server here: a row drives `ua.Encode` and `ua.Decode`
directly, so what the row runs against - item 3 in `../README.md` - names
the shared helpers in `harness.go` rather than a server.

Panic recovery is this package's analogue of reconnect's decline
machinery. `encodeRecovering` calls `ua.Encode` and turns a nil
dereference into a value; `decodeVariantRecovering` does the same for
`ua.Decode` on a Variant packet, whose array length reached
`reflect.MakeSlice` straight off the wire until #936, and
`decodeRecovering` is the general form it wraps, for `ua.Decode` into any
type. A missing nil guard is a nil
dereference that takes the whole test binary with it, so one unguarded
type would hide the state of every other; the helpers turn the panic into
one case's failure instead, and only a test function turns any of it into
a failure.

A reference stack here means another stack's codec, not its client. Three
have been read. open62541's `ua_types_encoding_binary.c` and
UA-.NETStandard's `BinaryEncoder.cs` cover the encode side; the functions
read, and the line numbers, are named in the header of
`nil_builtin_encodes_as_its_null_value_test.go`. The three Variant rows
also read the decode side - open62541's same file, UA-.NETStandard's
`BinaryDecoder.cs` and `MatrixOf.cs`, and Eclipse Milo's
`OpcUaBinaryDecoder.java` - and each of those rows names the functions
and lines in its own header.

Milo is read by the Variant rows, and by
`datetime_out_of_range_saturates_test.go`, whose decode-side question its
`decodeDateTime` answers directly. What Milo does differs by row, as the
rows' headers say: on
`variant_rejects_an_array_length_that_is_not_a_count_test.go` it rejects,
and rejects in that row's own shape - there it is the only one of the
three that rejects; on
`variant_rejects_more_dimensions_than_the_message_can_hold_test.go` all
three pass, with open62541 and UA-.NETStandard bounding the dimension
count against the bytes present where Milo bounds it only against its
maximum message size; and on
`variant_rejects_dimensions_inconsistent_with_the_array_length_test.go`
all three stop, but Milo stops for a different reason than the product
check that row requires. A row that
cites it says so; a row that does not has not read it.

## The knownBug ledger

One knownBug constant stands:
`unrecognized_extension_object_encodes_again_test.go` (OPC 10000-6
§5.2.2.15): the decoder drops the body of an ExtensionObject whose type
it does not recognize, and the encoder panics on what is left.
https://github.com/gopcua/opcua/pull/940 fixes it; the constant goes out
in the commit that merges it.

Every other row that carried one has been closed by the fix that deleted
it.

- `datetime_out_of_range_saturates_test.go` carried its constant until
  https://github.com/gopcua/opcua/pull/955 made the decoder saturate
  out-of-range tick counts.
- `reference_description_with_nil_fields_encodes_test.go` carried its
  constant until https://github.com/gopcua/opcua/pull/956 gave a nil
  *ExpandedNodeID its null value and a nil *QualifiedName its null
  bytes.
- `variant_rejects_dimensions_inconsistent_with_the_array_length_test.go`,
  which had named pull 892, pull 893 and pull 936 as checked and fixing
  none of it, carried its constant until
  https://github.com/gopcua/opcua/pull/953 made the decoder stop when
  the dimensions' product is not the array length.
