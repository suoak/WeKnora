import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import ts from 'typescript'
import { computed, ref } from 'vue'
import { reasoningPreference, levelEnablesThinking } from '../../utils/reasoningEffort'

const source = readFileSync(new URL('./AgentEditorModal.vue', import.meta.url), 'utf8')
const load = source.match(/Object\.assign\(agentData\.config, reasoningPreference\([\s\S]*?\)\);/)?.[0]
const selector = source.match(/const reasoningEffortLevel = computed[\s\S]*?\n\}\);/)?.[0]
assert.ok(load, 'exercise the actual editor load normalization')
assert.ok(selector, 'exercise the actual Vue computed getter and setter')
const javascript = ts.transpileModule(selector, {
  compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS },
}).outputText

function roundTrip(original: { id: string; is_builtin: boolean; config: { thinking?: boolean; reasoning_effort?: string } }) {
  const agentData = JSON.parse(JSON.stringify(original))
  new Function('agentData', 'reasoningPreference', load!)(agentData, reasoningPreference)
  const formData = ref(agentData)
  const level = new Function('computed', 'formData', 'reasoningPreference', 'levelEnablesThinking',
    javascript + '\nreturn reasoningEffortLevel;')(computed, formData, reasoningPreference, levelEnablesThinking)
  return { level, save: () => JSON.parse(JSON.stringify(formData.value)) }
}

test('untouched stored builtin false remains default across actual editor load/save', () => {
  const original = { id: 'builtin-smart-reasoning', is_builtin: true, config: { thinking: false } }
  const editor = roundTrip(original)
  assert.equal(editor.level.value, '')
  assert.deepEqual(editor.save().config, { thinking: false, reasoning_effort: '' })
  assert.deepEqual(original.config, { thinking: false })
  assert.equal(roundTrip(editor.save()).level.value, '')
})

test('explicit builtin off and other agents retain the old boolean semantics', () => {
  for (const agent of [
    { id: 'builtin-smart-reasoning', is_builtin: true, config: { thinking: false, reasoning_effort: 'off' } },
    { id: 'custom', is_builtin: false, config: { thinking: false } },
    { id: 'builtin-deep-researcher', is_builtin: true, config: { thinking: false } },
    { id: 'builtin-smart-reasoning', is_builtin: false, config: { thinking: false } },
  ]) {
    const editor = roundTrip(agent)
    assert.equal(editor.level.value, 'off')
    assert.equal(editor.save().config.reasoning_effort, 'off')
    assert.equal(editor.save().config.thinking, false)
  }
})

test('an explicit editor Off selection survives a subsequent untouched save', () => {
  const editor = roundTrip({ id: 'builtin-smart-reasoning', is_builtin: true, config: { thinking: false } })
  editor.level.value = 'off'
  const saved = editor.save()
  assert.deepEqual(saved.config, { thinking: false, reasoning_effort: 'off' })
  assert.equal(roundTrip(saved).level.value, 'off')
})
