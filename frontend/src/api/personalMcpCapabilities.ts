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
