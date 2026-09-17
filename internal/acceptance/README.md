# Internal live acceptance controller

This package contains the inference-bearing probes reserved for final local
acceptance. It is intentionally not exposed through `codex-proxy`.

The live runner is excluded from ordinary builds by the `liveacceptance` build
tag. A live run requires an exact `CODEX_PROXY_ACCEPTANCE_SCENARIO` value, the
loopback proxy root URL, the running proxy's `DATA_DIR`, and a private arm file.
The test opens its own SQLite/WAL handle, issues an unpinned key with the
identity `acceptance/local/controller`, keeps the plaintext only in memory,
and revokes it on both success and failure.

Before arming, read the startup ID from the loopback `/health` response. Create
a `0600` JSON arm file containing exactly these fields:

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

The armed selector accepts only `enterprise-pinned`,
`enterprise-pinned-retry`, or `overflow`. Run only one selected scenario at a
time:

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

The original `enterprise-pinned` ledger has already been consumed. That run
stopped after one Enterprise request because its earlier prompt and validator
did not agree with the provider response; no continuation was sent. Do not
delete that immutable ledger or try to rerun the selector. The
`enterprise-pinned-retry` selector exists only for the separately explicit,
one-shot targeted retry after this specific failure. Arming it is rejected
unless the immutable original ledger is present, and its own ledger makes the
retry single-use. It is not a reusable second budget. The original pin uses
session `00000000-0000-4000-8000-000000000001`; the targeted retry uses
`00000000-0000-4000-8000-000000000003`.

Before that retry, exercise the exact same two-turn contract on the Pro pin.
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

The overflow scenario requires a newly started proxy whose effective Pro RPM
limit is exactly `1`. Its loopback preflight must report used count `0`, and
the startup ID must match the arm file and both inference responses. It uses
session `00000000-0000-4000-8000-000000000002` and performs exactly one Pro
POST followed by one Enterprise POST. A pinned scenario performs at most two
Enterprise POSTs: the deterministic tool request and its result continuation.

The controller never retries HTTP requests, refuses redirects, requires the
proxy evidence headers on every response, and stops immediately when any
evidence or stream validation fails. Do not re-run a consumed scenario merely
to collect logs; reproduce failures with hermetic tests or the Pro account.
The targeted retry above is the sole documented exception to the original
Enterprise scenario budget and remains independently armed and one-shot.
