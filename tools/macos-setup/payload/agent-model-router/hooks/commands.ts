import type { Label, Role, RoutingState } from '../types'
export function readState(v:unknown):RoutingState {
  if(v===undefined) return {version:1,next:null,fallback:[]}
  const s=v as RoutingState
  if(!s || s.version!==1 || ![null,'sol','sonnet','astra','opus'].includes(s.next) || !Array.isArray(s.fallback) || s.fallback.some(x=>!['routine','deep'].includes(x)) || new Set(s.fallback).size!==s.fallback.length) throw new Error('Invalid saved routing state')
  return s
}
export function changeState(args:string,origin:string,state:RoutingState):RoutingState {
  if(!['composer','bridge','sdk'].includes(origin)) throw new Error('Only a user or SDK-host command can authorize a routing exception')
  const words=args.trim().split(/\s+/)
  if(words.length===1 && words[0]==='reset') return {version:1,next:null,fallback:[]}
  if(words.length===2 && words[0]==='next' && ['sol','sonnet','astra','opus'].includes(words[1]!)) return {...state,next:words[1] as Label}
  if(words.length===2 && words[0]==='fallback' && ['routine','deep'].includes(words[1]!)) return {...state,fallback:[...new Set([...state.fallback,words[1] as Role])]}
  throw new Error('Usage: /agent-routing status | next sol|sonnet|astra|opus | fallback routine|deep | reset')
}
