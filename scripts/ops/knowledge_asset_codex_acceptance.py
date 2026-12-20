"""Actual Codex CLI against a source-pinned, synthetic Personal MCP cohort.

Uses the existing CLI account with a per-invocation MCP server and an ephemeral
read-only session. No persistent account/model/provider configuration changes.
Run sequentially with the other acceptance writers sharing the DPAPI journal.
"""
import argparse
import json
import os
from pathlib import Path
import subprocess
import sys

sys.path.insert(0, 'scripts/ops')
import knowledge_asset_acceptance as acceptance

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument('sha')
parser.add_argument('phase', choices=['trashed', 'restored'])
args = parser.parse_args()
state = json.loads(acceptance.crypto.crypt(acceptance.PRIVATE.read_bytes(), False))
acceptance.asset_runtime(acceptance.client(state), state, args.sha)
cohort = state['fresh_upload_scenarios'][args.sha]
word = cohort['asset_documents']['asset-p0-original.docx']
assert bool(word.get('after_restore')) == (args.phase == 'restored')
assert cohort.get('trash_records') and cohort.get('mcp_key')
expected = {document['id'] for document in cohort['asset_documents'].values()}
if args.phase == 'trashed':
    expected.remove(word['id'])
directory = Path(os.environ['TEMP']) / 'knowhub-codex-client'
directory.mkdir(exist_ok=True)
env = {key: value for key, value in os.environ.items() if not key.startswith('ORCA_')}
env['KNOWHUB_ASSET_MCP_TOKEN'] = cohort['mcp_key']['token']
config = 'mcp_servers.knowhub_asset_acceptance={url=' + json.dumps(
    state['base_url'] + '/api/v1/mcp/personal') + ',bearer_token_env_var="KNOWHUB_ASSET_MCP_TOKEN"}'
prompt = (
    'You are a black-box MCP acceptance client for synthetic fixtures, not a development worker. '
    'Use only knowhub_asset_acceptance MCP tools. No shell, files, other tools, web or delegation. '
    'Call search_knowledge exactly once per mode keyword, semantic, hybrid; call grep_chunks once; '
    'use query ' + cohort['probe_marker'] + ', limit 30, knowledge_base_ids=[' + cohort['asset_kb_id'] + ']. '
    'Call read_document once with knowledge_id=' + word['id'] + '. '
    'The Word document is currently ' + args.phase + '. Verify actual active sibling recall and complete responses. '
    'For trashed Word expect direct-read denial and search absence; for restored expect all four and marker body. '
    'Do not infer success without actual tool results.'
)
receipt = {'source_sha': args.sha, 'phase': args.phase,
           'scope': 'actual Codex CLI source-pinned synthetic Personal MCP lifecycle acceptance'}
output = acceptance.ROOT / 'docs/development/knowledge-asset-protection/evidence' / (
    'codex-fresh-' + args.sha[:9] + '-' + args.phase + '.json')
assert not output.exists(), 'preserve existing evidence; review cached trace before starting another client run'
try:
    result = subprocess.run([
        'C:/Users/admin/AppData/Local/Programs/OpenAI/Codex/bin/codex.exe', 'exec', '--ephemeral',
        '--sandbox', 'read-only', '--skip-git-repo-check', '--json', '-C', str(directory), '-c', config, prompt,
    ], env=env, capture_output=True, timeout=240)
    events = []
    for line in result.stdout.splitlines():
        try:
            events.append(json.loads(line))
        except ValueError:
            continue
    cohort.setdefault('codex_acceptance', {})[args.phase] = {
        'events': events, 'exit_code': result.returncode, 'stderr': result.stderr.decode('utf8', 'replace'),
    }
    checks = []
    discovery = []
    for event in events:
        item = event.get('item', {})
        if item.get('type') != 'mcp_tool_call' or item.get('status') not in ['completed', 'failed']:
            continue
        tool = item.get('tool')
        payload = item.get('result') or {}
        text = '\n'.join(block.get('text', '') for block in payload.get('content', []))
        valid = item.get('server') == 'knowhub_asset_acceptance' and not item.get('error')
        if tool == 'list_knowledge_bases':
            valid = valid and item.get('status') == 'completed' and not payload.get('isError')
            valid = valid and cohort['asset_kb_id'] in text
            other_kbs = {row['asset_kb_id'] for key, row in state['fresh_upload_scenarios'].items()
                         if key != args.sha and row.get('asset_kb_id')}
            valid = valid and not any(value in text for value in other_kbs)
            discovery.append({'tool': tool, 'status': 'PASS' if valid else 'FAIL'})
            continue
        if tool == 'read_document':
            valid = valid and item.get('arguments', {}).get('knowledge_id') == word['id']
            denied = (bool(payload.get('isError')) or item.get('status') == 'failed') and (
                text == 'resource denied or unavailable' and
                all(block.get('type') == 'text' for block in payload.get('content', [])))
            valid = valid and (denied if args.phase == 'trashed' else (
                item.get('status') == 'completed' and not payload.get('isError') and cohort['probe_marker'] in text))
        elif tool in ['search_knowledge', 'grep_chunks']:
            try:
                structured = json.loads(text)
            except ValueError:
                structured = {}
            found = {doc['id'] for doc in cohort['asset_documents'].values() if doc['id'] in text}
            valid = valid and item.get('status') == 'completed' and not payload.get('isError') and found == expected and (
                isinstance(structured, dict) and structured.get('status') == 'complete')
            valid = valid and item.get('arguments', {}).get('knowledge_base_ids') == [cohort['asset_kb_id']]
            valid = valid and item.get('arguments', {}).get('query') == cohort['probe_marker']
        else:
            valid = False
        checks.append({'tool': tool, 'mode': item.get('arguments', {}).get('mode', ''),
                       'status': 'PASS' if valid else 'FAIL'})
    identities = {(row['tool'], row['mode']) for row in checks}
    required = {('search_knowledge', mode) for mode in ['keyword', 'semantic', 'hybrid']}
    required.update({('grep_chunks', ''), ('read_document', '')})
    receipt.update(exit_code=result.returncode, checks=checks, discovery=discovery,
                   status='PASS' if result.returncode == 0 and len(checks) == 5 and
                   identities == required and all(row['status'] == 'PASS' for row in checks + discovery) else 'FAIL')
except subprocess.TimeoutExpired as error:
    cohort.setdefault('codex_acceptance', {})[args.phase] = {
        'stdout': (error.stdout or b'').decode('utf8', 'replace'), 'status': 'BLOCKED',
        'stderr': (error.stderr or b'').decode('utf8', 'replace'),
    }
    receipt.update(status='BLOCKED', reason='Codex client timeout; no PASS asserted')
acceptance.save(state)
output.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf8')
print(json.dumps(receipt))
raise SystemExit(0 if receipt['status'] == 'PASS' else 1)
