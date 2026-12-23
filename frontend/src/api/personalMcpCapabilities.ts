import type { MCPCapability } from './mcpAccessKeys'

// Mirrors the server persistence defaults: retrieve is always present and
// add_content is retained for legacy/new selections, except an explicit
// delete_content selection without add_content stays a delete-only grant so
// deletion never implies creation. No stored key is backfilled with
// delete_content here.
export function withPersonalMCPBuiltinCapabilities(capabilities: readonly MCPCapability[] = []): MCPCapability[] {
  const selected = [...new Set<MCPCapability>(capabilities)]
  const hasAdd = selected.includes('add_content')
  const hasDelete = selected.includes('delete_content')
  return [...new Set<MCPCapability>([...selected, 'retrieve', ...(hasDelete && !hasAdd ? [] : ['add_content' as const])])]
}

// Ordinary creation keeps the historical builtin defaults. Reconnect marks the
// payload preserve_capabilities so a revoked credential's exact set (for
// example retrieve-only after deleting delete_content) is never widened.
export function createPayloadCapabilities(payload: {
  capabilities?: readonly MCPCapability[]
  preserve_capabilities?: boolean
}): MCPCapability[] {
  const selected = [...new Set<MCPCapability>(payload.capabilities ?? [])]
  return payload.preserve_capabilities ? selected : withPersonalMCPBuiltinCapabilities(selected)
}
