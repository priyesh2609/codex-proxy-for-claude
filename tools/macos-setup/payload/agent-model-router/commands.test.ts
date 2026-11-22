import { expect,test } from 'claude-code/testing'
import { changeState, readState } from './hooks/commands'
const base={version:1 as const,next:null,fallback:[]}
test('the Haiku and Terra labels and the laborious category are accepted',()=>{
  expect(changeState('next haiku','composer',base)).toEqual({version:1,next:'haiku',fallback:[]})
  expect(changeState('next terra','sdk',base)).toEqual({version:1,next:'terra',fallback:[]})
  expect(changeState('fallback laborious','bridge',base)).toEqual({version:1,next:null,fallback:['laborious']})
  expect(changeState('reset','sdk',{version:1,next:'terra',fallback:['laborious']})).toEqual(base)
})
test('saved routing state is validated for the extended labels and roles',()=>{
  expect(readState({version:1,next:'terra',fallback:['laborious','deep']})).toEqual({version:1,next:'terra',fallback:['laborious','deep']})
  expect(readState(undefined)).toEqual(base)
  for(const bad of [{version:1,next:'gpt',fallback:[]},{version:1,next:null,fallback:['laborious','laborious']},{version:1,next:null,fallback:['all']}]) {
    expect(()=>readState(bad)).toThrow()
  }
})
test('user commands support explicit native selection, fallback and reset',()=>{
  expect(changeState('next sonnet','composer',base)).toEqual({version:1,next:'sonnet',fallback:[]})
  expect(changeState('fallback deep','bridge',base)).toEqual({version:1,next:null,fallback:['deep']})
  expect(changeState('reset','sdk',{version:1,next:'opus',fallback:['routine']})).toEqual(base)
})
test('model or peer-originated commands cannot authorize a fallback',()=>{
  for(const origin of ['plugin','peer','task-notification','unclassified']) expect(()=>changeState('next sonnet',origin,base)).toThrow()
})
test('invalid exception labels and extra arguments cannot change routing state',()=>{
  for(const args of ['next gpt-something','fallback all','next opus forever','off','reset x']) expect(()=>changeState(args,'composer',base)).toThrow()
})
