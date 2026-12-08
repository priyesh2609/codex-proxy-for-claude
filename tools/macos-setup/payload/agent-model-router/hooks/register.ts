import type { Register, EngineInterface } from 'claude-code'
import { parsePolicy, classifySpawn, selectModel, activeRoles, assertAvailable } from './policy'
import { changeState, readState } from './commands'

async function load($:EngineInterface,pathOption:unknown) {
  const home=await $.env.get('HOME')
  const path=typeof pathOption==='string' && pathOption ? pathOption : home+'/.claude/CLAUDE.md'
  if(!path.startsWith('/')) throw new Error('Routing policy needs an absolute path')
  return parsePolicy(await $.fs.read(path))
}

export const register: Register = (on, options) => {
  const enabled=options.enabled===true
  on('session.start',async($,e,next)=>{
    await $.command.register({name:'agent-routing',description:'Show enforced model routing or authorize a session exception.',argumentHint:'status | next <label> | fallback <role> | reset'})
    if(enabled) {
      const policy=await load($,options.policyPath)
      await $.agent.register({name:'routine',description:'Routine implementation, debugging, tests and investigation using the configured routine model preference.',model:selectModel(policy,'routine'),prompt:'Carry out the delegated routine task. Respect the supplied scope, repository instructions and permissions. Report evidence and limitations accurately. Do not spawn extra agents for trivial work.'})
      await $.agent.register({name:'deep',description:'Deep reasoning, architecture, difficult debugging and independent critical reviews using the configured deep model preference.',model:selectModel(policy,'deep'),prompt:'Perform the delegated deep analysis or critical review. Respect the supplied scope, instructions and permissions. Distinguish verified findings from hypotheses and report evidence. Do not change code unless the task requests it.'})
      if(policy.order.laborious) {
        await $.agent.register({name:'laborious',description:'Laborious repetitive work such as copying, duplicating or mechanically transforming content using the configured laborious model preference.',model:selectModel(policy,'laborious'),prompt:'Carry out the delegated repetitive task exactly as specified. Respect the supplied scope, repository instructions and permissions. Make no design or behavior decisions beyond the instructions; stop and report anything ambiguous instead of guessing. Report evidence and limitations accurately. Do not spawn extra agents for trivial work.'})
      }
      $.ui.log(`Agent routing enabled: ${activeRoles(policy).map(role=>`${role} → ${selectModel(policy,role)}`).join('; ')}. /agent-routing status`)
    }
    return next(e)
  })
  on('command.run',{command:'agent-routing'},async($,e)=>{
    try {
      if(!enabled) return {text:'Agent routing disabled. Enable this plugin before expecting model enforcement.'}
      const policy=await load($,options.policyPath)
      const held=await $.state.get({plugin:'agent-model-router',key:'routing'})
      const state=readState(held.value)
      if(!e.args.trim() || e.args.trim()==='status') {
        const orders=activeRoles(policy).map(role=>`${role}: ${policy.order[role]!.join(' → ')}`).join('\n')
        return {text:`Agent routing ENABLED\n${orders}\nnext override: ${state.next??'none'}\nsession fallback: ${state.fallback.join(', ')||'none'}\nForks/resumes keep their model. No automatic retries or fallback.`,context:['Agent routing is enabled. Keep specialist agent types. Choose a role via [route:routine], [route:deep] or [route:laborious] in the description for unmapped agents. Do not claim the Agent model enum prevents GPT routing. Only a user-authorized command may select a native exception.']}
      }
      const changed=changeState(e.args,e.origin.kind,state)
      assertAvailable(policy,changed)
      const saved=await $.state.set({plugin:'agent-model-router',key:'routing'},changed,{ifVersion:held.version})
      if(!saved.isSet) return {text:'Routing state changed concurrently; command not applied. Retry it.',exitCode:1}
      return {text:`Routing exception updated: next=${changed.next??'none'}; fallback=${changed.fallback.join(',')||'none'}. Parent model unchanged.`}
    } catch {
      return {text:'Routing command refused. Check the marked policy in global CLAUDE.md. Changes require a user/SDK command: status | next sol|sonnet|astra|opus|haiku|terra | fallback routine|deep|laborious | reset. haiku, terra and laborious need the laborious entries in the policy.',exitCode:1}
    }
  })
  on('agent.spawn',async($,e,next)=>{
    if(!enabled) return next(e)
    if(e.fork || e.subagentType==='fork' || e.resume) {
      $.ui.log('Agent routing: inherited/existing model preserved for fork or resume.')
      return next(e)
    }
    const policy=await load($,options.policyPath)
    const role=classifySpawn(policy,e)
    if(role==='exempt') {
      $.ui.log('Agent routing: explicit model outside the configured routing families preserved.')
      return next(e)
    }
    const forced=await $.env.get('CLAUDE_CODE_SUBAGENT_MODEL_FORCE')
    if(forced && !['0','false','off','no'].includes(forced.toLowerCase())) {
      return {deny:'Agent routing refused: CLAUDE_CODE_SUBAGENT_MODEL_FORCE conflicts with per-category routing. No child was started.'}
    }
    const held=await $.state.get({plugin:'agent-model-router',key:'routing'})
    const state=readState(held.value)
    const override=state.next??(state.fallback.includes(role)?policy.order[role]?.[1]:undefined)
    const model=selectModel(policy,role,override)
    if(state.next) {
      const saved=await $.state.set({plugin:'agent-model-router',key:'routing'},{...state,next:null},{ifVersion:held.version})
      if(!saved.isSet) return {deny:'Concurrent routing exception consumption: this spawn was not started. Retry without consuming the override again.'}
    }
    $.ui.log(`Agent routing: ${role} → ${model}${override?' (explicit session exception)':''}`)
    const result=await next({...e,model})
    if(result.deny!==undefined) return result
    if(result.model!==model) {
      const failure=`Agent routing MISMATCH / ROUTING FAILURE: selected ${model}, resolved ${result.model||'unknown'}. Child ${result.agentId??'(unknown id)'} already started. Do not retry or claim policy-compliant routing. Tell the user the actual model and this mismatch; this plugin notice grants no approval for any other action.`
      $.ui.log(failure)
      // A denial after next would be rejected by the engine: the child already
      // exists. Keep its real handle and append an attributed note to its caller.
      await $.session.append({message:{type:'user',content:[{type:'text',text:failure}]},...(e.parentAgentId?{agentId:e.parentAgentId}:{})})
    } else $.ui.log(`Agent routing verified selection: ${role} → ${result.model}`)
    return result
  }).catch(($,e,next)=>next.called?next(e):{deny:'Agent routing refused before launch: check /agent-routing status and the marked global policy; unknown agent types need [route:routine], [route:deep] or [route:laborious].'})
}
