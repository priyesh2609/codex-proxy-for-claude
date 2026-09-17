# Internal live acceptance controller

This package contains the two inference-bearing probes reserved for final local
acceptance. It is intentionally not exposed through `codex-proxy`.

The ordinary Go suite makes no live calls. A live run requires an exact
`CODEX_PROXY_ACCEPTANCE_SCENARIO` value, the loopback proxy root URL, and the
running proxy's `DATA_DIR`. The test opens its own SQLite/WAL handle, issues an
unpinned key with the identity `acceptance/local/controller`, keeps the
plaintext only in memory, and revokes it on both success and failure.

Run only one selected scenario at a time:

```sh
CODEX_PROXY_ACCEPTANCE_SCENARIO=enterprise-pinned \
CODEX_PROXY_ACCEPTANCE_BASE_URL=http://127.0.0.1:10001 \
DATA_DIR=/path/to/proxy-data \
mise exec go@1.25.14 -- go test ./internal/acceptance -run '^TestLiveAcceptance$' -count=1 -v
```

The overflow scenario additionally requires a newly started proxy whose Pro
RPM limit is `1`, plus the explicit assertion
`CODEX_PROXY_ACCEPTANCE_FRESH_RPM_PROCESS=1`. It performs exactly one Pro POST
followed by one Enterprise POST. The pinned scenario performs exactly two
Enterprise POSTs: a forced tool call and its tool-result continuation.

The controller never retries, refuses redirects, requires the proxy evidence
headers on every response, and stops immediately when any evidence or stream
validation fails. Do not re-run either scenario merely to collect logs; first
reproduce any failure with hermetic tests or the Pro account.
