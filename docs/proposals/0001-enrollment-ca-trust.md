# Proposal 0001: Enrollment CA trust options

- Status: Proposed
- Date: 2026-12-10
- Scope: `sagax login`, `internal/client`, `internal/cli`, enrollment docs
- Related: `docs/user-guide.md`, `docs/deployment.md`, `deploy/helm/sagax-broker`

## Summary

`sagax login` must authenticate the broker before it sends a one-time
enrollment token. Today it accepts exactly one trust anchor: a CA file passed
with `--ca`, or a CA fingerprint embedded in a token-file token minted with
`sagax token new --ca ca.crt`. Tokens minted by `kubectl create token`
(TokenReview) are opaque ServiceAccount JWTs and cannot embed a CA pin, so
those users must pass `--ca ca.crt` on the first login.

This proposal adds three complementary trust anchors and fixes the confusing
error that appears when no anchor is provided:

1. **System roots fallback** for brokers whose certificate is publicly
   trusted, so `sagax login` needs no `ca.crt`.
2. **`--ca-pin` / `SAGAX_CA_PIN`**, so an operator can hand out only the
   SHA-256 fingerprint of the CA instead of the full certificate.
3. **Explicit trust-on-first-use (TOFU) bootstrap** for isolated test
   environments, with a loud warning and a pinned CA for later connections.

All three are client-side and backward compatible. Existing `--ca` and
token-pin behavior stays unchanged. TOFU is never the default.

## Background

The broker speaks TLS 1.3 with mandatory client certificates for normal
endpoints; `/v1/enroll` is the exception because the caller has no client
certificate yet. The CA certificate has two roles from the CLI's point of view:

- It is the root of trust for the broker's **server** certificate. The CLI
  uses it to verify the certificate chain and the requested hostname before
  sending the enrollment token. Without it, a network attacker can intercept
  the first login, steal the one-time token, and enroll their own key.
- It is stored under `~/.config/sagax/identity/ca.crt` after login and reused
  by every later command. The CA is public; only the broker holds
  `ca.key`. The same CA also signs the client certificates issued after
  enrollment.

Token-file tokens already solve the bootstrap problem: `sagax token new --ca
ca.crt` embeds the SHA-256 of the CA certificate in the token, and the CLI
verifies the broker against that pin. TokenReview tokens cannot do this
because their contents are controlled by the Kubernetes API server.

### Current behavior and the bug

`internal/client.loadTLSConfig` requires a CA file or a CA pin before it
builds the TLS config. The guard is:

```go
if cfg.CAFile == "" && len(cfg.CAPin) == 0 && !cfg.AllowNoClientCert {
    return nil, fmt.Errorf("a CA bundle or a pinned enrollment token is required")
}
```

`AllowNoClientCert` is true for enrollment, so the guard does not fire. The
code then calls `os.ReadFile("")` and prints:

```text
sagax: read CA file: open : no such file or directory
```

That message does not tell the user which flag to pass. The guard should
apply to every TLS client, regardless of whether a client certificate is
required.

## Goals

- Let `sagax login` succeed without a separate `ca.crt` when a secure
  alternative exists.
- Never silently skip certificate verification.
- Produce actionable errors that name all supported trust anchors.
- Keep existing token-file pin behavior and `--ca` behavior unchanged.
- Keep the broker unchanged.

## Non-goals

- Changing how the broker certificate is provisioned (cert-manager, public
  CA issuance, or rotating the private CA).
- Making TOFU the default or hiding its warning.
- Per-user ServiceAccount identity. TokenReview currently accepts one
  ServiceAccount, so every TokenReview user shares
  `system:serviceaccount:<namespace>:<sa>`. That is a separate proposal.
- Storing a CA pin in `config.json` for normal commands. Login persists the
  broker CA returned by the enroll response, so later commands keep using
  `ca_file`.

## Option 1: system roots fallback

### Design

When `sagax login` has no explicit CA file and no CA pin, build the TLS
config with `x509.SystemCertPool()` instead of failing immediately. Normal
hostname verification and TLS 1.3 still apply. If the broker certificate is
publicly trusted (for example, issued by Let's Encrypt), login works with no
extra flags:

```bash
sagax login https://broker.example.com:8443
```

If the broker uses a private CA and the OS does not trust it, the handshake
fails with `x509: certificate signed by unknown authority`. The CLI maps that
error to a hint:

```text
sagax: the broker certificate is not trusted by this system's root store.
Pass --ca ca.crt, or --ca-pin <sha256>, or use --trust-on-first-use only in
an isolated test environment.
```

### Scope

Apply the fallback to `sagax login` only. Normal commands read `ca_file` from
the config that login writes; if that file is missing, they keep failing with
the existing explicit error. This keeps the blast radius small and avoids
surprising existing private-CA users.

### Security

System roots are a standard trust store. Using them is not a downgrade: the
broker certificate still must chain to a root the operating system trusts and
match the requested hostname. A private CA fails closed. Enterprise MITM
proxies that install their own root are an OS-level trust decision, not a
sagax decision.

### Testing

- Unit: inject a custom `*x509.CertPool` (add a `SystemRoots` field to
  `client.Config` for tests) and assert that a certificate in the pool is
  accepted and a certificate outside it is rejected.
- Unit: assert the "unknown authority" error is mapped to the hint above.
- Integration: `httptest.NewTLSServer` with a certificate added to the test
  pool; login succeeds without `--ca`.
- E2E: not available on `main-test` because it uses a private CA. Document
  the limitation.

## Option 2: `--ca-pin`

### Design

Add a global flag and environment variable:

```text
--ca-pin <sha256>       SHA-256 of the broker CA certificate
SAGAX_CA_PIN=<sha256>   environment equivalent
```

Accept lowercase or uppercase hex, with or without `:` separators, and an
optional `sha256:` prefix. Normalize to 32 bytes. The verifier already exists:
`client.pinnedVerifier` finds the certificate in the peer chain whose SHA-256
matches the pin, uses it as the root, and verifies the leaf for the requested
server name.

The operator can compute and distribute the pin with:

```bash
openssl x509 -in ca.crt -noout -fingerprint -sha256
```

`sagax token new --ca ca.crt` should also print the pin value it embedded,
so the operator can copy it into the same message as the token.

### Precedence

Define one deterministic order and document it:

1. `--ca ca.crt`: use the full CA file. If the token carries a pin, or
   `--ca-pin` is also present, cross-check that the file contains a
   certificate matching the pin. A mismatch is fatal.
2. `--ca-pin`: use the pin verifier.
3. Token pin: use the pin verifier.
4. System roots: use `x509.SystemCertPool()`.
5. Otherwise: fail with the actionable error.

`--ca` and `--ca-pin` together are allowed only for the cross-check. A token
pin and a different `--ca-pin` are a fatal conflict. This prevents a stale
token from silently selecting a different CA.

An explicitly passed `--ca` that does not exist is an error; do not silently
fall back to the token pin or system roots. A stale `ca_file` from an old
config may still fall back to the token pin, because the config is not an
explicit user decision on this invocation.

### Security

A CA fingerprint is public, not a secret. Passing it out of band is safe. It
is shorter than a certificate and can be pasted next to the broker URL and
the one-time token. Rotation requires distributing the new CA or pin before
the broker certificate changes.

### Testing

- Unit: parse valid and invalid pin formats; reject wrong length and non-hex.
- Unit: pin verifier accepts the matching CA, rejects a wrong pin, and
  rejects a hostname mismatch.
- Integration: login with `--ca-pin` succeeds; login with a wrong pin fails;
  login with `--ca` plus a mismatched pin fails.
- E2E on `main-test`: use the private CA fingerprint; both `--ca ca.crt` and
  `--ca-pin <fingerprint>` must work.

## Option 3: explicit TOFU bootstrap

### Design

Add a login-only flag:

```text
--trust-on-first-use   accept the broker CA on the first connection and pin it
SAGAX_TRUST_ON_FIRST_USE=true
```

Behavior:

1. Perform the TLS handshake with `InsecureSkipVerify=true` but capture the
   peer certificate chain in `VerifyPeerCertificate`.
2. Verify the leaf hostname against the broker URL. Hostname verification is
   still mandatory; only chain verification is skipped.
3. After enrollment, verify that the captured leaf chains to the CA returned
   by the broker, using the captured chain as intermediates. This works
   whether the server sends the root or only an intermediate, and it ensures
   the stored CA actually validates the certificate seen during bootstrap.
   Fail if the chain does not verify.
4. Write the returned CA to `~/.config/sagax/identity/ca.crt` and save the
   config.
   Later commands use the normal CA file path, not TOFU.
5. Print a warning to stderr with the pinned fingerprint and an instruction
   to verify it out of band.

TOFU only applies when there is no usable CA. If a CA already exists, require
`--force` to re-pin; otherwise an attacker could talk a user into replacing a
pinned CA. Combining `--trust-on-first-use` with `--ca` or `--ca-pin` is a
fatal error, because the explicit anchors already define trust.

### Security

TOFU is vulnerable to a man-in-the-middle on the first connection: an
attacker can present their own certificate, receive the one-time token, and
either relay the enrollment or use the token themselves. The flag is
therefore opt-in, login-only, and loud. It is acceptable only in isolated test
environments where the broker is reached over a trusted network. It must never
be enabled by an agent or a script without a human decision.

### Testing

- Unit: capture the chain, derive the CA, write it, and print the warning.
- Unit: hostname mismatch still fails.
- Unit: a second connection uses the pinned CA and rejects a different CA.
- Integration: self-signed `httptest` server; first login with TOFU succeeds,
  second login without TOFU uses the pinned CA, and a server with a different
  certificate fails.
- E2E: do not run TOFU against `main-test`. Test only in a disposable
  environment.

## Alternatives considered

- **Always require `--ca` (status quo).** Rejected: it is exactly the friction
  this proposal removes, and it is unnecessary when the broker certificate is
  publicly trusted.
- **Embed the CA pin in the ServiceAccount token.** Not possible: the
  Kubernetes API server controls the token contents.
- **Reuse the kubeconfig CA.** Only works if the broker certificate is signed
  by the same CA as the Kubernetes API server. The chart does not guarantee
  that, and it would couple the broker PKI to the cluster PKI.
- **Fetch the CA over plaintext HTTP.** This is TOFU with a weaker transport
  and no hostname verification; rejected in favor of the explicit TLS TOFU
  option.
- **Public CA only.** Does not help private-CA deployments such as
  `main-test`.

## Recommended default

Implement all three options with this behavior:

- `sagax login` without flags uses system roots, then fails with a hint for
  private CAs.
- `--ca-pin` is the recommended low-friction path for private CAs: the
  operator sends the broker URL, the one-time token, and one 64-character
  fingerprint.
- `--ca ca.crt` remains the fully explicit path and the break-glass option.
- `--trust-on-first-use` exists only for isolated environments and is never
  implied by the absence of other flags.

## Implementation plan

1. **Fix the trust-anchor guard.** In `internal/client.loadTLSConfig`, require
   a CA file, a CA pin, system roots, or TOFU even when `AllowNoClientCert`
   is true. Return the actionable error instead of calling `os.ReadFile("")`.
2. **Add pin plumbing.** Add `CAPin []byte` to `cli.Options`, parse
   `--ca-pin`/`SAGAX_CA_PIN`, and pass it to `client.Config.CAPin`. Reuse
   `pinnedVerifier`; do not add a second verifier.
3. **Add system roots.** Add `UseSystemRoots bool` (and an injectable
   `SystemRoots *x509.CertPool` for tests) to `client.Config`. Set it for
   enrollment only. Map `x509.UnknownAuthorityError` to the hint.
4. **Add TOFU.** Add `BootstrapTOFU bool` and a thread-safe chain capture to
   `client.Config`. Implement hostname-only verification during bootstrap,
   derive and persist the CA after enrollment, and print the warning. Gate
   re-pinning behind `--force`.
5. **Print the embedded pin.** In `sagax token new`, print the SHA-256 value
   when `--ca` is used, not just `ca_pin: embedded`.
6. **Tests.** Add unit and integration tests for precedence, pin formats,
   system roots, unknown-authority hints, TOFU pinning, and re-pin
   protection. Keep existing token-pin tests green.
7. **Docs.** Update `docs/user-guide.md`, `docs/deployment.md`, both broker
   READMEs, `deploy/helm/sagax-broker/templates/NOTES.txt`, and the embedded
   skill. Add zh-CN companions. Document the precedence table and the TOFU
   warning.
8. **Rollout.** No broker change. Ship the CLI changes together; the flags
   are additive. Existing users who pass `--ca` see no behavior change; users
   who omit it get the new fallback and hint.

## Security considerations

- **No silent downgrade.** System roots, a CA file, and a pin all verify the
  chain and hostname. Only explicit TOFU skips chain verification, and it
  still verifies the hostname.
- **Constant-time pin comparison.** `pinnedVerifier` already uses
  `subtle.ConstantTimeCompare`. Keep it.
- **CA rotation.** Distribute the new CA or pin before rotating the broker
  certificate. TOFU users must re-pin with `--force` and verify the new
  fingerprint out of band.
- **Token theft.** TOFU exposes the one-time token to a first-connection
  attacker. Document that `--ca-pin` is preferred whenever an out-of-band
  channel exists.
- **System root store.** The OS administrator controls it. Do not add
  application-specific roots to it.
- **Logging.** Log the trust method (`ca_file`, `ca_pin`, `token_pin`,
  `system_roots`, `tofu`) on login. Never log the token or private key.

## Open questions

- Should system roots fallback apply to normal commands when `ca_file` is
  missing, or remain login-only?
- Should `config.json` grow a `ca_pin` field so normal commands can use a pin
  without a CA file? Login currently persists the CA, so this may be
  unnecessary.
- Should TOFU require an additional `--yes` for non-interactive callers?
- Should `sagax token new` print the pin by default, or only with a flag?
- Should we add a `sagax ca pin --ca ca.crt` helper for operators?
- Should the broker expose its CA fingerprint through an unauthenticated
  endpoint? It would still be untrusted without an out-of-band comparison.

## Decision requested

- Approve all three options and the precedence order above.
- Confirm that system roots fallback is login-only.
- Confirm the TOFU flag name and the `--force` requirement for re-pinning.
- Confirm that per-user ServiceAccount identity remains a separate proposal.

## Acceptance criteria

- `sagax login https://broker` succeeds without `--ca` when the broker
  certificate chains to a system root.
- `sagax login --ca-pin <sha256>` succeeds and a wrong pin fails.
- `sagax login --trust-on-first-use` pins the CA, prints a warning, and later
  commands use the pinned CA.
- No trust anchor produces one actionable error that names `--ca`,
  `--ca-pin`, and `--trust-on-first-use`.
- Existing token-file pin and `--ca` behavior is unchanged.
- `go test ./...`, `go vet ./...`, `gofmt`, and `make helm-test` pass.
- English and zh-CN docs describe the same behavior.
