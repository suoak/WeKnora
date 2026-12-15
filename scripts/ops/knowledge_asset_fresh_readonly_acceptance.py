import json
import sys
sys.path.insert(0, 'scripts/ops')
import knowledge_asset_acceptance as a
import knowledge_asset_readonly_mcp_acceptance as readonly
sha = sys.argv[1]
stored = json.loads(a.crypto.crypt(a.PRIVATE.read_bytes(), False))
cohort = stored['fresh_upload_scenarios'][sha]
assert cohort['write_key']['capabilities'] and cohort['asset_documents']['asset-p0-original.docx']['after_restore']
local = dict(stored, asset_kb_id=cohort['asset_kb_id'], asset_documents=cohort['asset_documents'],
             probe_marker=cohort['probe_marker'], asset_mcp_key=cohort['write_key'])
save = a.save
def persist(updated):
    cohort['readonly_mcp_acceptance'] = {key: updated[key] for key in
        ['readonly_mcp_sdk', 'readonly_mcp_initialize_diagnostic'] if key in updated}
    save(stored)
a.save = persist
readonly.run(local, sha)
directory = a.ROOT / 'docs/development/knowledge-asset-protection/evidence'
(directory / ('mcp-8443-readonly-' + sha[:9] + '.json')).write_bytes(
    (directory / 'mcp-8443-readonly.json').read_bytes())
