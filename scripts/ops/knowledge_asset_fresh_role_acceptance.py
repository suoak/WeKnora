import json
import sys

sys.path.insert(0, 'scripts/ops')
import knowledge_asset_acceptance as acceptance
import knowledge_asset_permission_acceptance as roles

sha = sys.argv[1]
stored = json.loads(acceptance.crypto.crypt(acceptance.PRIVATE.read_bytes(), False))
cohort = stored['fresh_upload_scenarios'][sha]
acceptance.asset_runtime(acceptance.client(stored), stored, sha)
run = stored.setdefault('fresh_role_acceptance', {}).setdefault(sha, {})
local = dict(stored, asset_kb_id=cohort['asset_kb_id'], asset_documents=cohort['asset_documents'],
             asset_permission_users=run.setdefault('users', {}))
if run.get('scenario'):
    local['role_revocation_scenario'] = run['scenario']
else:
    local.pop('role_revocation_scenario', None)
original_save = acceptance.save
def persist(updated):
    run['users'] = updated['asset_permission_users']
    if 'role_revocation_scenario' in updated:
        run['scenario'] = updated['role_revocation_scenario']
    original_save(stored)
acceptance.save = persist
roles.run(local, sha)
path = acceptance.ROOT / 'docs/development/knowledge-asset-protection/evidence/rest-role-revocation.json'
path.with_name('rest-role-revocation-' + sha[:9] + '.json').write_bytes(path.read_bytes())
