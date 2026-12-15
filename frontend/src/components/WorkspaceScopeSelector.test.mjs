import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import test from 'node:test'

const here = dirname(fileURLToPath(import.meta.url))
const srcRoot = join(here, '..')
const readSrc = (rel) => readFileSync(join(srcRoot, rel), 'utf8')

test('Input-field and WikiBrowser exclude embeddedMode/Wiki fixer and preserve builtin & shared agent boundaries', () => {
  const inputSrc = readSrc('components/Input-field.vue')
  const selectorSrc = readSrc('components/WorkspaceScopeSelector.vue')
  const wikiSrc = readSrc('views/knowledge/wiki/WikiBrowser.vue')

  assert.match(wikiSrc, /:embeddedMode="true"/)
  assert.match(wikiSrc, /agentId="builtin-wiki-fixer"/)

  // WorkspaceScopeSelector is gated off only in excluded legacy contexts (Embed / locked Wiki fixer)
  // and locked (still active & validated) for normal shared agents.
  assert.match(inputSrc, /<WorkspaceScopeSelector[\s\S]*v-if="!isExcludedLegacyScope"/)
  assert.match(inputSrc, /:is-shared-agent="isSharedAgentSelected"/)
  assert.match(inputSrc, /:shared-source-tenant-id="settingsStore\.selectedAgentSourceTenantId"/)
  assert.match(selectorSrc, /v-if="isSharedAgent"/)

  // Web scope mode must block invalid/error catalog before steer or send, and disable send button.
  assert.match(inputSrc, /ensureValidWebScopeForSend/)
  assert.match(inputSrc, /isWebScopeInvalidOrBlocked/)

  // Non-member org-shared KBs must be excluded when useStrictWebScope is active (including shared agents).
  assert.match(inputSrc, /if \(useStrictWebScope\.value\) \{[\s\S]*scopedCatalogKbs/)
  assert.match(inputSrc, /capabilities: kb\.capabilities \|\| local\?\.capabilities/)
  assert.match(inputSrc, /indexing_strategy: kb\.indexing_strategy \|\| local\?\.indexing_strategy/)
})

test('chat view preserves snapshot knowledge_scope across firstQuery, fork, rewind, and steer retry paths', () => {
  const chatSrc = readSrc('views/chat/index.vue')
  const creatChatSrc = readSrc('views/creatChat/creatChat.vue')

  assert.match(creatChatSrc, /settingsStore\.resetKnowledgeScope\(\)/)
  assert.match(creatChatSrc, /prepareWebKnowledgeScopeForAction/)
  assert.match(creatChatSrc, /initialKnowledgeScope:\s*initialScope/)

  assert.match(chatSrc, /prepareWebKnowledgeScopeForAction/)
  assert.match(chatSrc, /handleFork[\s\S]*stashForkLanding\(data\.session_id,\s*prefill,\s*forkScopeSnapshot\)/)
  assert.match(chatSrc, /applyForkLanding[\s\S]*last_request_state\?\.knowledge_scope/)
  assert.match(chatSrc, /preRewindScope[\s\S]*rewindSession[\s\S]*setKnowledgeScope\(preRewindScope\)/)
  assert.match(chatSrc, /handleRetrySteer[\s\S]*item\.knowledge_scope/)
  assert.match(chatSrc, /handlePromoteSteer[\s\S]*item\.knowledge_scope/)
  assert.match(chatSrc, /flushSteerAfterTurn[\s\S]*first\.knowledge_scope[\s\S]*rest\.knowledge_scope/)
  assert.match(chatSrc, /startStream\(\{[\s\S]*knowledge_scope:\s*validatedWebScope/)
})

test('WorkspaceScopeSelector never synthesizes memberships or touches portal/spaces', () => {
  const selectorSrc = readSrc('components/WorkspaceScopeSelector.vue')
  const catalogApiSrc = readSrc('api/chat/knowledgeScopeCatalog.ts')

  assert.doesNotMatch(selectorSrc, /currentTenantRole\s*\|\|/)
  assert.match(selectorSrc, /authStore\.ensureAuthMe\(\)/)
  assert.match(selectorSrc, /staleSelectedTenantIds/)
  assert.doesNotMatch(catalogApiSrc, /['"`]\/[^'"`]*\/(?:portal|spaces)\b/)
  assert.match(catalogApiSrc, /\/api\/v1\/sessions\/knowledge-scope\/catalog/)
})
