# Internal live acceptance controller

This package contains the two inference-bearing probes reserved for final local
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
{"version":1,"scenario":"enterprise-pinned","startup_id":"32-lowercase-hex-characters","nonce":"64-lowercase-hex-characters"}
```

Generate the nonce from 32 random bytes, for example with
`openssl rand -hex 32`; it is not a client key. The runner verifies the arm
file, atomically creates a permanent `0600` scenario ledger under
`$DATA_DIR/acceptance-ledger`, syncs it, and only then issues the ephemeral
client key. It removes the arm file after ledger creation but never removes the
ledger. A consumed scenario cannot run again, including under `go test
-count=N`. The arm file and ledger must never contain a `cdx_` key or auth
material.

Run only one selected scenario at a time:

```sh
CODEX_PROXY_ACCEPTANCE_SCENARIO=enterprise-pinned \
CODEX_PROXY_ACCEPTANCE_BASE_URL=http://127.0.0.1:10001 \
CODEX_PROXY_ACCEPTANCE_ARM_FILE=/private/path/enterprise-pinned-arm.json \
DATA_DIR=/path/to/proxy-data \
mise exec go@1.25.14 -- go test -tags=liveacceptance ./internal/acceptance -run '^TestLiveAcceptance$' -count=1 -v
```

The overflow scenario requires a newly started proxy whose effective Pro RPM
limit is exactly `1`. Its loopback preflight must report used count `0`, and
the startup ID must match the arm file and both inference responses. It
performs exactly one Pro POST followed by one Enterprise POST. The pinned
scenario performs exactly two Enterprise POSTs: a forced tool call and its
tool-result continuation.

The controller never retries, refuses redirects, requires the proxy evidence
headers on every response, and stops immediately when any evidence or stream
validation fails. Do not re-run either scenario merely to collect logs; first
reproduce any failure with hermetic tests or the Pro account.
