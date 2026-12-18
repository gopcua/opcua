# Transport tests

The shared contract for these suites is in `../README.md`; this file holds
only what is specific to the transport package.

A row here drives **gopcua's transport dial** — `uacp.Dialer.Dial`
(uacp/conn.go:108) — against a **scripted silent peer**: a plain TCP peer
built on `net`, not gopcua's uacp server. The peer accepts one connection,
reads and records that a HEL message header arrived, and never answers.
The rows score what `Dial` does while the peer withholds its Acknowledge,
which address of a name it dials, and what it does with the addresses or
the error a caller's `PreResolver` returns; gopcua's uacp server would answer,
and the silence is the stimulus, so a scripted peer is what the behaviours
need. The fixture is small and lives in `harness.go` and in
`../internal/scriptedpeer`, the peer core it shares with the
securitypolicy package; item 3's reading here is that fixture, and it is
checkable the way it is in the other packages:
`grep -c "See harness.go" tests/transport/*_test.go` prints 1 for every
row; the glob does not match `harness.go`, which is the fixture itself
and not a row. `refused_windows.go` and
`refused_other.go` are not rows either: they hold the build-tagged
`refused` helper the address row's setup probe reads (a refused dial on
Windows is Winsock's WSAECONNREFUSED, not `syscall.ECONNREFUSED`), and a
build constraint applies to a whole file, so the helper cannot live with
the fixture. The `port` and `readHeader` helpers and the `dialPreResolved` dial live in
`harness.go`, because more than one row calls them.

## Why no OPC UA clause binds these behaviours

The nearest clause for every row here is OPC 10000-6 §7.1.3, which
describes the handshake the rows interrupt. What it says is descriptive:
it fixes the order — the client's Hello, the server's Acknowledge, the
OpenSecureChannel after — and it says a client may be handed a domain
name. No sentence in it is a shall about when a client gives up waiting,
or about what a client does with the several addresses a name resolves
to. So each row says plainly that no OPC UA clause binds its behaviour,
and names the Go contract it scores instead: `context.Context`'s
cancellation and deadline for the two handshake rows, `net.Dialer`'s
documented behaviour of trying each address a name resolves to for the
address row, and the `uacp.PreResolver` doc comment for the two
pre-resolver rows. The Go doc line is quoted verbatim in the row's header,
from `go env GOROOT`.

## The package's machinery

- **A wall clock scores a blocked dial.** A `Dial` that never returns
  cannot be observed except by outliving a bound, so the handshake rows
  and the address row give the call one (`unblock` in `harness.go`) and
  score the return, not the block. The bound is not a timing assumption: a library that honours
  the context unblocks at once — the deadline path sets the connection's
  read deadline from the context (uacp/conn.go:364-365), the cancellation
  path sets a past one through `context.AfterFunc`
  (uacp/conn.go:340-343), and a teardown close ends the read with
  `io.EOF` — so the bound exists to let such a
  library finish, not to wait out a broken one. It also bounds the setup
  checks' waits for the HEL, except where a row's header passes a
  tighter bound (the deadline row passes `time.Until(deadline)`). Every
  listener and connection is closed in
  `t.Cleanup`, so a `Dial` left blocked is released when the test
  ends.

- **`localhost` gives the address row its two addresses.** On the macOS
  host this suite was authored on, a Go program calling
  `(&net.Resolver{}).LookupIPAddr(ctx, "localhost")` printed
  `[{::1 } {127.0.0.1 }]`: two addresses. The order and the count can
  differ on other hosts, which is why the row resolves the name itself
  with `net.Resolver.LookupIPAddr` — the resolution `net.Dialer` makes
  inside the dial — so the row and the library agree on the
  order, and why it declines on a single address. The row listens only on the **last**
  address and dials `opc.tcp://localhost:<port>`; the HEL arrives there
  because `Dialer.Dial` hands the host name to `net.Dialer`
  (uacp/conn.go:150), which tries each address in order. The row
  **declines** when `localhost` does not
  resolve, when it resolves to a single address — there is no next
  address, so the behaviour cannot be constructed — when the peer cannot
  listen on the last address, and when anything accepts a connection on
  the first address at that port or the probe of that address fails any
  other way — a HEL at the last address would then not be evidence about
  the first address's refusal. One concrete case of the listen-failure
  decline: a host without IPv6 loopback whose `localhost` still resolves
  to `::1` cannot listen on the last address, so the row declines with
  that reason — the red is the environment, not the library.

## The knownBug ledger

No constant stands. Two did, one per row that carried one, each declared
in its test function's body, each naming the
mechanism it keyed on, with the file and line it came from, the way the
constants in the neighbouring test packages do, and carrying no issue
link; both were deleted in the change that rebased this suite onto the
fixes that closed them, as `../README.md` prescribes: where a fix
reaches main ahead of a suite, the deletion lands in the change that
rebases the suite onto it.
Honouring the context's cancellation in `Handshake` — `context.AfterFunc`
sets a past deadline on the connection when the context ends
(uacp/conn.go:340-343) — closed
`handshake_gives_up_when_its_context_is_cancelled_test.go`, and handing
the endpoint's host name to `net.Dialer` in `Dialer.Dial`
(uacp/conn.go:150) closed
`dial_reaches_a_host_name_on_its_next_address_test.go` — though the
address row scores the outcome, which is a HEL at a listener on the last
address after the first refused. With the two addresses `localhost`
gives it, the row cannot tell that from a `Dialer` that tries only the
last address or races them. No constant stood for the deadline row
either: gopcua passes it as it stands, and it exists to guard the
deadline path against a change made to the cancellation path — a change
that broke the deadline while touching the cancellation would pass the
cancellation row and fail this one.
