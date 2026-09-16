# Phase 0 capture schema (version 1)

This is scaffolding for captures produced by `cmd/phase0-capture`. It contains no
live observations or preconstructed subscription fixtures. A controller reviews
the generated artifacts before committing them and makes the Phase 0 decision.

Each capture directory contains `model-catalog.http.json`,
`responses-turn1.http.json`, `responses-turn2.http.json`, and
`capture-summary.json`. Existing output directories are refused. Files are 0600,
the final directory is 0700, and the directory is published by one atomic rename
after every file has been written and synced. Symlink path components are refused.
Use canonical paths (for example, a symlink such as `/tmp` may be rejected).

The HTTP fixtures contain:

- `schema_version`: `1`.
- `subscription`: independently selected `pro` or `enterprise`.
- `captured_at`: UTC timestamp recorded once for that request.
- `transport`: observed HTTP protocol, such as `HTTP/2.0`.
- `request.method`, `request.url`, `request.headers`: exact method, URL and
  lowercase header names; sensitive values have deterministic placeholders.
- `request.body_json`: **JSON encoded as a string**. Decoding this string gives
  the exact submitted JSON bytes and field order, except explicit secret
  replacements. Do not parse/remarshal it when testing wire order or cache
  prefixes. A JSON object would lose lexical fidelity through serializers.
- `status` and `response_headers`: observed status and response headers.
- `body_json`: the exact model-catalog response JSON, represented the same way.
- `sse`: ordered `{event, data, raw}` frames. `event` is the supplied SSE event
  name (empty when omitted); `data` is the joined data lines; `raw` retains frame
  line endings, field order, and comments after redaction. Comment-only heartbeat
  frames are ignored. `[DONE]` is accepted only after a terminal response.
- `completion`: the observed completed Responses response, including output
  and usage when supplied. Missing or empty output is not filled in here.
- `completed_output_json`: the replay output array **JSON encoded as a string**,
  preserving item bytes except redaction. Completed `response.output_item.done`
  items supply this array when present; a nonempty terminal output must match
  them structurally and in order. Otherwise the terminal array supplies it.
- `completed_output_source`: `output_item_done`,
  `output_item_done_and_terminal`, `terminal`, or `absent`. The last means neither
  source provided items or a terminal array; the replay array is then `[]`.
- `usage`: the upstream usage object unchanged in shape, including nested cached
  token details. Missing usage is omitted; zero cache hits stay zero.
- `nonempty_encrypted_continuity_observed`: whether that response's SSE contained
  a nonempty encrypted-content string before redaction. The summary reports the
  logical OR of the two turn values. Null, empty, and absent content stay false.

The request and catalog fields provide the evidence for model identifiers,
context windows, `store`, `include`, reasoning effort/summary, temperature
presence, `prompt_cache_key`, and `prompt_cache_options`. The helper records
observations; it does not choose or normalize those contract fields.

Secret replacement applies recursively to access, refresh and ID tokens,
bearer values, cookies, account/workspace/organization identifiers, session/thread
identifiers, cache keys, and encrypted reasoning content. Known values are also
removed from echoed text. JWT-shaped strings are removed. Encrypted reasoning
uses `[REDACTED_ENCRYPTED_CONTENT]`; session/thread/cache fields use
`[REDACTED_SESSION_ID]`; other secrets use `[REDACTED]`. Placeholders deliberately
do not fingerprint identities. Cross-subscription identity comparison belongs to
the controller and must not expose the source identifiers.

The helper replays the completed turn-one output, including real encrypted
reasoning held only in memory, between the initial input and supplied follow-up
items. Unindexed done items retain arrival order; fully indexed items require
unique nonnegative contiguous indexes and replay in index order. Mixed streams
are accepted only if every supplied index agrees with its arrival position.
Duplicate indexes, repeated nonempty item IDs (independent of index presence or
value), gaps, malformed items, and terminal conflicts fail closed before turn
two. Omitted or empty item IDs remain supported; duplicate-ID errors contain no
identifier values. Structural comparison ignores JSON object-key order and string
escaping but treats different numeric lexical forms as a conflict, avoiding
rounding of large numbers. An explicit null terminal output is malformed, not
equivalent to an omitted or empty array. The follow-up file is a nonempty JSON
input array; a tool result may use
`"call_id":"${CALL_ID}"`, which requires exactly one completed function call.
Only the request's top-level `input` value is replaced for turn two, retaining
the other bytes and the same reasoning effort/session. No token is accepted in
custom headers; Authorization and account identity come only from the auth file.

The summary reports `refresh: "not_attempted/source_immutable"`. Refresh is
intentionally deferred until credentials have been atomically imported into the
encrypted credential store; rotating a token here could invalidate the source.
There are no automatic retries, CLI/SDK subprocesses, API-key fallback, raw
capture files, tokenizer decisions, or GO/NO-GO conclusions in this helper.

The summary also records `prompt_cache_key_relation`: `absent`, `same_session`,
`subscription_prefixed_session`, or `other`. This evidence is computed before
redaction, so identical placeholders cannot falsely imply that an arbitrary
cache key equaled the session ID on the wire.

Run `mise exec -- go run ./cmd/phase0-capture --help` for the command contract.

Redaction covers known secrets in decoded JSON object keys as well as values.
It fails closed if replacements would create duplicate keys in one object.
Null, empty strings, and container shapes are retained; only nonempty secret
strings are replaced. Loaded auth secrets are rejected in other CLI values,
paths, decoded body strings, or headers before output or network activity.
Every tool result must link uniquely to the one completed function call;
literal IDs and JSON-escaped IDs receive the same validation as placeholders.

Successful Responses bodies always pass through the strict bounded SSE parser,
regardless of Content-Type. The response header map preserves missing or generic
media types exactly as observed. A valid completed SSE event is still required;
a JSON response object is never substituted for the stream.

HTTP errors and SSE parse failures produce classification diagnostics only:
HTTP status, an allowlisted normalized media type, JSON root kind, and allowed
top-level field names with type labels. No body values, arbitrary field names,
header parameters, error messages/codes, or identifiers are emitted. HTTP error
bodies are bounded to the smaller of the response limit and 64 KiB. SSE errors
classify only a prefix captured during the parser's own reads, capped at 64 KiB
and labeled `diagnostic_scope=prefix`. No diagnostic pre-read occurs; the
original body/frame/line/event limits and capture cancellation still apply.
The required endpoint URLs and ordered input files must be based on the
controller's observed contract, not on assumptions built into this command.
