# Session tests

The shared contract for these suites is in `../README.md`; this file holds
only what is specific to the session package.

Two rows score what the **client** does with the `securityPolicyUri` of a
USERNAME UserTokenPolicy, as OPC 10000-4 §7.41 (v1.05) defines it: "The
security policy to use when encrypting or signing the UserIdentityToken
when it is passed to the Server in the ActivateSession request [...] The
security policy for the SecureChannel is used if this value is null or
empty." The conformance unit is OPC 10000-7's "Security User Name Password
Client". The ISSUEDTOKEN halves of the same sentences are not scored;
NOT-TESTED.md says why. A third row, `unverified_server_signature_fails_connect_test.go`,
scores the handshake those rows ride on: OPC 10000-4 §6.1.8 (v1.05),
"The ClientSignature and UserTokenSignature shall not be computed until
the ServerSignature is validated."

Three more rows score the certificate the client binds a session to, as
OPC 10000-4 §5.5.1 states it: "A Client shall verify that: ... 2. The
Server Certificate returned in CreateSession response is the same as the
Certificate used to create the SecureChannel. ... If the Client detects
that one of the above requirements is not fulfilled, then the Client shall
close the SecureChannel and report an error." No conformance unit covers
it: the Part 7 UserName Password units score the token the client sends,
not the certificate it binds the session to.
`substituted_server_certificate_fails_connect_on_a_secured_channel_test.go`
scores a hostile server that answers CreateSession with a different
certificate, self-consistently signed with the substituted certificate's
own key, so the signature verifies and only the binding check can refuse.
`substituted_server_certificate_fails_connect_on_a_none_channel_test.go`
scores the same substitution on a channel whose policy is None, arriving
through an on-path TCP proxy between the client and a stock server;
§5.7.2.2 Table 15's None sentence - "If the securityPolicyUri is None and
none of the UserTokenPolicies requires encryption, the Client shall
ignore the ApplicationInstanceCertificate" - excepts only channels whose
UserTokenPolicies require no encryption, and the row's endpoint names
one that does.
`none_channel_without_encrypted_tokens_ignores_the_response_certificate_test.go`
scores the exception itself, as the control the two refusals stand
against: on a None channel whose one anonymous policy requires no
encryption, the client ignores a substituted certificate and the empty
one open62541 answers CreateSession with on such channels, and connects.
`server_certificate_chain_led_by_the_channels_leaf_connects_test.go`
scores the accepting side: a response whose ServerCertificate is a chain
led by the channel's very leaf still connects, because the comparison
reads the leaf (uapolicy.ParseCertificate), which keeps a byte-comparing
first fix red.

Each of the two UserTokenPolicy rows scores the UserIdentityToken of the
ActivateSession request the server receives: its PolicyID and the
EncryptionAlgorithm it names. Neither keys on whether Connect succeeded,
because the server checks no credentials. The ServerSignature row keys on
Connect failing and on no ActivateSession request arriving at all. The
two substitution rows key on the ActivateSession request too - the
presence a binding check removes - and name which key decrypts the
Password in it; their controls (the genuine certificate, the passthrough
proxy, the garbage signature) key on Connect succeeding or on the refusal
the checks before the binding already earn.

## The fixture

- **The server is the in-tree gopcua server**, on an ephemeral port. It
  enables None, Basic128Rsa15 SignAndEncrypt and Basic256Sha256
  SignAndEncrypt, in that order, with the Anonymous and UserName auth
  modes. `initEndpoints` lists USERNAME policies in the order the security
  policies were enabled (server/server.go:400-435), so the Basic256Sha256
  endpoint lists `username_basic128rsa15` before its own
  `username_basic256sha256`. The in-tree server therefore breaks §7.41's
  "no more than one USERNAME UserTokenPolicy" on its own, which gives the
  legacy-first row its first arm without editing anything.
- **The ActivateSession handler is replaced.** A handler registered before
  `Start` is kept (server/service_handlers.go:96). The replacement records
  the request and answers Good with a fresh ServerNonce. Unlike the in-tree
  handler, it does not look up the session or verify the client signature.
  The ServerSignature row replaces the CreateSession handler the same way,
  through a hook `startSessionServer` runs before `Start`; its replacement
  answers with the signature the channel would sign, one byte flipped. The
  binding rows replace CreateSession with `substitutedCreateSession`
  (harness.go), which answers with whatever certificate and signing key the
  row chooses, or with a garbage signature; the None-channel row replaces
  no handler at all and stands a row-owned TCP proxy
  (`substitutingProxy`) in front of the stock server instead, which
  relays every frame and rewrites the CreateSession response in flight.
- **The client is the real `opcua.Client`**, configured the way an
  application configures it: GetEndpoints, then
  `SecurityFromEndpoint(ep, ua.UserTokenTypeUserName)` and `AuthUsername`.
  Choosing the policy and encrypting the password is library code
  (config.go:436-470, uasc/secure_channel_crypto.go:66-98). A row that
  needs a list the server cannot build replaces only the endpoint's
  UserIdentityTokens, and its header says so.
- **Keys are 2048-bit RSA, minted in memory** for the server and each
  client. That is the only size both Basic128Rsa15 (at most 2048) and
  Basic256Sha256 (at least 2048) accept, and the server's one certificate
  serves both of its secured endpoints.
- **Each stage has a bound**: `connectBound` for GetEndpoints and Connect,
  and the shorter `afterConnectBound` for the recorded request once
  Connect has returned. A row waits for Connect to return before tearing
  the server down, so the teardown does not break a Connect still in
  flight.

Every row names this fixture: `grep -c "See harness.go"
tests/session/*_test.go` prints 1 for each. `harness.go` is the fixture, not
a row.

## Where a row's evidence comes from

The rows read a request that gopcua's server decoded, so the token passed
through gopcua's codec on its way to the row. As in the server package, two
things keep the verdict independent of it:

- **The expected values are literals in the row.** The EncryptionAlgorithm
  URIs come from Part 7's profile tables as the tree quotes them
  (uapolicy/policyBasic256Sha256.go:38-42), and the PolicyIDs are strings
  the row wrote into the endpoint description. Reading `uapolicy`'s
  `EncryptionURI()` would let the library grade itself.
- **One row decrypts with the standard library.**
  `empty_token_policy_means_the_channels_policy_test.go` decrypts the
  Password with `crypto/rsa.DecryptOAEP` and the server's key and requires
  the plaintext to carry the row's password. A client that names one
  algorithm and encrypts with another fails. The legacy-first row relies
  on this proof and names it, as `../README.md` allows. The three binding
  rows decrypt through the harness's `decryptUserNamePassword` - the same
  crypto/rsa proof - to name which key the recorded Password went to, the
  attacker's or the server's, so a client that faked the binding while
  accepting the substituted certificate would be named by its own
  evidence.

Both halves are still gopcua, so a symmetric codec bug that survives the
decryption would go unnoticed. UA-.NETStandard, Eclipse Milo, open62541 and
node-opcua were read from source for both rows; each row's header says what
they do.

## When a row declines

A row declines when the fixture fails: no free port, a key that would not
mint, a server that would not start, a GetEndpoints that runs past
`connectBound`, or no ActivateSession request within `afterConnectBound`
once Connect has returned. A run past a bound is a decline because a
loaded machine can cause it, as `../README.md` says. Connect runs under a
context bounded by `connectBound`, so a slow Connect is cut off and lands
in the last case. That case covers both a client that never sent the
request and a server that never received it, so the row cannot blame the
library.

A failure in gopcua's own code is scored with `t.Errorf` as "gopcua's own
behaviour made this run unscoreable", because both halves are under test:
a GetEndpoints that fails within its bound, a client `opcua.NewClient`
will not build, a server-built token list without the shape the row
needs, or a recorded token the row cannot read. Two cases differ. A token
list the row rewrote itself without the needed shape is the row's mistake
and declines. A token of the wrong type is an ordinary failure, because
the client was configured to send a UserNameIdentityToken.

The binding rows add two more declines of their own, both because the
run cannot be pinned on the library: a scored run whose proxy rewrote no
CreateSession response (the stimulus the row scores was never served),
and a scored run that ends with neither the ActivateSession request nor
the `Bad_SecurityChecksFailed` refusal - a Connect that fails another
way could be a broken fixture as easily as a wrong fix.

## The knownBug ledger, 2026-12-23

No row carries a constant today; the two CreateSession binding constants
of GHSA-75p6-j3mx-j9jw went out in the commit that merged that fix, as
their ledger entries record.

| row | state |
|---|---|
| `empty_token_policy_means_the_channels_policy_test.go` | No constant; gopcua passes (measured 2026-11-18). Two library paths fall back to the channel's policy: `SecurityFromEndpoint`'s else-branch (config.go:465-469) and `EncryptUserPassword` (uasc/secure_channel_crypto.go:67-70). Measured mutants: setting the else-branch to `ua.SecurityPolicyURINone` sends the password in the clear and turns the row red. Deleting either fallback alone leaves it green, because the other one covers. Deleting both makes `uapolicy.Asymmetric("")` fail before anything is sent, and the row declines. |
| `legacy_first_username_policies_use_the_endpoints_own_test.go` | Constant deleted when the suite was rebased onto #914; gopcua passes (measured 2026-11-18). `SecurityFromEndpoint` takes the first USERNAME policy that names the endpoint's own SecurityPolicy or none (config.go:436-447). Before #914 it took the first policy whose TokenType matched, and both arms sent the legacy PolicyID with `rsa-1_5`. A half fix that sends the right PolicyID under the legacy algorithm fails both arms (measured). |
| `unverified_server_signature_fails_connect_test.go` | No constant; gopcua passes (measured 2026-11-26). CreateSession returns the verification error and Connect hands it back (client.go:860-866). Before the fix, the error was only logged, CreateSession returned no session, and Connect dereferenced the nil session and crashed; reverting the fix fails the row with that crash (measured). |
| `substituted_server_certificate_fails_connect_on_a_secured_channel_test.go` | Constant deleted in the fix of GHSA-75p6-j3mx-j9jw; gopcua passes (measured 2026-12-23). Before the fix the client checked only that the ServerSignature matches the ServerCertificate it comes with (client.go:921), so the hostile server got the session and the password. Arms are keyed on the ActivateSession request the client sends after accepting, so an implementation that never reaches the stimulus cannot land in the green arm. Measured, in a throwaway copy of the package: a fix that compares the leaf and answers `Bad_SecurityChecksFailed` turns the row red demanding the constant's deletion, and green once the constant and its arms are deleted; a fix that refuses every response fails the genuine-certificate control; the garbage-signature control stays green under all three. |
| `substituted_server_certificate_fails_connect_on_a_none_channel_test.go` | Constant deleted in the fix of GHSA-75p6-j3mx-j9jw; gopcua passes (measured 2026-12-23). Before the fix the client encrypted the UserName password to whatever ServerCertificate the response carried (client.go:948,997), and on a None channel no signature check ran first. Measured, in the same throwaway copy: the same leaf-comparing fix turns the row red demanding the constant's deletion, and green once the constant and its arms are deleted; a fix that refuses every response fails the passthrough control. Declared exception: node-opcua 2.187.19+5d1a2eb skips the whole check on SecurityMode None, so it would fail this row; Table 15's None sentence excepts only channels whose UserTokenPolicies require no encryption, and this row's names one that does. |
| `none_channel_without_encrypted_tokens_ignores_the_response_certificate_test.go` | No constant; gopcua passes (measured 2026-12-23). The row is the tripwire for Table 15's exception: measured, in a throwaway copy of the package, a binding check that refuses whenever the channel's certificate is known - the fix without `table15IgnoresCertificate` (client.go) - turns both rewriting arms red with the Bad_SecurityChecksFailed refusal (the substituted certificate and the empty one open62541 answers with), while the passthrough control stays green; with the exception, all three arms connect. The exception reads the channel's policy and the selected token policy's URI (SessionConfig's AuthPolicyURI) and must not lift the neighbouring None-channel row's refusal, whose policy names Basic256Sha256. |
| `server_certificate_chain_led_by_the_channels_leaf_connects_test.go` | No constant; gopcua passes it - but at HEAD only vacuously, because nothing compares the response's certificate at all (measured 2026-12-23). The row is the tripwire for the fix: measured, in the same throwaway copy, a fix that compares the field's bytes instead of its leaf turns it red, while the leaf-comparing one leaves it green. |

## What the package deliberately does not score

Two more sentences of §7.41's field are out of scope:

- "the Client shall only use a ServerCertificate which it trusts to
  encrypt UserIdentityTokens with tokenType USERNAME or ISSUEDTOKEN" is
  about validating the server's certificate, not about choosing a policy.
- "When a UserTokenPolicy is returned in an EndpointDescription all of
  the information needed to use that UserTokenPolicy shall be in the
  EndpointDescription" binds the server's endpoint construction, not the
  client.

Of §5.5.1's three-item list, only item 2 - the certificate binding - has
rows. Item 1, "The ApplicationUri specified in the Server Certificate is
the same as the ApplicationUri provided in the EndpointDescription
returned from CreateSession response", and item 3, the comparison of the
endpoint lists, have no rows: nothing in the tree blocks them, nobody has
written them, and the binding rows' headers say so. The trust half of
the binding - OPC 10000-4 §7.40.2.1's "ensure it is trusted" - is also
unwritten: the binding rows score that the client refuses a substituted
certificate; whether the accepted certificate is trusted is a separate,
not-yet-scheduled hardening.

NOT-TESTED.md holds the sentence that has no row because of the tree
itself: the ECC and RSA_DH prohibition under SecurityMode None.
