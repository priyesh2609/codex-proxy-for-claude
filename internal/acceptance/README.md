# Internal live acceptance controller

This package contains the inference-bearing probes reserved for final local
acceptance. It is intentionally not exposed through `codex-proxy`.

The live runner is excluded from ordinary builds by the `liveacceptance` build
tag. A live run requires an exact `CODEX_PROXY_ACCEPTANCE_SCENARIO` value, the
loopback proxy root URL, the running proxy's `DATA_DIR`, and a private arm file.
The test opens its own SQLite/WAL handle, issues an unpinned key with the
identity `acceptance/local/controller`, keeps the plaintext only in memory,
and revokes it on both success and failure.

Current status: `enterprise-pinned`, `enterprise-pinned-retry`, and `overflow`
all have consumed immutable ledgers. None passed live acceptance, and no rerun
is authorized. The invocation and guard details below are retained only for
audit history; they do not authorize a live run.

The historical arming procedure read the startup ID from the loopback `/health`
response and used a `0600` JSON arm file containing exactly these fields:

```json
{"version":1,"scenario":"enterprise-pinned-retry","startup_id":"32-lowercase-hex-characters","nonce":"64-lowercase-hex-characters"}
```

Generate the nonce from 32 random bytes, for example with
`openssl rand -hex 32`; it is not a client key. The runner verifies the arm
file, atomically creates a permanent `0600` scenario ledger under
`$DATA_DIR/acceptance-ledger`, syncs it, and only then issues the ephemeral
client key. It removes the arm file after ledger creation but never removes the
ledger. A consumed scenario cannot run again, including under `go test
-count=N`. The arm file and ledger must never contain a `cdx_` key or auth
material.

The armed selector accepted only `enterprise-pinned`,
`enterprise-pinned-retry`, or `overflow`. The historical invocation shape was:

```sh
CODEX_PROXY_ACCEPTANCE_SCENARIO=enterprise-pinned-retry \
CODEX_PROXY_ACCEPTANCE_BASE_URL=http://127.0.0.1:10001 \
CODEX_PROXY_ACCEPTANCE_ARM_FILE=/private/path/enterprise-pinned-retry-arm.json \
DATA_DIR=/path/to/proxy-data \
mise exec go@1.25.14 -- go test -tags=liveacceptance ./internal/acceptance -run '^TestLiveAcceptance$' -count=1 -v
```

The pinned two-turn contract is deterministic. Its first request enables
thinking, asks for high effort, and has the model calculate from `7` by applying
`x = 3*x + 1` exactly five times. The response must contain exactly two blocks
in order: one non-empty, signed thinking block, then one `phase0_probe` tool use
with exactly `{"value":"1822"}`. Text in this first response is invalid. The
continuation preserves their thinking, signature, tool ID, name, and input,
returns the controlled tool result, disables further tool use, and requires
final text exactly `PHASE0_OK`.

The original `enterprise-pinned` ledger is consumed. It records exactly one
Enterprise inference; the provider returned text plus tool use without a
thinking block, so the validator rejected the response and no continuation was
sent. The `enterprise-pinned-retry` ledger was consumed by a local `401` before
upstream because the running process did not yet see the newly issued client
key. This occurred before the later dynamic-key visibility fix, and no
Enterprise inference was made. Neither scenario passed acceptance. The
original pin used session `00000000-0000-4000-8000-000000000001`; the targeted
retry used `00000000-0000-4000-8000-000000000003`.

The Pro-only rehearsal used the exact same two-turn contract on the Pro pin.
This diagnostic is not an armed Enterprise scenario and cannot select another
route:

```sh
CODEX_PROXY_PRO_DIAGNOSTIC=pro-only \
CODEX_PROXY_ACCEPTANCE_BASE_URL=http://127.0.0.1:10001 \
DATA_DIR=/path/to/proxy-data \
mise exec go@1.25.14 -- go test -tags=liveacceptance ./internal/acceptance -run '^TestLiveProPinnedDiagnostic$' -count=1 -v
```

It uses fixed session `00000000-0000-4000-8000-000000000004` and an ephemeral
client key with its controller hardcoded to the Pro-pinned route. A passing Pro
diagnostic does not authorize or report a successful Enterprise retry.

The overflow scenario required a newly started proxy whose effective Pro RPM
limit was exactly `1`. Its loopback preflight required used count `0`, and the
startup ID had to match the arm file and inference responses. The consumed run
used session `00000000-0000-4000-8000-000000000002`; step 1 made exactly one Pro
request and returned signed thinking plus text, but the old validator rejected
it. The Enterprise step was not attempted, and the scenario did not pass.

The controller never retries HTTP requests, refuses redirects, requires the
proxy evidence headers on every response, and stops immediately when any
evidence or stream validation fails. Do not re-run a consumed scenario merely
to collect logs; reproduce failures with hermetic tests or the Pro account.
There is no remaining exception to the no-rerun rule: all three ledgers exist
and remain authoritative even though none of the scenarios passed.
