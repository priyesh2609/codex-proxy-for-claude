# Codex Proxy Phase 4 — Translate Pipeline

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Pure Anthropic JSON ↔ Codex-shaped Responses JSON with SigStore continuity, prefix-stable cache keys, and local `count_tokens`.

**Architecture:** `translate/pipeline.ts` is a pure function of `(anthropicBody, PipelineContext, sigStore) → { responsesBody, prefixSha }`. No HTTP. No SDK.

**Tech Stack:** Phase 1 types + `node:crypto` HMAC + `js-tiktoken` (or `tiktoken`) `o200k_base` unless Phase 0 froze another id.

**Spec:** §6.3 strip list, §6.5–6.6, §18 P0.5.

## Global Constraints

- `thinking.signature` client-visible = HMAC hex only.
- HMAC payload = UTF-8 `{subscription}:{sha256hex(encrypted)}` then HMAC-SHA256 hex.
- HMAC bytes never appear in `instructions` / `input` / `tools`.
- Persistent key: `process.env.SIGNATURE_KEY` or `$DATA_DIR/signature.key` (0600). If neither writable, do not mint signatures (WARN); `hmacKey === null` → no continuity.
- Outbound `store` / `include` / `reasoning.summary` copy **Phase 0 GO-NO-GO** (default `store: false`, `include: ["reasoning.encrypted_content"]`, `summary: "auto"` unless P0.11 omitted).
- Honor `ctx.dropContinuity` and `ctx.promptCacheKey` only — no `opts.dropContinuity` side channel.

---

## File Structure

- Create: `src/translate/sigstore.ts`, `tokenizer.ts`, `pipeline.ts`, `usage.ts`, `tools.ts`
- Test: `tests/translate.pipeline.test.ts`, `tests/translate.cache.test.ts`, `tests/translate.usage.test.ts`

---

### Task 1: SigStore

**Files:**
- Create: `src/translate/sigstore.ts`
- Test: in `tests/translate.pipeline.test.ts`

**Interfaces:**
```ts
export class SigStore {
  constructor(ttlMs: number);
  put(hmacHex: string, rec: { subscription: SubscriptionName; encrypted: string }): void;
  get(hmacHex: string): { subscription: SubscriptionName; encrypted: string } | undefined;
}
export function mintHmac(subscription: SubscriptionName, encrypted: string, key: Buffer): string
export function loadHmacKey(dataDir: string, env?: NodeJS.ProcessEnv): Buffer | null
```

- [ ] **Step 1: Failing test**

```ts
it("pro hmac does not retrieve an enterprise blob", () => {
  const key = Buffer.alloc(32, 7);
  const store = new SigStore(60_000);
  const h = mintHmac("pro", "blob", key);
  store.put(h, { subscription: "pro", encrypted: "blob" });
  const hEnt = mintHmac("enterprise", "blob", key);
  expect(hEnt).not.toBe(h);
  expect(store.get(hEnt)).toBeUndefined();
});

it("loadHmacKey prefers SIGNATURE_KEY then persists signature.key 0600", () => {
  const dir = mkdtempSync(join(tmpdir(), "cdx-hmac-"));
  const a = loadHmacKey(dir, { SIGNATURE_KEY: Buffer.alloc(32, 1).toString("base64") });
  expect(a).toHaveLength(32);
  const b = loadHmacKey(dir, {});
  expect(b?.equals(a!)).toBe(true);
  expect(statSync(join(dir, "signature.key")).mode & 0o777).toBe(0o600);
});
```

- [ ] **Step 2: Implement HMAC-SHA256 hex of UTF-8 `{subscription}:{sha256hex(encrypted)}` (not JSON). TTL eviction on get. Lookup by HMAC only. `loadHmacKey`: if env `SIGNATURE_KEY` (base64 ≥32 bytes) is set, decode it **and write** `$DATA_DIR/signature.key` 0600 with those bytes so a later empty-env reload returns the same key. Else create/reuse `$DATA_DIR/signature.key` 0600. Unwritable → `null`. Do **not** skip the file write when env is set — the golden `loadHmacKey(dir, {})` after an env load must `equals` the env key. Env-only “wins; else file” mints a second key and fails that golden.

- [ ] **Step 3: PASS + commit** `feat: subscription-bound thinking sigstore`

---

### Task 2: Inbound strip + outbound Codex shape

**Files:**
- Create: `src/translate/pipeline.ts`, `tools.ts`
- Test: `tests/translate.pipeline.test.ts`

**Interfaces:**
```ts
export function anthropicToResponses(
  body: unknown,
  ctx: PipelineContext,
  opts: { sigStore: SigStore; hmacKey: Buffer | null },
): { responsesBody: Record<string, unknown>; prefixSha: string; ir: CanonicalRequest }

export function responsesSseToAnthropicEvents(frames: SseFrame[], ctx: PipelineContext, sigStore: SigStore, hmacKey: Buffer | null): CanonicalEvent[]
```

Import `SseFrame`, `CanonicalEvent`, `CanonicalRequest`, `PipelineContext`, `SubscriptionName` from `src/canonical/types.ts`. Do not redeclare them.

`export type ProviderUsage` is the index shared type — import it; do not fork.

Strip (drop): `context_management`, `diagnostics`, `diagnostic`, `mcp_servers`, `metadata`, `top_k`; nested `cache_control`; unknown top-level keys. `anthropic-beta` is a header — not in JSON.

`instructions` = concat system string/text blocks. `tool_choice`: Anthropic `any` → `required`.

Tool names: replace `[^a-zA-Z0-9_-]` with `_` + collision suffix; reverse map on the way back.

Field order of `responsesBody` keys: `model`, `stream`, `instructions`, `input`, `tools`, `tool_choice`, `reasoning`, `prompt_cache_key`, `parallel_tool_calls`, `store`, `include`. `model` at this layer is the inbound Anthropic model id (Phase 5 overwrites in place with `route.model` so the key does not move to the end). `stream` is always `true` (Phase 3 transport is SSE-only).

- [ ] **Step 1: Golden tests**

Shared setup (in the test file, not placeholders):

```ts
const hmacKey = Buffer.alloc(32, 3);
const sigStore = new SigStore(60_000);
const hmac = mintHmac("pro", "enc-blob", hmacKey);
sigStore.put(hmac, { subscription: "pro", encrypted: "enc-blob" });
const ctx: PipelineContext = { subscription: "pro", keyId: "k", dropContinuity: false, promptCacheKey: "pro:s1" };
const opts = { sigStore, hmacKey };
const bodyWithThinkingSignature = {
  model: "gpt-pro",
  messages: [
    { role: "user", content: "hi" },
    { role: "assistant", content: [{ type: "thinking", thinking: "sum", signature: hmac }] },
    { role: "user", content: "again" },
  ],
};
const completedFrames: SseFrame[] = JSON.parse(readFileSync("fixtures/codex/pro/responses-turn1.http.json", "utf8")).sse;
const incompleteMaxFrames: SseFrame[] = [
  ...completedFrames.slice(0, -1),
  { event: null, data: JSON.stringify({ type: "response.incomplete", response: { status: "incomplete", incomplete_details: { reason: "max_output_tokens" } } }) },
];
const toolCallFrames: SseFrame[] = [
  { event: null, data: JSON.stringify({ type: "response.output_item.added", item: { type: "function_call", call_id: "c1", name: "x", arguments: "" } }) },
  { event: null, data: JSON.stringify({ type: "response.function_call_arguments.delta", delta: "{\"a\":1}" }) },
  { event: null, data: JSON.stringify({ type: "response.completed", response: { status: "completed" } }) },
];
```

```ts
it("drops diagnostics without changing prefix sha", () => {
  const a = anthropicToResponses({ model: "gpt-pro", messages: [{ role: "user", content: "hi" }] }, ctx, opts);
  const b = anthropicToResponses({ model: "gpt-pro", diagnostics: { x: 1 }, messages: [{ role: "user", content: "hi" }] }, ctx, opts);
  expect(a.prefixSha).toBe(b.prefixSha);
});

it("metadata does not change prefix sha", () => {
  const a = anthropicToResponses({ model: "gpt-pro", messages: [{ role: "user", content: "hi" }] }, ctx, opts);
  const b = anthropicToResponses({ model: "gpt-pro", metadata: { user_id: "x" }, messages: [{ role: "user", content: "hi" }] }, ctx, opts);
  expect(a.prefixSha).toBe(b.prefixSha);
});

it("nested cache_control does not change prefix sha and is omitted outbound", () => {
  const a = anthropicToResponses({ model: "gpt-pro", messages: [{ role: "user", content: [{ type: "text", text: "hi" }] }] }, ctx, opts);
  const b = anthropicToResponses({ model: "gpt-pro", messages: [{ role: "user", content: [{ type: "text", text: "hi", cache_control: { type: "ephemeral" } }] }] }, ctx, opts);
  expect(a.prefixSha).toBe(b.prefixSha);
  expect(JSON.stringify(b.responsesBody)).not.toContain("cache_control");
});

it("Codex shape store false include encrypted parallel_tool_calls no previous_response_id", () => {
  const { responsesBody } = anthropicToResponses({ model: "gpt-pro", messages: [{ role: "user", content: "hi" }] }, ctx, opts);
  expect(responsesBody.store).toBe(false);
  expect(responsesBody.include).toEqual(expect.arrayContaining(["reasoning.encrypted_content"]));
  expect(responsesBody.parallel_tool_calls).toBe(true);
  expect(responsesBody).not.toHaveProperty("previous_response_id");
});

it("system string and text blocks concatenate into instructions", () => {
  const a = anthropicToResponses({ model: "gpt-pro", system: "be brief", messages: [{ role: "user", content: "hi" }] }, ctx, opts);
  expect(a.responsesBody.instructions).toBe("be brief");
  const b = anthropicToResponses({
    model: "gpt-pro",
    system: [{ type: "text", text: "a" }, { type: "text", text: "b" }],
    messages: [{ role: "user", content: "hi" }],
  }, ctx, opts);
  expect(String(b.responsesBody.instructions)).toContain("a");
  expect(String(b.responsesBody.instructions)).toContain("b");
});

it("outbound includes model and stream true in that key order", () => {
  const { responsesBody } = anthropicToResponses({ model: "gpt-pro", messages: [{ role: "user", content: "hi" }] }, ctx, opts);
  expect(Object.keys(responsesBody).slice(0, 2)).toEqual(["model", "stream"]);
  expect(responsesBody.model).toBe("gpt-pro");
  expect(responsesBody.stream).toBe(true);
});

it("tool_result becomes a function_call_output (or Phase 0 turn-2 item type) with call_id", () => {
  const { responsesBody } = anthropicToResponses({
    model: "gpt-pro",
    messages: [
      { role: "user", content: "hi" },
      { role: "assistant", content: [{ type: "tool_use", id: "c1", name: "x", input: { a: 1 } }] },
      { role: "user", content: [{ type: "tool_result", tool_use_id: "c1", content: "ok" }] },
    ],
  }, ctx, opts);
  const dump = JSON.stringify(responsesBody.input);
  expect(dump).toContain("c1");
  expect(dump).toContain("ok");
  expect(dump).toMatch(/function_call_output/);
});

it("effort change changes prefix sha", () => {
  const low = anthropicToResponses({ model: "gpt-pro", thinking: { type: "enabled", budget_tokens: 1 }, output_config: { effort: "low" }, messages: [{ role: "user", content: "hi" }] }, ctx, opts);
  const hi = anthropicToResponses({ model: "gpt-pro", output_config: { effort: "high" }, messages: [{ role: "user", content: "hi" }] }, ctx, opts);
  expect(low.prefixSha).not.toBe(hi.prefixSha);
});

it("HMAC hex is not in instructions or input", () => {
  const { responsesBody } = anthropicToResponses(bodyWithThinkingSignature, ctx, opts);
  const dump = JSON.stringify(responsesBody);
  expect(dump).not.toContain(hmac);
});

it("turn 2 attaches encrypted_content from SigStore and never previous_response_id", () => {
  const key = Buffer.alloc(32, 3);
  const store = new SigStore(60_000);
  const hmac = mintHmac("pro", "enc-blob", key);
  store.put(hmac, { subscription: "pro", encrypted: "enc-blob" });
  const ctx2: PipelineContext = { subscription: "pro", keyId: "k", dropContinuity: false, promptCacheKey: "pro:s1" };
  const { responsesBody } = anthropicToResponses({
    model: "gpt-pro",
    messages: [
      { role: "user", content: "hi" },
      { role: "assistant", content: [{ type: "thinking", thinking: "sum", signature: hmac }] },
      { role: "user", content: "again" },
    ],
  }, ctx2, { sigStore: store, hmacKey: key });
  const dump = JSON.stringify(responsesBody);
  expect(dump).toContain("enc-blob");
  expect(dump).not.toContain("previous_response_id");
});

it("dropContinuity on ctx omits encrypted_content even if signature present", () => {
  const { responsesBody } = anthropicToResponses(bodyWithThinkingSignature, { ...ctx, dropContinuity: true }, opts);
  expect(JSON.stringify(responsesBody)).not.toContain("encrypted_content");
});

it("pro thinking signature does not attach enc-blob on an enterprise ctx", () => {
  const { responsesBody } = anthropicToResponses(
    bodyWithThinkingSignature,
    { ...ctx, subscription: "enterprise", promptCacheKey: "enterprise:s1" },
    opts,
  );
  const dump = JSON.stringify(responsesBody);
  expect(dump).not.toContain("enc-blob");
  expect(dump).not.toContain("encrypted_content");
});

it("hmacKey null continues the turn without continuity", () => {
  const { responsesBody } = anthropicToResponses(bodyWithThinkingSignature, ctx, { sigStore, hmacKey: null });
  expect(JSON.stringify(responsesBody)).not.toContain("encrypted_content");
});

it("unknown effort is 400 not forwarded", () => {
  expect(() => anthropicToResponses({ output_config: { effort: "banana" }, messages: [] }, ctx, opts)).toThrow(/invalid_request/i);
});

it("disabled thinking omits reasoning", () => {
  const { responsesBody } = anthropicToResponses({ thinking: { type: "disabled" }, messages: [{ role: "user", content: "hi" }] }, ctx, opts);
  expect(responsesBody).not.toHaveProperty("reasoning");
});

it("image url is forwarded without download", () => {
  const { responsesBody } = anthropicToResponses({
    messages: [{ role: "user", content: [{ type: "image", source: { type: "url", url: "https://ex/a.png" } }] }],
  }, ctx, opts);
  expect(JSON.stringify(responsesBody)).toContain("https://ex/a.png");
});

it("image base64 is forwarded as data", () => {
  const { responsesBody } = anthropicToResponses({
    messages: [{ role: "user", content: [{ type: "image", source: { type: "base64", media_type: "image/png", data: "abc" } }] }],
  }, ctx, opts);
  expect(JSON.stringify(responsesBody)).toContain("abc");
});

it("drops document and redacted_thinking without throwing", () => {
  expect(() => anthropicToResponses({
    messages: [{ role: "user", content: [{ type: "document", title: "x" }, { type: "redacted_thinking" }] }],
  }, ctx, opts)).not.toThrow();
});

it("omits stop stop_sequences temperature top_p max_tokens on outbound", () => {
  const { responsesBody } = anthropicToResponses({ temperature: 0.2, top_p: 1, max_tokens: 9, stop: ["\n"], messages: [] }, ctx, opts);
  expect(responsesBody).not.toHaveProperty("temperature");
  expect(responsesBody).not.toHaveProperty("stop");
  expect(responsesBody).not.toHaveProperty("stop_sequences");
});

it("stop_reason max_tokens and end_turn are never omitted", () => {
  const max = responsesSseToAnthropicEvents(incompleteMaxFrames, ctx, sigStore, hmacKey);
  expect(max.some((e) => e.kind === "message_delta" && e.stopReason === "max_tokens")).toBe(true);
  const end = responsesSseToAnthropicEvents(completedFrames, ctx, sigStore, hmacKey);
  expect(end.some((e) => e.kind === "message_delta" && e.stopReason === "end_turn")).toBe(true);
});

it("tool_use stop_reason is tool_use and arguments arrive as input_json_delta", () => {
  const events = responsesSseToAnthropicEvents(toolCallFrames, ctx, sigStore, hmacKey);
  expect(events.some((e) => e.kind === "message_delta" && e.stopReason === "tool_use")).toBe(true);
});

it("SSE encrypted_content mints HMAC into SigStore and never into the client JSON", () => {
  const frames: SseFrame[] = [
    { event: null, data: JSON.stringify({ type: "response.output_item.added", item: { type: "reasoning", encrypted_content: "enc-blob", summary: [{ text: "sum" }] } }) },
    { event: null, data: JSON.stringify({ type: "response.completed", response: { status: "completed" } }) },
  ];
  const events = responsesSseToAnthropicEvents(frames, ctx, sigStore, hmacKey);
  const want = mintHmac("pro", "enc-blob", hmacKey);
  expect(JSON.stringify(events)).not.toContain("enc-blob");
  expect(events.some((e) => JSON.stringify(e).includes(want))).toBe(true);
  expect(sigStore.get(want)?.encrypted).toBe("enc-blob");
});
```

- [ ] **Step 2: Implement layers in listed order (spec §6.6). Effort table: `max`→`xhigh`; `enabled` without effort → `medium`; `adaptive` → `medium`; `disabled` omits `reasoning`; unknown → throw mapped as Anthropic 400. `parallel_tool_calls: true` unless catalog `use_responses_lite` or model id includes `lite`. Copy `store`/`include`/`summary` from GO-NO-GO (P0.2 LRU: SigStore cap if blob bytes exceed freeze). Honor `ctx.dropContinuity`; after `SigStore.get`, attach `encrypted_content` **only if** `rec.subscription === ctx.subscription` (or re-verify HMAC with the current sub). A leftover Pro `thinking.signature` on an Enterprise pin must omit the blob — overflow `dropContinuity` does not cover `/s/enterprise`. If `ctx.promptCacheKey` is non-empty, use it; else fill `{subscription}:{sessionId}` or `{subscription}:key:{sha256hex(keyId).slice(0,12)}`. Map Anthropic `tool_result` → Responses `function_call_output` (or the Phase 0 turn-2 frozen item `type`) with `call_id` = `tool_use_id`. Set `model` and `stream: true` as the first two keys.

- [ ] **Step 3: Cache key** as above. Subagent = this request's session header only. If `docs/PHASE0-GO-NO-GO.md` records **unprefixed** wire keys (P0.3 fallback), body `prompt_cache_key` equals the unprefixed Claude session UUID (same value as `session-id` / `thread-id`); update goldens. Overflow isolation is then bearer / `chatgpt-account-id`, not the key prefix.

- [ ] **Step 4: PASS + commit** `feat: anthropic to Codex-shaped responses pipeline`

---

### Task 3: Usage mapping, 1M scale, count_tokens

**Files:**
- Create: `src/translate/usage.ts`, `tokenizer.ts`
- Test: `tests/translate.usage.test.ts`

**Interfaces:**
```ts
export function mapUsage(u: ProviderUsage, scale: { eligible: boolean; maxInputTokens?: number }): CanonicalUsage
export function countTokens(ir: CanonicalRequest): number
```

- [ ] **Step 1: Tests**

```ts
it("splits cached and write disjointly", () => {
  const u = mapUsage({ input_tokens: 100, output_tokens: 10, cached_tokens: 40, cache_write_tokens: 15 }, { eligible: false });
  expect(u.cacheReadTokens).toBe(40);
  expect(u.cacheWriteTokens).toBe(15);
  expect(u.inputTokens).toBe(45);
});

it("scales each component when [1m] eligible", () => {
  const u = mapUsage({ input_tokens: 200_000, cached_tokens: 0, cache_write_tokens: 0, output_tokens: 0 }, { eligible: true, maxInputTokens: 272_000 });
  expect(u.inputTokens).toBe(Math.ceil(200_000 * 1_000_000 / 272_000));
});

it("count_tokens unscaled local path never returns 0", () => {
  expect(countTokens({ model: "gpt-pro", stream: false, system: "x", messages: [{ role: "user", parts: [{ kind: "text", text: "hello world" }] }], tools: [], toolChoice: "auto", parallelToolCalls: true })).toBeGreaterThan(0);
});
```

- [ ] **Step 2: Implement clamp ≥ 0. Missing write → 0. Unknown max → skip scale + log once.

- [ ] **Step 3: PASS + commit** `feat: disjoint cache usage and local count_tokens`

**Phase 4 done when:** golden pipeline tests green with **no network**.
