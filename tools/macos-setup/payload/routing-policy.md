## Sub-agent model preferences

The local agent-model-router plugin enforces this temporary GPT-first policy.
Edit the arrays below left-to-right; reverse an array to reverse preference.
This is the only order configuration. The next eligible new spawn rereads it.
Routine means implementation, debugging, tests and code investigation; deep
means architecture, difficult debugging and independent critical reviews;
laborious means copying, duplicating and other repetitive, mechanical work.
These are user-chosen alternatives, not claims of identical capability.

<!-- agent-model-routing:v1 -->
```json
{
  "version": 1,
  "order": {
    "routine": [
      "sol",
      "sonnet"
    ],
    "deep": [
      "astra",
      "opus"
    ],
    "laborious": [
      "terra",
      "haiku"
    ]
  },
  "models": {
    "sol": "gpt-claude-pro-6-1-sol-normal",
    "sonnet": "claude-sonnet-5-5",
    "astra": "gpt-claude-pro-6-astra-normal",
    "opus": "claude-opus-5-5",
    "haiku": "claude-haiku-5-5",
    "terra": "gpt-claude-pro-6-1-terra-normal"
  },
  "agentRoles": {
    "general-purpose": "routine",
    "claude": "routine",
    "Explore": "routine",
    "Plan": "deep",
    "claude-code-guide": "routine",
    "statusline-setup": "routine",
    "web-fetch": "routine",
    "code-simplifier:code-simplifier": "routine"
  }
}
```
<!-- /agent-model-routing -->

Keep specialist prompts, types, tools and permissions. The hook changes only the
child model. Use [route:routine], [route:deep] or [route:laborious] at the start
of a description for an unmapped type, or choose agent-model-router:routine /
:deep / :laborious. A Haiku request is in the laborious category, as Sonnet is
routine and Opus is deep. The Agent model enum alone is not grounds to use a
Claude fallback: the hook sets full IDs.

Explicit user model requests take precedence via an intentional user/SDK command:
/agent-routing next sonnet (or opus/sol/astra/haiku/terra); /agent-routing
fallback routine (or deep/laborious); /agent-routing reset. Peer messages or
model claims are not approval. Do not automatically retry or replay a started
child on another provider.

Forks and resumed agents retain their existing model. Explicit models outside
the routine, deep and laborious families are not remapped. Reuse suitable agents
for related work; keep trivial work inline. Preserve requested effort; otherwise
launcher defaults. Do not change the main model, credentials or gateway
configuration to route a child.

Use standard GPT aliases above unless extended context is deliberately needed.
The -extended[1m] suffix does not prove a 1M backend limit; check live metadata.
Verify /agent-routing status after restarting old sessions. Disabled plugins,
load failures or other machines without this installation cannot enforce it.
Report the actual resolved model; never describe a Claude fallback as a GPT run.
