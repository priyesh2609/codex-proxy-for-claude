// The earlier two-role policy shape. A plugin that knows `laborious` must still
// accept it, so the plugin can be upgraded before the policy block is edited.
export const legacyFixture = {
  version:1,
  order:{routine:['sol','sonnet'],deep:['astra','opus']},
  models:{sol:'gpt-claude-pro-6-1-sol-normal',sonnet:'claude-sonnet-5-5',astra:'gpt-claude-pro-6-astra-normal',opus:'claude-opus-5-5'},
  agentRoles:{'general-purpose':'routine',claude:'routine',Explore:'routine',Plan:'deep'}
}
export const fixture = {
  ...legacyFixture,
  order:{...legacyFixture.order,laborious:['terra','haiku']},
  models:{...legacyFixture.models,terra:'gpt-claude-pro-6-1-terra-normal',haiku:'claude-haiku-5-5'}
}
export const marked = (value:unknown) => '<!-- agent-model-routing:v1 -->\n```json\n'+JSON.stringify(value)+'\n```\n<!-- /agent-model-routing -->'
export const markdown = marked(fixture)
export const legacyMarkdown = marked(legacyFixture)
