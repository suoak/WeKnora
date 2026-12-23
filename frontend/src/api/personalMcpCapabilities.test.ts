import test from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { createPayloadCapabilities, withPersonalMCPBuiltinCapabilities } from './personalMcpCapabilities.ts'

test('empty and old Personal capability selections retain mandatory tools without altering optional access', () => {
  assert.deepEqual(withPersonalMCPBuiltinCapabilities(), ['retrieve', 'add_content'])
  const input = ['enterprise_retrieve', 'retrieve'] as const
  const output = withPersonalMCPBuiltinCapabilities(input)
  assert.deepEqual(output, ['enterprise_retrieve', 'retrieve', 'add_content'])
  assert.deepEqual(input, ['enterprise_retrieve', 'retrieve'])
  assert.deepEqual(withPersonalMCPBuiltinCapabilities(output), output)
  assert.deepEqual(withPersonalMCPBuiltinCapabilities(['chat', 'read_agents']), ['chat', 'read_agents', 'retrieve', 'add_content'])
})

test('delete_content stays explicit and delete-only grants never gain add_content', () => {
  // Legacy selections never receive delete_content implicitly.
  for (const caps of [[], ['retrieve'], ['retrieve', 'add_content'], ['retrieve', 'enterprise_retrieve'], ['chat']] as const) {
    assert.equal(withPersonalMCPBuiltinCapabilities([...caps]).includes('delete_content'), false)
  }
  // An explicit delete-only selection keeps retrieve + delete_content and no add_content.
  assert.deepEqual(withPersonalMCPBuiltinCapabilities(['retrieve', 'delete_content']), ['retrieve', 'delete_content'])
  // Both capabilities may be selected together.
  assert.deepEqual(withPersonalMCPBuiltinCapabilities(['retrieve', 'add_content', 'delete_content']), ['retrieve', 'add_content', 'delete_content'])
  // Order follows input, then the missing retrieve builtin is appended.
  assert.deepEqual(withPersonalMCPBuiltinCapabilities(['delete_content']), ['delete_content', 'retrieve'])
})

test('create payload keeps historical defaults except explicit reconnect preserve', () => {
  assert.deepEqual(createPayloadCapabilities({ capabilities: ['retrieve'] }), ['retrieve', 'add_content'])
  assert.deepEqual(createPayloadCapabilities({ capabilities: ['retrieve'], preserve_capabilities: false }), ['retrieve', 'add_content'])
  assert.deepEqual(createPayloadCapabilities({ capabilities: ['retrieve'], preserve_capabilities: true }), ['retrieve'])
  assert.deepEqual(createPayloadCapabilities({ capabilities: ['retrieve', 'delete_content'], preserve_capabilities: true }), ['retrieve', 'delete_content'])
  assert.deepEqual(createPayloadCapabilities({ capabilities: [], preserve_capabilities: true }), [])
  assert.deepEqual(createPayloadCapabilities({ capabilities: ['retrieve', 'retrieve'], preserve_capabilities: true }), ['retrieve'])
  const source = readFileSync(new URL('./mcpAccessKeys.ts', import.meta.url), 'utf8')
  const createLine = source.split('\n').find(line => line.includes('export const createMCPAccessKey'))
  assert.ok(createLine && createLine.includes('capabilities: createPayloadCapabilities(payload)'))
  assert.equal(createLine.includes('withPersonalMCPBuiltinCapabilities(payload.capabilities)'), false)
})
