# Phase 0 go/no-go

**Transport verdict:** GO=yes
**Phase completion gate:** closed; live refresh succeeded through the proxy-owned encrypted store
**Date:** 2026-09-17
**Owner ToS accepted:** yes

The captures in `fixtures/codex/pro` and `fixtures/codex/enterprise` are the
frozen live contract for v1. Both traces used the direct Codex Responses HTTP
transport and completed a two-turn tool round trip. Secrets, account IDs,
session IDs, cookies, and encrypted continuity bytes were redacted before the
fixtures were written.

| Id | Frozen value | Result |
|---|---|---|
| P0.1 URL | `https://chatgpt.com/backend-api/codex/responses` | Both accounts returned 200. |
| P0.1 transport | HTTP/2 POST carrying SSE bytes | GO. A valid live stream had no response `Content-Type`; parsing is driven by the streaming request contract and SSE framing, not the response media-type header. WebSocket support is not required for v1. |
| P0.1 headers (names) | `Authorization`, `chatgpt-account-id`, `Content-Type`, `Accept`, `Accept-Encoding`, `originator`, `User-Agent`, `version`, `session-id`, `thread-id` | Identical request header names on both captures. `OpenAI-Beta` was absent and must not be invented. Header bags remain subscription-local. |
| P0.1 session-id == prompt_cache_key? | yes; `thread-id` used the same session value | Freeze the unprefixed Claude session identifier on all three wire fields. |
| P0.2 store / include | `store:false`; `include:["reasoning.encrypted_content"]` | Accepted on both accounts. |
| P0.2 blob bytes (approx) | raw byte count deliberately not retained; a non-empty encrypted blob was observed on turn 1 for both accounts | The helper redacts ciphertext before persistence. Each observed SSE frame fit the 2 MiB frame cap and each response fit the 16 MiB body cap. Runtime SigStore entries remain strictly byte-bounded and subscription-scoped. |
| P0.3 prompt_cache_key present | yes | Present on both turns and both accounts. |
| P0.3 turn2 cached_tokens | Pro=0; Enterprise=0 | Cache hit is best-effort; presence of stable fields is the v1 success criterion. |
| P0.3 prefixed vs unprefixed key hits | unprefixed=0; prefixed not attempted | The fallback comparison is only required when unprefixed produces a hit. Keep the captured unprefixed wire shape; do not add a subscription prefix. |
| P0.4 prompt_cache_options.ttl | omitted | Accepted. Keep omitted in v1. |
| P0.5 tokenizer | `o200k_base`: compact serialized `instructions` + `input` + `tools` = 162; provider input = 219; relative error = 26.03% | Outside +/-5%. Freeze `fixtures/codex/tokenizer.json` to `unscaled_local`; `/count_tokens` returns the last provider total for that session when available, otherwise the unscaled local count. |
| P0.6 image | not attempted | Preserve image forwarding. Translate an upstream image rejection to Anthropic 400 without a text-only retry. Catalogs advertise text and image input on every captured model. |
| P0.7 429 shape | no 429 observed | Parse in frozen order: `Retry-After`, then `x-codex-*-reset-at`, then a five-second default. Treat a usage-limit SSE event as 429. Do not spend Enterprise inference on failure-path discovery. |
| P0.8 Pro vs Ent header diff | Request header names identical. Pro alone returned `x-codex-bengalfox-*` response headers. Upstream plan: Pro=`pro`, Enterprise=`business`. | Keep separate transports and header bags. Preserve `enterprise` as the proxy subscription identity. |
| P0.8 model ids present | Pro and Enterprise: `gpt-reserve`, `gpt-5.6-sol`, `gpt-5.6-terra`, `gpt-5.6-luna`, `gpt-5.5`, `codex-auto-review` | Exact strings frozen. The live probe used `gpt-5.5` on both accounts. Catalog defaults differ by subscription and must not be shared. |
| P0.8 maxContextTokens | selected `gpt-5.5`: Pro=272000, Enterprise=272000; no captured model reaches 1,000,000 | Do not advertise a `[1m]` alias. Other captured models report `max_context_window=872000` but `context_window=272000`. |
| P0.9 temperature in body? | no | Omit client sampling fields from GPT-5.x upstream requests. The completed response may report server defaults; that is not a request contract. |
| P0.10 login path used | existing Codex auth files imported read-only; no SDK login or `codex login` invocation | V1 is import-only by owner decision. Proxy-triggered login is out of scope. |
| P0.10 auth store | source=`auth.json` files; destination=custom AES-256-GCM encrypted SQLite rows | Source files remain immutable. Missing or invalid encryption key with existing rows must fail startup closed. |
| P0.11 reasoning.summary auto | present and accepted | Keep `reasoning.summary:"auto"` with the translated effort. Both turn-1 traces emitted reasoning summary events and encrypted continuity. |
| P0.12 catalog GET URL | `https://chatgpt.com/backend-api/codex/models?client_version=0.152.1` | Captured successfully for both accounts. Catalog probes are non-inference traffic. |

## Observed event and usage contract

- Turn 1 emitted reasoning summary deltas and parts, a function call, and
  `response.output_item.done`. The terminal `response.completed.output` was
  empty, so completed output items are assembled from
  `response.output_item.done`.
- Turn 2 emitted text deltas and a completed assistant message. Pro usage was
  317 input / 8 output tokens; Enterprise usage was 330 input / 8 output
  tokens. Both reported zero cached tokens.
- A terminal SSE event is sufficient to finish the request; the client must not
  wait indefinitely for TCP EOF.
- Duplicate completed output item identities are rejected instead of replayed.

## Fallbacks applied

- P0.3: prompt cache hits are best-effort because both identical-session second
  turns reported zero cached tokens. The wire key remains unprefixed and equal
  to `session-id` and `thread-id`.
- P0.5: tokenizer mode is `unscaled_local`; a session's last provider input
  total wins when available.
- P0.6: image rejection is surfaced without a lossy retry.
- P0.7: the documented 429 parsing precedence applies because no live 429 was
  induced.
- P0.10: the owner-approved encrypted import store replaces SDK/device login
  paths.

Refresh was validated only after Phase 3 provided atomic encrypted persistence
and the hermetic rotation/retry suite passed. Both source files were imported
read-only, then one live refresh was performed per subscription. Pro and
Enterprise remained `ok`; each encrypted row advanced from generation 1 to 2;
the Enterprise upstream plan remained `business` while its proxy identity
remained `enterprise`; and both source files remained byte-for-byte unchanged.
No token value or OAuth response body was retained in the fixtures or logs.

The local credential store was also verified at `0700` for the data directory
and `0600` for both `credentials.key` and the SQLite database. A byte scan found
none of the source access, refresh, ID, or account values in the database,
SQLite sidecars, or key file.

`codex exec` and SDK `thread.run()` are explicitly out of scope for the proxy
hot path. The implementation uses the direct HTTP Responses transport frozen
above.

<!-- codex-proxy-phase0-evidence-v1 {"approval_commit":"762801300702bb89a75251b4e36ae90d43b40ef1","approved":true,"claude_code_build":"claude-cli/2.1.282","fixture_sha256":"73e8149e54476e38f0e70453f5ed709085e31547b00baadadaf38d0b230b9b8e","native_model_ids":["claude-opus-5-5"],"record_sha256":"f9bb0122cfa8dc2b998e0082de2040554136e886f427202b543b2bb19917e0a2","schema":"codex-proxy/phase0-evidence/v1","stage_id":"a2935b1948d3bab5573ef1d0de5b72b0","state_sha256":"4a05feb4bf8ac7230a946d03bca56fb6da8bdff837c2d85d74f60dd85d15e471"} -->
