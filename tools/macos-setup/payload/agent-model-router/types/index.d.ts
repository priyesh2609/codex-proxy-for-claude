export type Role = 'routine' | 'deep' | 'laborious'
export type Label = 'sol' | 'sonnet' | 'astra' | 'opus' | 'haiku' | 'terra'
export type RoutingState = { version: 1; next: Label | null; fallback: Role[] }
declare module 'claude-code' {
  interface PluginState {
    'agent-model-router': { routing: RoutingState }
  }
}
