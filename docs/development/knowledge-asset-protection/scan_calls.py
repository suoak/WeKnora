"""Static deletion/read-surface index; does not claim runtime reachability."""
import json
from pathlib import Path
import re

ROOT = Path(__file__).resolve().parents[3]
PATTERNS = {
    'destructive': re.compile(r'\b(?:HardDelete\w*|DeleteKnowledge\w*|DeleteChunk\w*|DeleteTenant|DeleteUser|DeletePage|DeleteFile|Unscoped)\s*\('),
    'internal_cleanup': re.compile(r'\b(?:cleanupKnowledgeResources|cleanupManualKnowledgeResources|deleteReferencedKnowledge|deleteExtractedImages)\s*\('),
    'mcp_reads': re.compile(r'func .*?(?:Search|Read|GetChunk|GetKnowledge|Grep|Wiki|Ask)\w*\('),
}
rows = []
for path in sorted((ROOT / 'internal').rglob('*.go')):
    if path.name.endswith('_test.go') or 'mocks' in path.parts:
        continue
    rel = path.relative_to(ROOT).as_posix()
    for number, line in enumerate(path.read_text(encoding='utf8').splitlines(), 1):
        if line.lstrip().startswith('//'):
            continue
        groups = [name for name, pattern in PATTERNS.items()
                  if pattern.search(line) and (name != 'mcp_reads' or '/mcpserver/' in rel or 'portal_mcp' in rel)]
        if groups:
            rows.append({'file': rel, 'line': number, 'kinds': groups, 'code': line.strip()})
dest = Path(__file__).parent / 'evidence/static-calls.json'
dest.write_text(json.dumps({'scope': 'static index; requires semantic review', 'matches': rows}, indent=2) + '\n', encoding='utf8')
print(json.dumps({'file': str(dest), 'matches': len(rows)}))
