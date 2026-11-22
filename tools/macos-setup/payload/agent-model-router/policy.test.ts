import { test, expect } from 'claude-code/testing'
import { parsePolicy, classifySpawn, selectModel, assertAvailable } from './hooks/policy'
import { fixture, legacyFixture, marked, markdown, legacyMarkdown } from './test-policy'

const terra='gpt-claude-pro-6-1-terra-normal'
test('routine Sonnet and deep Opus select the configured GPT choices', () => {
  const p=parsePolicy(markdown)
  expect(selectModel(p,classifySpawn(p,{subagentType:'specialist',model:'sonnet'}) as 'routine')).toBe('gpt-claude-pro-6-1-sol-normal')
  expect(selectModel(p,classifySpawn(p,{subagentType:'specialist',model:'opus'}) as 'deep')).toBe('gpt-claude-pro-6-astra-normal')
})
test('laborious Haiku requests select the configured Terra choice', () => {
  const p=parsePolicy(markdown)
  expect(classifySpawn(p,{subagentType:'specialist',model:'haiku'})).toBe('laborious')
  expect(selectModel(p,'laborious')).toBe(terra)
})
test('reversing one category chooses Claude without changing the others', () => {
  const routine=parsePolicy(marked({...fixture,order:{...fixture.order,routine:['sonnet','sol']}}))
  expect(selectModel(routine,'routine')).toBe('claude-sonnet-5-5')
  expect(selectModel(routine,'deep')).toBe('gpt-claude-pro-6-astra-normal')
  expect(selectModel(routine,'laborious')).toBe(terra)
  const laborious=parsePolicy(marked({...fixture,order:{...fixture.order,laborious:['haiku','terra']}}))
  expect(selectModel(laborious,'laborious')).toBe('claude-haiku-5-5')
  expect(selectModel(laborious,'routine')).toBe('gpt-claude-pro-6-1-sol-normal')
  expect(selectModel(laborious,'deep')).toBe('gpt-claude-pro-6-astra-normal')
})
test('role names and explicit description tags preserve model-independent categories', () => {
  const p=parsePolicy(markdown)
  expect(classifySpawn(p,{subagentType:'agent-model-router:deep',model:'sonnet'})).toBe('deep')
  expect(classifySpawn(p,{subagentType:'agent-model-router:laborious',model:'sonnet'})).toBe('laborious')
  expect(classifySpawn(p,{subagentType:'special',description:'[route:deep] independent review',model:'sonnet'})).toBe('deep')
  expect(classifySpawn(p,{subagentType:'special',description:'[route:laborious] copy the fixtures',model:'sonnet'})).toBe('laborious')
  expect(classifySpawn(p,{subagentType:'Explore'})).toBe('routine')
  expect(classifySpawn(p,{subagentType:'Plan'})).toBe('deep')
})
test('classification never infers a role from arbitrary task prose', () => {
  expect(()=>classifySpawn(parsePolicy(markdown),{subagentType:'unknown',description:'this is an implementation task'})).toThrow()
  expect(()=>classifySpawn(parsePolicy(markdown),{subagentType:'unknown',description:'please copy and duplicate these files'})).toThrow()
})
test('forks, resumes and explicit models outside the three families remain exempt', () => {
  const p=parsePolicy(markdown)
  expect(classifySpawn(p,{subagentType:'fork',fork:true,model:'sonnet'})).toBe('exempt')
  expect(classifySpawn(p,{subagentType:'general-purpose',resume:{agentId:'a'},model:'sonnet'})).toBe('exempt')
  expect(classifySpawn(p,{subagentType:'Explore',model:'claude-fable-5-2'})).toBe('exempt')
})
test('versioned and extended known model spellings resolve to the right category', () => {
  const p=parsePolicy(markdown)
  expect(classifySpawn(p,{subagentType:'special',model:'claude-sonnet-5-5'})).toBe('routine')
  expect(classifySpawn(p,{subagentType:'special',model:'gpt-claude-pro-6-astra-normal-extended[1m]'})).toBe('deep')
  expect(classifySpawn(p,{subagentType:'special',model:'claude-haiku-5-5'})).toBe('laborious')
  expect(classifySpawn(p,{subagentType:'special',model:'claude-haiku-4-5'})).toBe('laborious')
  expect(classifySpawn(p,{subagentType:'special',model:'haiku[1m]'})).toBe('laborious')
  expect(classifySpawn(p,{subagentType:'special',model:terra+'-extended[1m]'})).toBe('laborious')
})
test('a one-use configured label selects the intended exception', () => {
  const p=parsePolicy(markdown)
  expect(selectModel(p,'routine','opus')).toBe('claude-opus-5-5')
  expect(selectModel(p,'deep','terra')).toBe(terra)
  expect(selectModel(p,'laborious','sonnet')).toBe('claude-sonnet-5-5')
})
test('missing, duplicate or malformed policy blocks are refused', () => {
  for(const t of ['',markdown+markdown,marked({}),marked({...fixture,version:2}),markdown.replace('```json','```js')]) {
    expect(()=>parsePolicy(t)).toThrow()
  }
})
test('unknown labels, extra keys, duplicate candidates and unsafe model values are refused', () => {
  const order=(role:string,pair:string[])=>({...fixture.order,[role]:pair})
  for(const p of [
    {...fixture,order:order('routine',['bad','sonnet'])},
    {...fixture,order:order('routine',['sol','sol'])},
    {...fixture,order:order('routine',['sol'])},
    {...fixture,order:order('laborious',['haiku','haiku'])},
    {...fixture,order:order('laborious',['sol','haiku'])},
    {...fixture,order:{...fixture.order,surprise:['sol','sonnet']}},
    {...fixture,surprise:true},
    {...fixture,models:{...fixture.models,sol:'hello\nworld'}},
    {...fixture,models:{...fixture.models,terra:fixture.models.haiku}},
    {...fixture,agentRoles:{Explore:'anything'}}
  ]) expect(()=>parsePolicy(marked(p))).toThrow()
})
test('laborious needs its order and both of its models together or not at all', () => {
  const {laborious:_,...routineAndDeep}=fixture.order
  expect(()=>parsePolicy(marked({...fixture,order:routineAndDeep}))).toThrow()
  expect(()=>parsePolicy(marked({...fixture,models:legacyFixture.models}))).toThrow()
  const {haiku:__,...withoutHaiku}=fixture.models
  expect(()=>parsePolicy(marked({...fixture,models:withoutHaiku}))).toThrow()
})
test('a policy without laborious keeps the earlier behavior and leaves Haiku alone', () => {
  const p=parsePolicy(legacyMarkdown)
  expect(selectModel(p,'routine')).toBe('gpt-claude-pro-6-1-sol-normal')
  expect(selectModel(p,'deep')).toBe('gpt-claude-pro-6-astra-normal')
  expect(classifySpawn(p,{subagentType:'Explore',model:'haiku'})).toBe('exempt')
  expect(()=>classifySpawn(p,{subagentType:'special',description:'[route:laborious] copy files'})).toThrow()
  expect(()=>selectModel(p,'routine','terra')).toThrow()
})
test('agent role mappings may name laborious only when the policy defines it', () => {
  const p=parsePolicy(marked({...fixture,agentRoles:{Explore:'laborious'}}))
  expect(classifySpawn(p,{subagentType:'Explore'})).toBe('laborious')
  expect(()=>parsePolicy(marked({...legacyFixture,agentRoles:{Explore:'laborious'}}))).toThrow()
})
test('saved exceptions must name models and roles the policy defines', () => {
  const full=parsePolicy(markdown),legacy=parsePolicy(legacyMarkdown)
  expect(()=>assertAvailable(full,{version:1,next:'terra',fallback:['laborious']})).not.toThrow()
  expect(()=>assertAvailable(legacy,{version:1,next:null,fallback:[]})).not.toThrow()
  expect(()=>assertAvailable(legacy,{version:1,next:'terra',fallback:[]})).toThrow()
  expect(()=>assertAvailable(legacy,{version:1,next:null,fallback:['laborious']})).toThrow()
})
