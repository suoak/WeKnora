"""Synthetic DOCX with an actual embedded PNG; no historical business assets."""
import hashlib
import io
import json
import re
import sys
import uuid
import zipfile
from pathlib import Path
from urllib.parse import urljoin, urlparse

import requests

sys.path.insert(0, 'scripts/ops')
import knowledge_asset_acceptance as acceptance
from knowledge_asset_resource_probe import probe

sha, action = sys.argv[1:3]
assert action in ['upload', 'status', 'cycle']
state = json.loads(acceptance.crypto.crypt(acceptance.PRIVATE.read_bytes(), False))
session = acceptance.client(state)
acceptance.asset_runtime(session, state, sha)
cohort = state['fresh_upload_scenarios'][sha]
rich = cohort.setdefault('rich_image_acceptance', {'marker': 'assetimage' + uuid.uuid4().hex[:12]})
directory = acceptance.ROOT / 'docs/development/knowledge-asset-protection/evidence'
checks = []

def package_hashes(content):
    with zipfile.ZipFile(io.BytesIO(content)) as archive:
        return {name: hashlib.sha256(archive.read(name)).hexdigest()
                for name in archive.namelist() if name.startswith('word/media/')}

def record(name, passed, **extra):
    checks.append({'check': name, 'status': 'PASS' if passed else 'FAIL', **extra})


def image_grant(reference):
    response = session.get(state['base_url'] + '/api/v1/files/presigned-preview',
                           params={'file_path': reference}, timeout=30, allow_redirects=False)
    if response.status_code != 200:
        return response.status_code, None
    returned = response.json().get('url', '')
    assert returned, 'the real API must return a capability URL'
    url = urljoin(state['base_url'] + '/', returned)
    parsed = urlparse(url)
    assert parsed.scheme == 'http' and parsed.hostname == '172.30.232.42'
    assert parsed.port in (None, 80, 8080) and parsed.path.startswith('/r/')
    assert not parsed.username and not parsed.password
    return response.status_code, url


def redeem_image_grant(url):
    # Anonymous means no inherited login header, proxy or redirect authority.
    with requests.Session() as anonymous:
        anonymous.trust_env = False
        response = anonymous.get(url, timeout=30, allow_redirects=False)
    return response.status_code, hashlib.sha256(response.content).hexdigest()

if action == 'upload':
    assert 'document' not in rich, 'preserve the existing fixture; use status/cycle'
    from docx import Document
    from docx.shared import Inches
    image = acceptance.ROOT / 'frontend/public/brand/knowhub-app-icon-192.png'
    file = directory / 'local/rest-fixtures' / (rich['marker'] + '.docx')
    doc = Document()
    doc.add_heading('Synthetic image retention acceptance', 1)
    doc.add_paragraph(rich['marker'] + ' actual embedded PNG must survive organization asset recovery.')
    doc.add_picture(str(image), width=Inches(1))
    doc.save(file)
    rich['sha256'] = hashlib.sha256(file.read_bytes()).hexdigest()
    rich['media_hashes'] = package_hashes(file.read_bytes())
    rich['size'] = file.stat().st_size
    with file.open('rb') as stream:
        result = acceptance.call(session, state, 'POST',
            '/api/v1/knowledge-bases/' + cohort['asset_kb_id'] + '/knowledge/file',
            data={'tag_ids': cohort['asset_tag_id']},
            files={'file': (file.name, stream, 'application/octet-stream')})
    rich['document'] = result['data']
    acceptance.save(state)
    record('actual DOCX upload contains the original embedded PNG',
           len(rich['media_hashes']) == 1 and next(iter(rich['media_hashes'].values())) ==
           hashlib.sha256(image.read_bytes()).hexdigest())
elif action == 'status':
    current = acceptance.call(session, state, 'GET', '/api/v1/knowledge/' + rich['document']['id'])['data']
    record('real parser completed the image-bearing DOCX', current['parse_status'] == 'completed',
           parse_status=current['parse_status'])
    if current['parse_status'] in ['pending', 'processing', 'finalizing']:
        checks[-1]['status'] = 'NOT_RUN'
else:
    knowledge_id = rich['document']['id']
    assert not rich.get('trash_records'), 'do not repeat a partial lifecycle; inspect and resume explicitly'
    before = acceptance.call(session, state, 'GET', '/api/v1/knowledge/' + knowledge_id)['data']
    assert before['parse_status'] == 'completed'
    local = dict(state, asset_kb_id=cohort['asset_kb_id'], asset_documents={'rich': {'id': knowledge_id}})
    snapshots = {'before': probe(local, sha)}
    original = session.get(state['base_url'] + '/api/v1/knowledge/' + knowledge_id + '/download', timeout=60)
    record('baseline download preserves source and embedded PNG Hash', original.status_code == 200 and
           hashlib.sha256(original.content).hexdigest() == rich['sha256'] and
           package_hashes(original.content) == rich['media_hashes'])
    assert checks[-1]['status'] == 'PASS'
    images = [row for row in snapshots['before']['resources'] if row['relation'] == 'extracted_image']
    assert len(images) == 1 and images[0]['status'] == 'PASS'
    chunk_response = acceptance.call(session, state, 'GET', '/api/v1/chunks/' + knowledge_id + '?page_size=100')
    references = sorted(set(re.findall(r'resource://[A-Za-z0-9_-]{22}', json.dumps(chunk_response))))
    assert len(references) == 1, 'use the canonical image handle returned by the normal document API'
    reference = references[0]
    status_code, old_url = image_grant(reference)
    assert status_code == 200 and old_url
    rich['original_image_grant_url'] = old_url  # Capability stays encrypted.
    acceptance.save(state)
    status_code, image_hash = redeem_image_grant(old_url)
    record('anonymous original image capability returns exact PNG bytes',
           status_code == 200 and image_hash == images[0]['sha256'], http_status=status_code)
    assert checks[-1]['status'] == 'PASS'
    result = acceptance.call(session, state, 'POST', '/api/v1/knowledge-assets/trash',
        json={'ids': [knowledge_id], 'operation_id': uuid.uuid4().hex})
    rich['trash_records'] = result['data']['records']
    acceptance.save(state)
    snapshots['during'] = probe(local, sha)
    status_code, denied_hash = redeem_image_grant(old_url)
    record('trashed image revokes previously issued anonymous capability',
           status_code in (401, 403, 404, 410) and denied_hash != images[0]['sha256'], http_status=status_code)
    status_code, denied_url = image_grant(reference)
    record('trashed image cannot mint another capability',
           status_code in (401, 403, 404, 410) and denied_url is None, http_status=status_code)
    for suffix in ['', '/download']:
        response = session.get(state['base_url'] + '/api/v1/knowledge/' + knowledge_id + suffix, timeout=30)
        record('trashed image document denies ' + ('download' if suffix else 'read'),
               response.status_code in [403, 404, 410], http_status=response.status_code)
    result = acceptance.call(session, state, 'POST', '/api/v1/knowledge-assets/restore',
        json={'record_ids': [row['record_id'] for row in rich['trash_records']], 'operation_id': uuid.uuid4().hex})
    rich['restore_result'] = result['data']
    acceptance.save(state)
    after = acceptance.call(session, state, 'GET', '/api/v1/knowledge/' + knowledge_id)['data']
    restored = session.get(state['base_url'] + '/api/v1/knowledge/' + knowledge_id + '/download', timeout=60)
    snapshots['after'] = probe(local, sha)
    status_code, denied_hash = redeem_image_grant(old_url)
    record('restoring an image does not reactivate its old capability',
           status_code in (401, 403, 404, 410) and denied_hash != images[0]['sha256'], http_status=status_code)
    status_code, new_url = image_grant(reference)
    assert status_code == 200 and new_url
    rich['restored_image_grant_url'] = new_url
    acceptance.save(state)
    status_code, image_hash = redeem_image_grant(new_url)
    record('fresh restored image capability returns exact PNG bytes',
           status_code == 200 and image_hash == images[0]['sha256'] and new_url != old_url,
           http_status=status_code)
    record('restored original ID and metadata', all(before.get(key) == after.get(key) for key in
           ['id', 'created_at', 'tenant_id', 'knowledge_base_id', 'file_name', 'file_size',
            'folder_path', 'tags', 'metadata', 'custom_metadata']))
    record('restored DOCX and every embedded PNG byte Hash', restored.status_code == 200 and
           hashlib.sha256(restored.content).hexdigest() == rich['sha256'] and
           package_hashes(restored.content) == rich['media_hashes'])
    rows = snapshots['before']['resources']
    record('all original resource bindings and physical Hashes retained during and after recovery',
           bool(rows) and all(row['status'] == 'PASS' for row in rows) and
           rows == snapshots['during']['resources'] == snapshots['after']['resources'])
    rich['snapshots'] = snapshots
    rich['after_restore'] = after
    acceptance.save(state)

receipt = {'source_sha': sha, 'action': action, 'knowledge_id': rich['document']['id'],
           'scope': 'real DOCX with embedded PNG; original file and bound physical resources',
           'source_sha256': rich['sha256'], 'embedded_media_sha256': rich['media_hashes'],
           'status': 'PASS' if checks and all(row['status'] == 'PASS' for row in checks) else 'FAIL',
           'checks': checks, 'independent_attachment_upload': 'NOT_RUN'}
if any(row['status'] == 'NOT_RUN' for row in checks):
    receipt['status'] = 'PARTIAL'
if action == 'cycle':
    receipt['resource_snapshots'] = rich['snapshots']
    receipt['extracted_image_resources'] = sum(row['relation'] == 'extracted_image'
        for row in rich['snapshots']['before']['resources'])
(directory / ('rich-image-' + sha[:9] + '-' + action + '.json')).write_text(
    json.dumps(receipt, indent=2) + '\n', encoding='utf8')
print(json.dumps(receipt))
