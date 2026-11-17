export type Role = 'routine' | 'deep'
export type Label = 'sol' | 'sonnet' | 'astra' | 'opus'
export type RoutingState = { version: 1; next: Label | null; fallback: Role[] }
declare module 'claude-code' {
  interface PluginState {
    'agent-model-router': { routing: RoutingState }
  }
}
