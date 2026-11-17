import { test, expect } from 'claude-code/testing'
import { parsePolicy, classifySpawn, selectModel } from './hooks/policy'
import { fixture, marked, markdown } from './test-policy'

test('routine Sonnet and deep Opus select the configured GPT choices', () => {
  const p=parsePolicy(markdown)
  expect(selectModel(p,classifySpawn(p,{subagentType:'specialist',model:'sonnet'}) as 'routine')).toBe('gpt-claude-pro-6-1-sol-normal')
  expect(selectModel(p,classifySpawn(p,{subagentType:'specialist',model:'opus'}) as 'deep')).toBe('gpt-claude-pro-6-astra-normal')
})
test('reversing a category chooses Claude without changing the other category', () => {
  const p=parsePolicy(marked({...fixture,order:{routine:['sonnet','sol'],deep:['astra','opus']}}))
  expect(selectModel(p,'routine')).toBe('claude-sonnet-5-5')
  expect(selectModel(p,'deep')).toBe('gpt-claude-pro-6-astra-normal')
})
test('role names and explicit description tags preserve model-independent categories', () => {
  const p=parsePolicy(markdown)
  expect(classifySpawn(p,{subagentType:'agent-model-router:deep',model:'sonnet'})).toBe('deep')
  expect(classifySpawn(p,{subagentType:'special',description:'[route:deep] independent review',model:'sonnet'})).toBe('deep')
  expect(classifySpawn(p,{subagentType:'Explore'})).toBe('routine')
  expect(classifySpawn(p,{subagentType:'Plan'})).toBe('deep')
})
test('classification never infers a role from arbitrary task prose', () => {
  expect(()=>classifySpawn(parsePolicy(markdown),{subagentType:'unknown',description:'this is an implementation task'})).toThrow()
})
test('forks, resumes and explicit models outside the two families remain exempt', () => {
  const p=parsePolicy(markdown)
  expect(classifySpawn(p,{subagentType:'fork',fork:true,model:'sonnet'})).toBe('exempt')
  expect(classifySpawn(p,{subagentType:'general-purpose',resume:{agentId:'a'},model:'sonnet'})).toBe('exempt')
  expect(classifySpawn(p,{subagentType:'Explore',model:'haiku'})).toBe('exempt')
})
test('versioned and extended known model spellings resolve to the right category', () => {
  const p=parsePolicy(markdown)
  expect(classifySpawn(p,{subagentType:'special',model:'claude-sonnet-5-5'})).toBe('routine')
  expect(classifySpawn(p,{subagentType:'special',model:'gpt-claude-pro-6-astra-normal-extended[1m]'})).toBe('deep')
})
test('a one-use configured label selects the intended native exception', () => {
  expect(selectModel(parsePolicy(markdown),'routine','opus')).toBe('claude-opus-5-5')
})
test('missing, duplicate or malformed policy blocks are refused', () => {
  for(const t of ['',markdown+markdown,marked({}),marked({...fixture,version:2}),markdown.replace('```json','```js')]) {
    expect(()=>parsePolicy(t)).toThrow()
  }
})
test('unknown labels, extra keys, duplicate candidates and unsafe model values are refused', () => {
  for(const p of [
    {...fixture,order:{routine:['bad','sonnet'],deep:['astra','opus']}},
    {...fixture,order:{routine:['sol','sol'],deep:['astra','opus']}},
    {...fixture,order:{routine:['sol'],deep:['astra','opus']}},
    {...fixture,surprise:true},
    {...fixture,models:{...fixture.models,sol:'hello\nworld'}},
    {...fixture,agentRoles:{Explore:'anything'}}
  ]) expect(()=>parsePolicy(marked(p))).toThrow()
})
