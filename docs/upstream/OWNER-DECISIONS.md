# Owner-decision addendum

This addendum records the approved 2026-09-17 overrides to the verbatim
TypeScript-oriented design and Phase 0–7 documents frozen beside it. Owner
decisions take precedence; behavior not changed here remains binding.

The adjacent `SHA256SUMS` records the SHA-256 source hashes. Every listed
file was copied verbatim from
`/Users/ppatel/personal/copilot-sdk-proxy/docs/superpowers` on 2026-09-17.

## Runtime and repository

- Implement in Go 1.25.14 using module/repository identity
  `codex-proxy-for-claude` and binary identity `codex-proxy`.
- Prefer the standard-library HTTP server and `database/sql` with
  `modernc.org/sqlite`.
- Default to loopback `127.0.0.1:10001`.
- Keep the exact operational routes `/health`, `/ready`, and
  `/providers/auth`; do not substitute `healthz` or `readyz` aliases.
- Keep configuration behavior complete and strict. Unknown or discarded keys
  are errors rather than silently ignored fields.
- Replace TypeScript classes and runtime machinery with idiomatic Go
  interfaces and tests without changing externally observable behavior.

## Credentials and transport

- Replace per-subscription `CODEX_HOME` copies and SDK login/logout with an
  import-only custom credential store.
- Store imported ChatGPT credentials as AES-256-GCM encrypted SQLite rows.
  Store the independent 32-byte encryption key at
  `$DATA_DIR/credentials.key` with mode 0600.
- Existing encrypted rows with a missing or wrong key fail closed.
- Treat source auth files as read-only inputs: never copy, modify, delete,
  log, or commit them.
- Implement OAuth refresh directly in Go. The inference hot path uses direct
  HTTPS/SSE and never invokes `codex exec`, starts a Codex thread, or falls
  back to an API key.

## Topology and scope

- Subscription names remain exactly `pro` and `enterprise`; upstream account
  metadata for Enterprise may report plan `business`.
- `/ready` returns 503 until at least one subscription status is `ok`.
- Do not ship Docker, deployment infrastructure, the OpenAI surface, weighted
  SWRR, key-pin enforcement, a quota portal, debug body capture, live tail, or
  proxy-triggered OAuth login in v1.
- Phase 0 live capture and all secret-bearing acceptance stay with the primary
  controller. Task 1 performs no live network or auth-file access. The
  illustrative `gpt-5.5` config targets remain placeholders until Task 2
  freezes the Pro and Enterprise model IDs.

## Multi-provider gateway execution freeze

The multi-provider gateway design is frozen at SHA-256
`15baad81ec7e2d4b646797dea81316449072e5da1a90e6ac128de2a5263a8e1e`.
Its status header is historical and non-normative; this owner decision and the
frozen execution plan control implementation. The owner directed amendment
S109 (migration-12 NULL-safe checks) on 2026-09-27; it superseded the prior
design digest `ebe50b21bda5d5ac50ddf08f577108085acc33758b6636d0c0cc039f21920f86`
after a whole-document R1–R14 pass recorded in the review record. Amendment
S111 (historical hello-preflight endpoints) superseded
`4e722c8b6af5e202bfd41f35e1ee1522b0e8c3731680fdea7c896ffa720dd79d` the same way,
and amendment S112 (provider-normalized cache-hit ratio) superseded `e74b68529dbdd029881993b81c81184be79486a6feae7e42f170a1523b9dd314`,
and amendment S113 (Codex streaming summary bounds) superseded
`68a019565ec61e2c609b6a3db592105a8e1e2a781cb956c26972f08b424dde87`,
and amendment S114 (background calls, summary identity, TTL sweep) superseded
`825942712dba9fad73c7606b51487ca78561e8472d004f74c6489c7eea3a3962`,
and amendment S115 (agent-keyed sessions, settings restore) superseded
`e204dd4104ec7f7a5698997f847c7d006ca5780147dba80c11a15ff0c7f658f2`,
and amendment S116 (no Claude Code version pin) superseded
`0bdd06cf924ac587e4c868101d99e844b95ad251334e61dd4b30195782f3977c`,
and amendment S118 (native inference identity encoding for metering) superseded
`369455948996674254bb3d50f496f5579e1a6877fd03b88338543af88fb2e4c7`,
and amendment S119 (Claude Code system entries and truthful summary failures) superseded
`50f77bef3ec0b6638c9993979458ad9e6446d02e67897b0296df248b9d9c7e36`,
and amendment S120 (model detail resolves callable hidden aliases) superseded
`3f8dff9dfa24042cbd995e44e8e70ecdc5668ec889ac7ca89afeae2e1cd2c503`,
and amendment S121 (summary system entries keep only text; media placeholders) superseded
`302fda2c45ca5d07c7933c90eced464f002c97b72da8c91344730c62a8443ac9`,
and amendment S122 (structured-output Anthropic summaries; request turn names the user task) superseded
`aed27eaafa38aa6d605c87a6c7a957b5a122c41755083693935e1afb97349c31`,
and amendment S123 (separate count capacity; session ID case like v1) superseded
`ec95ac0d39919319f9dda5ca94f85f23af3ac8287a624183afc6e231d6e7efcd`.

- No Enterprise live inference is authorized.
- Pro auth is read-only.
- Isolated ports are required; port 10001 is forbidden for this work.
- No global settings mutation is authorized.
- The reviewed execution plan is frozen at SHA-256
  `4f8ed0d1e5cd6c35eadbd664487529be428f222aa522881c508291181e010da4` and
  its review record is frozen at SHA-256
  `d8b12947a156f1c521ac987a11fc216f4d038ef88e2ebfc63ea235ab5f13f2fb`.
