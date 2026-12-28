# Server tests

The shared contract for these suites is in `../README.md`; this file holds
only what is specific to the server package.

A row here drives the **in-tree gopcua server** — production code, not a
scripted server — through its public API, with a real gopcua client
connected over the wire, because the behaviours scored so far are
properties of the server's own call graph: the re-entrancy of its
notification path and the locking around its namespaces. The fourth
row keeps both halves real for the other reason: what it scores is the
pair's survival of the secure channel's token renewals, and the
answer that decides it — the server this row was written against
handed each renewal the same TokenId again, since fixed — is the real
server's own, so a scripted peer put
in its place would score the script, the very thing the opening
sentence forbids. Item 3's reading here is therefore the
shared fixture in `harness.go`, which brings up the server, the
MapNamespace and the client together; it is checkable the way it is in
the other packages: `grep -c "See harness.go" tests/server/*_test.go`
prints 1 for every row and 0 for `harness.go`. `race_on.go` and
`race_off.go` are not rows either: they hold the build-tagged
`raceDetector` constant the race row reads, and a build constraint
applies to a whole file, so the constant cannot live with the row.
Where a row needs the server to misbehave in a way the in-tree server
cannot, that is a fixture gap and is named here or in a NOT-TESTED.md,
not worked around.

The package name is `server`, as the directory is; the production package
`github.com/gopcua/opcua/server` is a different import path.

This package has four pieces of machinery of its own:

- **A wall clock scores a wedge.** A hung goroutine cannot be observed
  in-process except by outliving a deadline, so the write-half rows give
  the call one (`respond` in `harness.go`) and score the deadline, not
  the hang. The deadline is not a timing assumption: `SetValue` writes
  one map entry and pushes one notification onto a buffered channel.
  One caution for the author wiring the bodies: a wedged server is slow
  to tear down as well - measured, a row that failed at its 5s deadline
  took a further ~30s in cleanup, because `srv.Close` waits on the very
  locks the wedge holds - so the deadline's failure line is the row's
  verdict and the cleanup lag after it is not a second failure.
- **A raw UACP peer scores the opening exchange.** The two OpenSecureChannel
  rows need a client that sends what no in-tree client sends: an OPN
  carrying a live session's AuthenticationToken (gopcua's client always
  sends a null one, minted by `newRequestMessage` in
  `uasc/secure_channel_instance.go`), or a malformed OPN - one whose
  asymmetric security header names a security policy but carries no
  sender certificate, the certificate that header requires (gopcua's
  client always sends a well-formed one). The row supplies its own raw half - `dialOPNPeer`
  in harness.go dials the endpoint and completes the HEL/ACK exchange,
  and the row writes its OPN chunk by hand - so the server under test is
  still the in-tree production server, and what the raw half reads back
  is the server's own answer, with the frame's message type taken off
  the wire. The rows that use it score behaviour and not bytes, like the
  write-half rows.
- **A race is scored in a child process.** The Go race detector fails
  the test binary itself when it reports — measured: a run of the race
  row failed with `WARNING: DATA RACE` from the runtime, with none of
  the row's own arms firing — so no arm inside the row can intercept a
  race. The race row
  therefore runs its window in a child of the test binary and reads the
  child's output and exit. A child whose output holds `WARNING: DATA
  RACE` exits **nonzero** - the testing framework fails the very test
  that raced - so the exit code is material only when the output holds
  no report. Keying on the exit code alone makes the row decline every
  run. The row fails on any detector report, and on the child's own
  line saying the writer wedged; it passes on a clean child that
  completed at least ten reads inside a two-second window - the floor
  is what stops an empty run passing, so it needs a number and not just
  a name. A
  plain `go test` without `-race` cannot score the row at all, and the
  row declines in that case; `make conformance` runs it with `-race`.
- **A panic is scored in a child process too.** A server that does not
  recover a panic ends the process it runs in, which would end the test
  binary and every row after it. The panic row
  (`a_panic_while_answering_a_request_fails_only_that_request_test.go`)
  therefore runs the fixture in a child and reads Go's `panic:` line off
  the child's output.

## Where a row's evidence comes from here

`../README.md`'s rule speaks of bytes: a row's verdict rests on bytes from
outside gopcua, because a value that gopcua encodes and gopcua decodes
back has only asked gopcua whether it agrees with itself. **As written,
the rule does not apply to the rows in this package, because none of them
scores bytes.** A deadlock is a control-flow property and a data race is a
memory-model property; no row here compares a wire encoding to anything.

Its principle applies with full force, and for a reason the encoder rows
do not have: the client and the server in every row here are **both
gopcua**. A row whose verdict turns on the server's answer reaching the
client's callback is a round trip in server clothing — a symmetric bug on
both sides of the wire is invisible to it. The equivalent of "bytes from
outside gopcua" for a server row is **an instrument outside gopcua's two
halves**: the race detector's happens-before analysis, the runtime's
fatal map abort, a wall clock on a goroutine the library does not know
about, the runtime's process-ending panic read off a child, or another
stack's client. The three rows stand on the first three of those, and the
panic row on the fourth. What would not be evidence: anything scored by asking the
gopcua client whether it liked what the gopcua server sent.

The fourth row, `client_keeps_working_across_token_renewals_test.go`,
stands deliberately on the far side of that line, and its header says
so: its verdict is the pair's own liveness — no request fails across
two token renewals and two expiries of old tokens — and a symmetric bug
on both halves is invisible to it. It is not a delivery score and
asserts no value that crossed the wire; it is the regression guard for
a secure channel change that every other row passes, because the
defect it was written against only appears when a real gopcua server's
renewal answer — the same TokenId again, since fixed; the fifth row
holds the server's own token lifecycle against a scripted client that
can read the TokenIds off the wire — meets the client's own
expiry of the old token, and no scripted peer holds that answer. The
client-side obligations behind it are held row by row in
`../securechannel`, whose expired-token row carries the knownBug for
keying the expiry lookup wrong.

Two consequences, one per kind of assertion a server row can make:

- **The verdict may rest on the instrument; the trimmings may not.** The
  race row's monotonic-sequence check (a read that moves backwards is a
  torn observation) compares two values that both crossed the wire
  through gopcua codecs, so a symmetric codec drift cancels in it. It is
  there to keep the window non-vacuous, not to score the wire, and its
  header says so.
- **Where a server row does assert a value that crossed the wire, the
  original rule applies again in its original form.** The write-half
  rows' notification check compares the written literal with what the
  subscription received: the literal is from outside gopcua, but the
  received value went through both of its codecs, so the check scores
  *delivery*, not bytes. `../README.md` permits a round trip when another
  row holds the literal bytes for the same behaviour and this one names
  it. No row anywhere holds the literal bytes for an Int32 inside a
  Variant — the encoding package's rows cover DateTime, the nullable
  built-ins and Variant array-length policing — so there is nothing to
  name, and the write-half rows say so in their headers instead of
  pretending. What would close it: an encoding row in
  `../encoding/` holding those bytes, which the write-half rows would
  then name; or driving the same write with a second stack's client.

## What a reference stack means here

For a row that drives the server, the Q6 reading of "another
implementation" is **another stack's server source**: open62541's or
UA-.NETStandard's handling of the same behaviour, read to check the row
against a known-good implementation. Where a row's verdict rests on a
*client's* interpretation of what the server sent — any row whose
evidence is "the client received" — the reading is another stack's
*client*, because that is the half whose judgement is being trusted.
The rows added on 2026-11-27 were checked against open62541's server
source and name what they read in their headers; the earlier rows read
none, and their headers say so, so silence means nobody checked rather
than nothing to report.

TODO(oss-baseline): a marker the review process left for the cross-stack
check; resolved ones are closed with their citation.

## The knownBug ledger, 2026-12-23

No row in this package carries a constant now; the table says which
change closed each one. The session gate of GHSA-f4c2-pgq2-g885 and the
CloseSession fix of GHSA-6gv5-xchf-r6q3 each carried constants until
their fixes merged.

The three CloseSession rows extend what this package scores past the
notification path and the namespace locking it was written around, into
what the Session and Subscription services owe each other when a session
ends: their verdicts rest on the server's exported subscription registry
and, for the two expiry rows, a wall clock, the instruments this
package's rule allows when no wire-visible trace exists - a subscription
kept past its session's close has a dead token, so no client can ask for
it.

| row | state |
|---|---|
| `browse_include_subtypes_false_excludes_proper_subtypes_test.go` | no constant; it carried one until https://github.com/gopcua/opcua/pull/950 made `suitableRefType` match only the exact type when `includeSubtypes=false`. |
| `browse_include_subtypes_returns_only_the_exact_reference_type_test.go` | no constant; it landed after https://github.com/gopcua/opcua/pull/950, which fixed the crash it guards (measured 2026-12-07: `panic: runtime error: slice bounds out of range [:55:54]` 3 of 3 runs without the fix, passes 3 of 3 with it). |
| `hello_answered_after_a_client_resets_before_its_hello_test.go` | no constant; it carried one until https://github.com/gopcua/opcua/pull/928 stopped the accept loop taking a client's reset before its Hello for a closed listener. |
| `hello_answered_while_another_client_stays_silent_test.go` | no constant; it carried one until https://github.com/gopcua/opcua/pull/928 moved the UACP handshake out of the accept loop and gave it a deadline. |
| `closes_a_silent_connection_within_the_hello_period_test.go` | no constant; it landed with https://github.com/gopcua/opcua/pull/928, which gives the handshake a 10s deadline. Without it the silent connection stays open past the clause's two-minute period. |
| `create_subscription_answers_after_cancel_with_queued_notifications_test.go` | no constant; it carried one until https://github.com/gopcua/opcua/pull/929 stopped a cancelled subscription's queued notifications from wedging the server's message loop. |
| `publish_answered_on_the_new_channel_after_reactivation_test.go` | no constant; it carried one until https://github.com/gopcua/opcua/pull/934 sent each Publish response on the channel the Publish request came in on. |
| `publish_without_subscriptions_answers_bad_no_subscription_test.go` | no constant; it carried one until https://github.com/gopcua/opcua/pull/934 answered a Publish on a session without subscriptions with Bad_NoSubscription. |
| `read_while_writing_is_race_free_test.go` | no constant; it carried one until https://github.com/gopcua/opcua/pull/885 took the namespace lock around each `ns.Data` read in `MapNamespace.Attribute` and had `SetValue` and `SetAttribute` notify after releasing it. Before that, `WARNING: DATA RACE` under `go test -count=1 -race -run TestReadWhileWritingIsRaceFree ./tests/server/` (measured 2026-11-05); with it, the row is green under `-race`, 9196 reads in the window (measured 2026-12-21). |
| `setvalue_on_a_subscribed_tag_returns_test.go` | no constant; gopcua passes it as it stands (measured 2026-12-21, 1.52s under `-race`). It exists to catch the regression the fix for the row above invites: on the tree before https://github.com/gopcua/opcua/pull/885, an RLock over all of `Attribute` — the obvious fix — wedges `SetValue` (measured 2026-11-06, 6.35s, "did not return within 5s"). |
| `setattribute_on_a_subscribed_tag_returns_test.go` | no constant; gopcua passes it as it stands (measured 2026-12-21, 1.57s under `-race`). Same guard, at the call site a client Write lands on. |
| `client_keeps_working_across_token_renewals_test.go` | no constant; gopcua passes it as it stands (measured 2026-11-16, 17.1s, all three policy arms; re-measured 2026-12-01 against the server that mints a new token per renewal, 17.4s, all arms). It exists to catch a secure channel change that passes every other row and every unit test: an expiry keyed by the secure channel id instead of the token id empties the very bucket the chunk dispatch reads, and against the server this row was measured against — one that answered each renewal with the same TokenId, since fixed — the wipe took the renewed token too, so every response after an expiry was dropped until the next renewal. Measured with that mutant applied: every arm's Read at the first expiry fails, `EOF` on this tree, `StatusBadTimeout` on one that drops silently instead of closing. |
| `renewal_issues_a_new_security_token_test.go` | no constant; the fix landed with the row (measured 2026-12-01, 0.4s, both arms; against the unfixed tree, 3 of 3 runs red: every RENEW answered with the ISSUE's TokenId, and under Basic256Sha256 Sign the GetEndpoints under the previous token was never answered inside its grace window). It scores the server's own token lifecycle — a scripted UASC-level client renews twice and reads the TokenIds off the wire, then sends under the previous token. Its verdict rests on bytes decoded by gopcua's own codecs, so a bug symmetric on both halves is invisible to it; the row's header says so, the same caveat the fourth row carries. |
| `delete_monitored_items_on_a_deleted_subscription_answers_test.go` | no constant; gopcua passes it as it stands (measured 2026-11-26, 0.09s, without `-race`; this machine has no C toolchain for it). It exists to catch the two crashes its header describes, both measured with the tree this branch started from: `CreateSubscription` with a requested interval of 0 dies in `panic: non-positive interval for NewTicker`, and `DeleteMonitoredItems` on a deleted subscription's item dies in the nil dereference at the unknown-id branch. Its delivery checks score delivery and not bytes, like the write-half rows'; no encoding row exists for them to name either. |
| `open_secure_channel_with_a_session_token_answers_test.go` | no constant; landed with the fix that stopped uasc rejecting an OPN whose RequestHeader carries a non-null AuthenticationToken (uasc/secure_channel.go). Measured before the fix, on the tree this branch started from: silence - the read of the answer timed out at respond, 3 of 3 runs. |
| `refused_open_secure_channel_is_answered_test.go` | no constant; landed with the fix that answers a refused OPN - a malformed one, missing the sender certificate its security policy requires - with the UACP Error message and the connection's close (uasc/secure_channel.go). Measured before the fix: the same silence, 3 of 3 runs. The row pins the fix's choice of the transport's Error message over a ServiceFault. No row anywhere scores the client half of the exchange yet - how a gopcua client handles the Error message this row's server sends; `../reconnect`'s `retry_delay_after_failed_open_test.go` does not hold it, because its scripted server closes the refused connection bare, without an Error message, and that row measures only the delay between the client's retries. |
| `browse_returns_references_with_null_fields_test.go` | no constant; gopcua passes it as it stands (measured 2026-12-12, 0.10s, without `-race`; this machine has no C toolchain for it). It exists to catch the Browse of `server/namespace_node.go` dropping every stored reference with a nil BrowseName, DisplayName or TypeDefinition - the check blamed an encoder that has encoded nils as their null values since opcua #956, so its removal is what the row keeps measured - and, since 2026-12-12, to catch the target lookup behind the remaining guard panicking on a reference whose `ExpandedNodeID` holds a nil inner `NodeID`: before that guard covered the empty `ExpandedNodeID`, the row's browse died in `Server.Node`'s nil dereference. Its null checks score delivery and not bytes; the literal bytes they rest on are held by `../encoding/reference_description_with_nil_fields_encodes_test.go`. |
| `malformed_chunk_closes_the_connection_test.go` | no constant; gopcua passes it as it stands (measured 2026-12-01, green 3/3 in 0.45s under `-count=3`, without `-race`; this machine has no C toolchain for it). It exists to catch the half-open connection its header describes, the one commit 9ef1f9a ("server: close a secure channel when its connection ends or fails") closed: measured with that commit reverted the row is red 3/3, every arm ending in "the server left the connection open after a chunk it could not decode: the client's read ended with read tcp 127.0.0.1:...->127.0.0.1:...: i/o timeout, not the server's close, within 5s". Its verdict rests on bytes from outside gopcua - the raw client's chunk is written by hand in the row - and the clauses it quotes (OPC 10000-6 v1.05 §7.1.5, §6.7.7) were fetched from reference.opcfoundation.org, so unlike the older rows' citations they are checkable. |
| `a_panic_while_answering_a_request_fails_only_that_request_test.go` | no constant; it landed with the change that recovers a panic in `server/` and `uasc/`. Measured 2026-12-18: against the tree that change started from, the child ends with `panic: valuePanics` and the row is red; green with the change. Its status checks are a round trip through two gopcua codecs; the half it is named after, the server outliving the panic, rests on the child's output. |
| `wrong_typed_attribute_write_is_refused_and_not_stored_test.go` | no constant; the node-attribute type-check fix (Linear ENG-9229, targeted v0.9.6) closed it: Node.SetAttribute now type-checks a written non-Value attribute against the type the server reads back and refuses the write with Bad_TypeMismatch, storing nothing, and NodeNameSpace.SetAttribute passes the status to the wire per item. Measured 2026-12-23 on the tree this suite was written against, without `-race` (this machine has no C toolchain for it): the wrong-typed BrowseName write was answered Good and the read-back carried the written string - the poison the triage probe measured end to end; with the fix the scored write is refused and the BrowseName the node was built with is still there to read, the control arm's well-typed DisplayName write stays green, and the two-operation arm gets the per-item answer open62541's Service_Write shape gives (ua_server_async.c:1016-1037): Results[0] Bad_TypeMismatch, Results[1] Good, only the DisplayName changed. |

| `closesession_with_delete_subscriptions_true_deletes_the_subscriptions_test.go` | no constant; it carried one until the GHSA-6gv5-xchf-r6q3 fix made CloseSession honour the deleteSubscriptions flag (server/session_service.go), which had left every subscription of a closed session registered with its run loop and the dead session's memory. The server package's unit test holds the reclamation half, run loops and heap included. Since the 2026-12-23 review pass it also scores the OPC 10000-4 §5.7.4.1 half: the Bad_SessionClosed Publish response the close owes a Publish queued on the closing session, which the fix's deletes would otherwise leave unanswered (the answer is the drain in server/session_service.go's CloseSession path). |
| `closesession_keeps_the_subscriptions_until_their_own_lifetime_expires_test.go` | no constant; it carried one until the GHSA-6gv5-xchf-r6q3 fix: the flag-false case keeps subscriptions past their close (OPC 10000-4 §5.7.4.2 Table 19), so the row's expiry half asked when the kept subscription expires, and the fix's run-loop change (advancing the lifetime counter every publishing cycle, server/subscription_service.go) is what makes the revised counts Table 82 asks for actually function. Measured 2026-12-23 against the fix: the row's expiry leg expires in about 3 seconds. |
| `create_subscription_revises_the_requested_counts_test.go` | no constant; it carried one until the GHSA-6gv5-xchf-r6q3 fix made CreateSubscription revise the requested counts (server/subscription_service.go): zeros become the server's minimum keep-alive and lifetime, oversized values are capped, and the revised lifetime is at least three times the revised keep-alive. Measured 2026-12-23 against the fix: a lifetime of MaxUint32 with keep-alive 0 is revised to 15000/100, and a legal 60/10 pair is honoured verbatim. |

| `read_with_an_unknown_token_answers_bad_session_id_invalid_test.go` | no constant; it carried one until the session gate of GHSA-f4c2-pgq2-g885: the dispatcher now answers a Read whose AuthenticationToken the server never issued with Bad_SessionIdInvalid (OPC 10000-4 Table 178). |
| `read_on_a_never_activated_session_answers_bad_session_not_activated_test.go` | no constant; it carried one until the session gate of GHSA-f4c2-pgq2-g885: a Read naming a never-activated session answers Bad_SessionNotActivated (OPC 10000-4 §5.7.2.1) and closes the session (§5.7.3.1). The closure arm is keyed on the first answer, so a fault without closure hard-fails rather than hiding in the known-bug log. |
| `browse_write_and_browse_next_are_gated_like_read_test.go` | no constant; it carried one until the session gate of GHSA-f4c2-pgq2-g885: Browse, Write and BrowseNext answer the same two faults Read does, checked once in the dispatcher, before any handler runs. The row mints a never-activated session per arm so the gate's closure does not make the later arms see an unknown token instead. |
| `close_session_closes_a_never_activated_session_and_faults_an_unknown_token_test.go` | no constant; it carried one until the session gate of GHSA-f4c2-pgq2-g885: CloseSession still closes a never-activated session on its own channel (OPC 10000-4 §5.7.4.1), but an unknown token now answers Bad_SessionIdInvalid instead of Good. |
| `create_session_and_activate_session_stay_reachable_without_a_session_test.go` | no constant; this is the gate's exemption control: CreateSession, ActivateSession and Read through a properly activated session work unchanged. |
| `discovery_ignores_the_authentication_token_test.go` | no constant; this is the discovery half of the gate's exemption: GetEndpoints and FindServers answer Good with a null token and with the unknown token, per OPC 10000-4 §5.5.2.2 Table 3 and §5.5.4.2 Table 5. |

The constant in `read_while_writing_is_race_free_test.go` was closed by
a change to `Attribute`'s locking. The two write-half rows are the guard
that such a change does not trade the race for a deadlock:
measured, an RLock in `Attribute` turns both write call sites into
self-deadlocks when they notify under the namespace lock, because the
notification path re-enters `Attribute` on the calling goroutine
(`server/monitored_item_service.go`, `ChangeNotification`).

## What a cold author still needs

- **An encoding row holding the literal bytes of an Int32 inside a
  Variant**, in `../encoding/`, if the write-half rows' notification
  checks are ever to be more than delivery checks — see "Where a row's
  evidence comes from here".
- **Verification of the OPC 10000-3 §5.6.2 8.58 citation** ("In general
  Atomicity is expected of OPC UA read and write operations"), quoted in
  all three headers as the specification's nearest clause: it is not
  checkable in this tree, and the first author with the Part 3 text in
  front of them should confirm or correct it.
- **Q6 reads**: at least one other server's source read against each
  row, per the six questions in `../README.md`. The rows added on
  2026-11-27 have open62541 read against them; the earlier rows have
  none, and their headers say so.
- **A wire recorder around the in-tree server**, if a future row's
  verdict must rest on bytes the server actually sent. The recorder in
  `tests/reconnect/harness.go` is welded into that package's scripted
  server's accept loop; nothing in this tree can watch the in-tree
  server's transport. Nothing here needs it yet — the rows score
  no bytes — so it is a named gap, not built.
