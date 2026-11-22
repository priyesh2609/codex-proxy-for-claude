import type { Label, Role, RoutingState } from '../types'

// `routine` and `deep` are always present. `laborious` (Haiku/Terra) is optional
// as one unit, so a plugin that knows it still accepts the earlier two-role
// policy: upgrade the plugin first, then add the laborious entries.
export type Policy = { version:1; order:Record<'routine'|'deep',[Label,Label]> & Partial<Record<'laborious',[Label,Label]>>; models:Partial<Record<Label,string>>; agentRoles:Record<string,Role> }
export type SpawnLike = { subagentType:string; model?:string; description?:string; fork?:boolean; resume?:unknown }
const candidates:Record<Role,[Label,Label]>={routine:['sol','sonnet'],deep:['astra','opus'],laborious:['terra','haiku']}
const coreRoles:Role[]=['routine','deep'], allRoles:Role[]=['routine','deep','laborious']
const allLabels:Label[]=allRoles.flatMap(role=>candidates[role])
const start='<!-- agent-model-routing:v1 -->', end='<!-- /agent-model-routing -->'
function object(v:unknown):Record<string,unknown> {
  if(!v || typeof v!=='object' || Array.isArray(v)) throw new Error('Routing policy needs an object')
  return v as Record<string,unknown>
}
function keys(v:Record<string,unknown>,expected:string[]) {
  if(Object.keys(v).sort().join(',')!==[...expected].sort().join(',')) throw new Error('Routing policy keys are missing or unknown')
}
export function activeRoles(p:Policy):Role[] {
  return allRoles.filter(role=>p.order[role]!==undefined)
}
export function parsePolicy(text:string):Policy {
  if(text.length>131072 || text.split(start).length!==2 || text.split(end).length!==2) throw new Error('Routing policy needs exactly one bounded marked block in global CLAUDE.md')
  const a=text.indexOf(start),b=text.indexOf(end)
  const match=text.slice(a+start.length,b).trim().match(/^```json\s*\n([\s\S]*)\n```$/)
  if(b<a || !match || match[1]!.length>16384) throw new Error('Routing policy block must contain bounded fenced JSON')
  let raw:unknown
  try { raw=JSON.parse(match[1]!) } catch { throw new Error('Routing policy JSON is invalid') }
  const p=object(raw); keys(p,['version','order','models','agentRoles'])
  if(p.version!==1) throw new Error('Unsupported routing policy version')
  const order=object(p.order),models=object(p.models),agentRoles=object(p.agentRoles)
  const roles=Object.hasOwn(order,'laborious')?allRoles:coreRoles
  const labels=roles.flatMap(role=>candidates[role])
  keys(order,roles); keys(models,labels)
  for(const role of roles) {
    const pair=order[role]
    if(!Array.isArray(pair) || pair.length!==2 || [...pair].sort().join(',')!==[...candidates[role]].sort().join(',')) throw new Error('Each routing order must contain both category candidates once')
  }
  for(const label of labels) {
    if(typeof models[label]!=='string' || !/^[A-Za-z0-9][A-Za-z0-9._:[\]-]{0,159}$/.test(models[label] as string)) throw new Error('Invalid model ID in routing policy')
  }
  if(new Set(Object.values(models)).size!==labels.length) throw new Error('Routing policy model IDs must be distinct')
  if(Object.keys(agentRoles).length>128) throw new Error('Too many role mappings')
  for(const [name,role] of Object.entries(agentRoles)) {
    if(!/^[A-Za-z0-9_][A-Za-z0-9_:.-]{0,127}$/.test(name) || !roles.includes(role as Role)) throw new Error('Invalid agent-role mapping')
  }
  return p as unknown as Policy
}
function modelRole(p:Policy,model:string):Role|undefined {
  for(const role of activeRoles(p)) for(const label of p.order[role]!) {
    const id=p.models[label]
    if(model===label || model===id || model===id+'-extended[1m]' || model===id+'-extended') return role
  }
  if(/^sonnet(?:\[1m\])?$/.test(model) || /^claude-sonnet-\d/.test(model)) return 'routine'
  if(/^opus(?:\[1m\])?$/.test(model) || /^claude-opus-\d/.test(model)) return 'deep'
  if(p.order.laborious && (/^haiku(?:\[1m\])?$/.test(model) || /^claude-haiku-\d/.test(model))) return 'laborious'
  return undefined
}
export function classifySpawn(policy:Policy,input:SpawnLike):Role|'exempt' {
  if(input.fork || input.subagentType==='fork' || input.resume) return 'exempt'
  for(const role of activeRoles(policy)) if(input.subagentType==='agent-model-router:'+role) return role
  const tag=input.description?.match(/^\[route:(routine|deep|laborious)\](?:\s|$)/)
  if(tag) {
    const role=tag[1] as Role
    if(!policy.order[role]) throw new Error('This routing policy has no '+role+' role; add it to the marked policy or use another tag')
    return role
  }
  if(input.model && input.model!=='inherit') return modelRole(policy,input.model)??'exempt'
  if(Object.hasOwn(policy.agentRoles,input.subagentType)) return policy.agentRoles[input.subagentType]!
  throw new Error('Unclassified subagent: prefix its description with [route:routine], [route:deep] or [route:laborious]; no model fallback was launched')
}
export function selectModel(policy:Policy,role:Role,override?:Label):string {
  const label=override??policy.order[role]?.[0]
  if(!label || !allLabels.includes(label)) throw new Error('Unknown model override label')
  const id=policy.models[label]
  if(!id) throw new Error('This routing policy defines no model for '+label)
  return id
}
// A saved exception must name only what the current policy defines. Otherwise
// `next terra` against a two-role policy would fail every later launch.
export function assertAvailable(policy:Policy,state:RoutingState) {
  if(state.next && !policy.models[state.next]) throw new Error('This routing policy defines no model for '+state.next)
  for(const role of state.fallback) if(!policy.order[role]) throw new Error('This routing policy has no '+role+' role')
}
