import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import ts from 'typescript'
import { parse } from '@vue/compiler-sfc'
import { fixture } from '../../test-utils/vueFixture'
import { formatKnowledgeTime } from '../../utils/knowledgeContentTime'

// Execute the actual palette formatter, retaining the shared Beijing helper.
const { descriptor } = parse(readFileSync(new URL('../GlobalCommandPalette.vue', import.meta.url), 'utf8'))
const script = descriptor.scriptSetup!.content
const ast = ts.createSourceFile('palette.ts', script, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS)
const statement = ast.statements.find(node => ts.isVariableStatement(node) && node.declarationList.declarations.some(declaration => declaration.name.getText(ast) === 'formatSearchResultTime'))!
test('search timestamp tooltip formats backend content times in Beijing and keeps unknown values unknown', t => {
  const { formatSearchResultTime } = fixture(t).evaluate(
    `import { formatKnowledgeTime } from 'clock'; export ${statement.getText(ast)}`,
    { clock: { formatKnowledgeTime } },
  )
  const expected = formatSearchResultTime('2026-12-04T18:05:31Z')
  assert.ok(expected.includes('2026-12-05 02:05'))
  assert.equal(formatSearchResultTime('2026-12-05T02:05:31+08:00'), expected)
  assert.equal(formatSearchResultTime(undefined), formatSearchResultTime('broken'))
  assert.ok(!formatSearchResultTime(undefined).includes('2026'))
})
