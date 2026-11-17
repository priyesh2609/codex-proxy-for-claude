export const fixture = {
  version:1,
  order:{routine:['sol','sonnet'],deep:['astra','opus']},
  models:{sol:'gpt-claude-pro-6-1-sol-normal',sonnet:'claude-sonnet-5-5',astra:'gpt-claude-pro-6-astra-normal',opus:'claude-opus-5-5'},
  agentRoles:{'general-purpose':'routine',claude:'routine',Explore:'routine',Plan:'deep'}
}
export const marked = (value:unknown) => '<!-- agent-model-routing:v1 -->\n```json\n'+JSON.stringify(value)+'\n```\n<!-- /agent-model-routing -->'
export const markdown = marked(fixture)
