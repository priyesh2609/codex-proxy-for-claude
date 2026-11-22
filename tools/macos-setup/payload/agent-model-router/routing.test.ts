import { test, expect, mock } from 'claude-code/testing'
import { markdown, legacyMarkdown } from './test-policy'
const enabled={options:{enabled:true,policyPath:'/test/CLAUDE.md'}}
async function seed($:any,on:any,state:any) {
  on('command.register',()=>({value:{command:'agent-routing'}}))
  on('agent.register',(_:unknown,e:any)=>({value:{agent:'agent-model-router:'+e.name}}))
  on('session.start',(_:unknown,e:any)=>({cwd:e.cwd}))
  await $.session.start({cwd:'/work',surface:null,isInteractive:false})
  const args=state.next?'next '+state.next:'fallback '+state.fallback[0]
  await $.command.run({command:'agent-routing',args,origin:{kind:'composer'},presentation:{isFullscreen:false,columns:80}})
}
function host(on:any,text=markdown,env:Record<string,string>={},lines:string[]=[]) {
  mock.env(on,env)
  on('fs.read',()=>({value:text}))
  on('ui.log',(_:unknown,e:any)=>{lines.push(e.text);return {value:undefined}})
}
test('spawn rewrite preserves specialist prompt and type while selecting Sol',enabled,async($,on)=>{
  host(on)
  let seen:any
  on('agent.spawn',(_,e)=>{seen=e; return {model:e.model!,agentId:'child'}})
  const out=await $.agent.spawn({prompt:'Trace webhook queries; do not modify files.',subagentType:'security-specialist',model:'sonnet',cwd:'/work',name:'trace'})
  expect(out.model).toBe('gpt-claude-pro-6-1-sol-normal')
  expect(seen.prompt).toBe('Trace webhook queries; do not modify files.')
  expect(seen.subagentType).toBe('security-specialist')
  expect(seen.cwd).toBe('/work')
  expect(seen.name).toBe('trace')
})
test('Opus requests select Astra before core creates the child',enabled,async($,on)=>{
  host(on)
  on('agent.spawn',(_,e)=>({model:e.model!,agentId:'child'}))
  expect((await $.agent.spawn({prompt:'review',subagentType:'custom-reviewer',model:'opus'})).model).toBe('gpt-claude-pro-6-astra-normal')
})
test('a missing policy refuses the launch instead of passing the native request through',enabled,async($,on)=>{
  host(on,'no routing block')
  let count=0
  on('agent.spawn',()=>{count++;return {model:'sonnet',agentId:'unexpected'}})
  const out=await $.agent.spawn({prompt:'routine',model:'sonnet'})
  expect(out.deny).toBeDefined(); expect(count).toBe(0)
})
test('unclassified specialists receive an actionable role-tag refusal',enabled,async($,on)=>{
  host(on)
  let count=0
  on('agent.spawn',()=>{count++;return {model:'opus',agentId:'unexpected'}})
  const out=await $.agent.spawn({prompt:'task',subagentType:'new-specialist'})
  expect(out.deny).toContain('[route:routine]'); expect(count).toBe(0)
})
test('forced subagent environment refuses routing before starting work',enabled,async($,on)=>{
  host(on,markdown,{CLAUDE_CODE_SUBAGENT_MODEL_FORCE:'1'})
  let count=0
  on('agent.spawn',()=>{count++;return {model:'sonnet',agentId:'unexpected'}})
  expect((await $.agent.spawn({prompt:'routine',model:'sonnet'})).deny).toContain('FORCE')
  expect(count).toBe(0)
})
test('Haiku requests select Terra as the laborious category',enabled,async($,on)=>{
  host(on)
  on('agent.spawn',(_,e)=>({model:e.model!,agentId:'child'}))
  expect((await $.agent.spawn({prompt:'copy the fixture files',subagentType:'specialist',model:'haiku'})).model).toBe('gpt-claude-pro-6-1-terra-normal')
})
test('a description tag selects the laborious model for an unmapped specialist',enabled,async($,on)=>{
  host(on)
  let seen:any
  on('agent.spawn',(_,e)=>{seen=e;return {model:e.model!,agentId:'child'}})
  const out=await $.agent.spawn({prompt:'duplicate each template',subagentType:'new-specialist',description:'[route:laborious] duplicate templates'})
  expect(out.model).toBe('gpt-claude-pro-6-1-terra-normal')
  expect(seen.subagentType).toBe('new-specialist')
  expect(seen.prompt).toBe('duplicate each template')
})
test('a model outside the three families is preserved',enabled,async($,on)=>{
  host(on)
  on('agent.spawn',(_,e)=>({model:e.model!,agentId:'child'}))
  expect((await $.agent.spawn({prompt:'other',model:'claude-fable-5-2'})).model).toBe('claude-fable-5-2')
})
test('a policy without laborious registers two roles and leaves Haiku alone',enabled,async($,on)=>{
  host(on,legacyMarkdown)
  const definitions:any[]=[]
  on('command.register',()=>({value:{command:'agent-routing'}}))
  on('agent.register',(_,e)=>{definitions.push(e);return {value:{agent:'agent-model-router:'+e.name}}})
  on('session.start',(_,e)=>({cwd:e.cwd}))
  on('agent.spawn',(_,e)=>({model:e.model!,agentId:'child'}))
  await $.session.start({cwd:'/work',surface:null,isInteractive:false})
  expect(definitions.map(d=>d.name)).toEqual(['routine','deep'])
  expect((await $.agent.spawn({prompt:'tiny',model:'haiku'})).model).toBe('haiku')
  expect((await $.agent.spawn({prompt:'routine',model:'sonnet'})).model).toBe('gpt-claude-pro-6-1-sol-normal')
})
test('status lists the laborious order',enabled,async($,on)=>{
  host(on)
  on('command.register',()=>({value:{command:'agent-routing'}}))
  const out=await $.command.run({command:'agent-routing',args:'status',origin:{kind:'composer'},presentation:{isFullscreen:false,columns:80}})
  expect(JSON.stringify(out)).toContain('laborious: terra → haiku')
})
test('an exception naming a model the policy lacks is refused without blocking launches',enabled,async($,on)=>{
  host(on,legacyMarkdown)
  on('command.register',()=>({value:{command:'agent-routing'}}))
  on('agent.spawn',(_,e)=>({model:e.model!,agentId:'child'}))
  const out=await $.command.run({command:'agent-routing',args:'next terra',origin:{kind:'composer'},presentation:{isFullscreen:false,columns:80}})
  expect(JSON.stringify(out)).toContain('refused')
  expect((await $.agent.spawn({prompt:'routine',model:'sonnet'})).model).toBe('gpt-claude-pro-6-1-sol-normal')
})
test('disabled development plugin has no routing effect',async($,on)=>{
  on('agent.spawn',(_,e)=>({model:e.model!,agentId:'child'}))
  expect((await $.agent.spawn({prompt:'routine',model:'sonnet'})).model).toBe('sonnet')
})
test('resolved model mismatch is surfaced without launching a second child',enabled,async($,on)=>{
  const lines:string[]=[];let calls=0
  host(on,markdown,{},lines)
  on('agent.spawn',()=>{calls++;return {model:'claude-sonnet-5-5',agentId:'child'}})
  const out=await $.agent.spawn({prompt:'routine',model:'sonnet'})
  expect(out.model).toBe('claude-sonnet-5-5');expect(calls).toBe(1)
  expect(lines.some(line=>line.includes('MISMATCH'))).toBe(true)
})
test('session startup registers all three role agents with explicit policy models',enabled,async($,on)=>{
  host(on)
  const definitions:any[]=[]
  on('command.register',()=>({value:{command:'agent-routing'}}))
  on('agent.register',(_,e)=>{definitions.push(e);return {value:{agent:'agent-model-router:'+e.name}}})
  on('session.start',(_,e)=>({cwd:e.cwd}))
  await $.session.start({cwd:'/work',surface:null,isInteractive:false})
  expect(definitions.map(d=>[d.name,d.model])).toEqual([['routine','gpt-claude-pro-6-1-sol-normal'],['deep','gpt-claude-pro-6-astra-normal'],['laborious','gpt-claude-pro-6-1-terra-normal']])
  expect(definitions.every(d=>d.permissionMode===undefined && d.effort===undefined)).toBe(true)
})
test('one-use native override is consumed before starting the first eligible child',enabled,async($,on)=>{
  host(on)
  on('agent.spawn',(_,e)=>({model:e.model!,agentId:'child'}))
  await seed($,on,{version:1,next:'sonnet',fallback:[]})
  expect((await $.agent.spawn({prompt:'one',model:'sonnet'})).model).toBe('claude-sonnet-5-5')
  expect((await $.agent.spawn({prompt:'two',model:'sonnet'})).model).toBe('gpt-claude-pro-6-1-sol-normal')
})
test('concurrent starts cannot both use one native override',enabled,async($,on)=>{
  host(on)
  on('agent.spawn',(_,e)=>({model:e.model!,agentId:'child'}))
  await seed($,on,{version:1,next:'sonnet',fallback:[]})
  const results=await Promise.all([$.agent.spawn({prompt:'one',model:'sonnet'}),$.agent.spawn({prompt:'two',model:'sonnet'})])
  expect(results.filter(r=>r.model==='claude-sonnet-5-5').length).toBe(1)
  expect(results.every(r=>r.deny!==undefined || ['claude-sonnet-5-5','gpt-claude-pro-6-1-sol-normal'].includes(r.model!))).toBe(true)
})
test('a session fallback changes only the chosen category',enabled,async($,on)=>{
  host(on)
  on('agent.spawn',(_,e)=>({model:e.model!,agentId:'child'}))
  await seed($,on,{version:1,next:null,fallback:['routine']})
  expect((await $.agent.spawn({prompt:'one',model:'sonnet'})).model).toBe('claude-sonnet-5-5')
  expect((await $.agent.spawn({prompt:'two',model:'opus'})).model).toBe('gpt-claude-pro-6-astra-normal')
})
test('a session fallback for laborious chooses Haiku and leaves the others alone',enabled,async($,on)=>{
  host(on)
  on('agent.spawn',(_,e)=>({model:e.model!,agentId:'child'}))
  await seed($,on,{version:1,next:null,fallback:['laborious']})
  expect((await $.agent.spawn({prompt:'one',model:'haiku'})).model).toBe('claude-haiku-5-5')
  expect((await $.agent.spawn({prompt:'two',model:'sonnet'})).model).toBe('gpt-claude-pro-6-1-sol-normal')
  expect((await $.agent.spawn({prompt:'three',model:'opus'})).model).toBe('gpt-claude-pro-6-astra-normal')
})
test('out-of-scope model leaves one-use override available',enabled,async($,on)=>{
  host(on)
  on('agent.spawn',(_,e)=>({model:e.model!,agentId:'child'}))
  await seed($,on,{version:1,next:'sonnet',fallback:[]})
  expect((await $.agent.spawn({prompt:'tiny',model:'claude-fable-5-2'})).model).toBe('claude-fable-5-2')
  expect((await $.agent.spawn({prompt:'routine',model:'sonnet'})).model).toBe('claude-sonnet-5-5')
})
test('fork and resume neither consume overrides nor read a missing policy',enabled,async($,on)=>{
  mock.env(on,{})
  let reads=0
  on('fs.read',()=>{reads++;return {value:'invalid'}})
  on('ui.log',()=>({value:undefined}))
  on('agent.spawn',(_,e)=>({model:e.model??'parent-model',agentId:'existing'}))
  const fork=await $.agent.spawn({prompt:'fork',subagentType:'fork',fork:true} as any)
  const resumed=await $.agent.spawn({prompt:'resume',subagentType:'general-purpose',resume:{agentId:'existing'}} as any)
  expect(fork.deny).toBeUndefined();expect(resumed.deny).toBeUndefined();expect(reads).toBe(0)
})
test('policy edits take effect on the next spawn without restarting',enabled,async($,on)=>{
  mock.env(on,{})
  let text=markdown
  on('fs.read',()=>({value:text}));on('ui.log',()=>({value:undefined}))
  on('agent.spawn',(_,e)=>({model:e.model!,agentId:'child'}))
  expect((await $.agent.spawn({prompt:'one',model:'sonnet'})).model).toBe('gpt-claude-pro-6-1-sol-normal')
  text=text.replace('["sol","sonnet"]','["sonnet","sol"]')
  expect((await $.agent.spawn({prompt:'two',model:'sonnet'})).model).toBe('claude-sonnet-5-5')
})
test('agent-type-only fork bypasses policy loading even when policy is malformed',enabled,async($,on)=>{
  host(on,'malformed policy')
  on('agent.spawn',()=>({model:'parent-model',agentId:'forked'}))
  const result=await $.agent.spawn({prompt:'fork',subagentType:'fork',fork:false} as any)
  expect(result.model).toBe('parent-model');expect(result.deny).toBeUndefined()
})
test('model mismatch reaches the parent context as a routing failure, not just the UI',enabled,async($,on)=>{
  host(on)
  const notes:any[]=[]
  on('session.append',{door:'note'},(_,e,next)=>{notes.push(e);return next(e)})
  on('agent.spawn',()=>({model:'claude-sonnet-5-5',agentId:'mismatched-child'}))
  const result=await $.agent.spawn({prompt:'routine',model:'sonnet'} as any)
  expect(result.agentId).toBe('mismatched-child')
  expect(notes.length).toBe(1)
  expect(JSON.stringify(notes[0].message.content)).toContain('ROUTING FAILURE')
  expect(JSON.stringify(notes[0].message.content)).toContain('already started')
  expect(JSON.stringify(notes[0].message.content)).toContain('Do not retry')
})
