"""Source-pinned REST pagination acceptance; execute ONE acceptance process at a time.

Prerequisites: the existing CurrentUser-DPAPI state used by knowledge_asset_acceptance,
its valid system-admin/space-owner login in --tenant-id, active parser/models/workers,
and permission to create a NEW local test user and its space-admin membership through
the existing APIs. Space-admin includes Editor rights and is required for scope=space.
If employee admission forbids local test accounts, provision an authorized test actor
through the normal administrative process first; this script stops, never fabricates
employee status, JWTs, source authority, or a system-sync identity.

seed prints a fresh run_id; supply it to subsequent phases. Re-run status while normal
parsing/Wiki work completes. Six PREDECLARED KBs have five documents each; trash always
selects exactly the first four of EACH KB, once, leaving its fifth document untouched.
Never resize/repartition rejected batches or create a replacement actor after refusal.
Restore uses one batch of the exact 24 recorded IDs, as the same live-authorized actor.

Run only after uniform deployment. Every write rechecks the exact application SHA and
schema through the shared runtime verifier. The sidecar lock serializes this harness;
other existing acceptance helpers do not take that lock, so do not run them concurrently.
All credentials, raw responses and original metadata stay in the existing encrypted
state, with atomic replacement preserving every other key/cohort. Receipts use unique
exclusive-create filenames OUTSIDE the repository; failed receipts are never replaced.

Recycle REST projections intentionally expose no retained-file manifest/hash or byte
download. While-trashed physical hashing is NOT_RUN, not an invented API assertion.
Original server file hashes and downloaded SHA256 are verified before trash and after
restore; a separate physical probe, if required, remains an operator prerequisite.
Real browser page-2 acceptance remains NOT_RUN; verify-pages retains safe API shapes.
"""

import argparse
import base64
import hashlib
import io
import json
import os
from pathlib import Path
import re
import time
import uuid
from datetime import datetime, timezone


PHASES = ('seed', 'status', 'trash', 'verify-pages', 'restore')
RECYCLE = '/api/v1/knowledge-assets/recycle-bin'
ORIGINAL = ('id', 'tenant_id', 'knowledge_base_id', 'folder_path', 'file_hash',
            'file_size', 'file_name', 'created_at')


class Stop(Exception):
    def __init__(self, status, code):
        self.status, self.code = status, code


def require(condition, code, status='FAIL'):
    if not condition:
        raise Stop(status, code)


def digest(body):
    return hashlib.sha256(body).hexdigest()


class Harness:
    def __init__(self, shared, args, stored, state_hash):
        self.shared, self.args, self.stored = shared, args, stored
        self.state_hash = state_hash
        self.admin = shared.client(stored)
        self.pin(self.admin)
        runs = stored.setdefault('asset_pagination_acceptance_runs', {})
        if args.run_id not in runs:
            require(args.phase == 'seed', 'UNKNOWN_RUN_ID', 'BLOCKED')
            marker = 'assetpagination' + args.run_id
            runs[args.run_id] = {
                'source_sha': args.source_sha, 'tenant_id': args.tenant_id, 'marker': marker,
                'fixtures': [{'index': i, 'folder': marker + '/' + str(i),
                              'trash_operation': uuid.uuid5(uuid.UUID(args.run_id), 'trash:' + str(i)).hex,
                              'documents': [{'index': j, 'name': marker + '-' + str(i) + '-' + str(j) + '.md'}
                                            for j in range(5)]} for i in range(6)],
                'restore_operation': uuid.uuid5(uuid.UUID(args.run_id), 'restore-all-24').hex,
                'writes': {}, 'events': [],
            }
        self.run = runs[args.run_id]
        require(self.run['source_sha'] == args.source_sha and self.run['tenant_id'] == args.tenant_id,
                'IMMUTABLE_RUN_SCOPE_MISMATCH', 'BLOCKED')
        require(len(self.run['fixtures']) == 6 and
                [f['index'] for f in self.run['fixtures']] == list(range(6)) and
                all(len(f['documents']) == 5 and [d['index'] for d in f['documents']] == list(range(5))
                    for f in self.run['fixtures']), 'PREDECLARED_FIXTURE_PLAN_CHANGED', 'BLOCKED')
        self.actor = None
        self.persist()

    def persist(self):
        target = self.shared.PRIVATE
        require(digest(target.read_bytes()) == self.state_hash, 'SECURE_STATE_CHANGED_CONCURRENTLY', 'BLOCKED')
        encrypted = self.shared.crypto.crypt(json.dumps(self.stored).encode(), True)
        temporary = target.with_name(target.name + '.' + uuid.uuid4().hex + '.tmp')
        try:
            with temporary.open('xb') as stream:
                stream.write(encrypted)
                stream.flush()
                os.fsync(stream.fileno())
            os.replace(temporary, target)
            self.state_hash = digest(encrypted)
        finally:
            if temporary.exists():
                temporary.unlink()  # Only this invocation's encrypted temporary file.

    def pin(self, session):
        try:
            self.shared.asset_runtime(session, self.stored, self.args.source_sha)
        except Exception:
            raise Stop('BLOCKED', 'EXACT_RUNTIME_OR_SCHEMA_NOT_VERIFIED') from None

    def api(self, session, method, route, *, key=None, binary=False, expected_status=None, **kwargs):
        if method != 'GET':
            self.pin(session)
        journal = self.run['writes']
        if key:
            require(not self.run.get('stopped_for_review'), 'PRIOR_REFUSAL_REQUIRES_REVIEW', 'BLOCKED')
            previous = journal.get(key)
            if previous and previous['status'] == 'done':
                return previous['result']
            require(not previous or route.startswith('/api/v1/knowledge-assets/'),
                    'UNKNOWN_SEED_WRITE_OUTCOME_REQUIRES_RECONCILIATION', 'BLOCKED')
            journal[key] = {'status': 'pending', 'route': route}
            self.persist()
        try:
            response = session.request(method, self.stored['base_url'] + route,
                                       timeout=120, allow_redirects=False, **kwargs)
        except Exception:
            raise Stop('BLOCKED', 'NETWORK_OUTCOME_UNKNOWN_NO_AUTOMATIC_RETRY') from None
        # Includes raw error/login/download bodies; never copied to public receipts.
        self.run['events'].append({'method': method, 'route': route, 'http_status': response.status_code,
                                   'body_b64': base64.b64encode(response.content).decode('ascii')})
        self.persist()
        if response.status_code not in (200, 201, 202):
            if key:
                self.run['stopped_for_review'] = True
                self.persist()
            raise Stop('BLOCKED' if response.status_code in (401, 403) else 'FAIL',
                       'HTTP_' + str(response.status_code))
        require(expected_status is None or response.status_code == expected_status,
                'NEW_ACTOR_CREATION_MUST_NOT_ADOPT_EXISTING_USER', 'BLOCKED')
        if binary:
            return response.content
        try:
            result = response.json()
        except ValueError:
            raise Stop('FAIL', 'INVALID_JSON_RESPONSE') from None
        require(result.get('success') is not False, 'API_REFUSED')
        if key:
            journal[key] = {'status': 'done', 'route': route, 'result': result}
            self.persist()
        return result

    def identity(self):
        user = self.run['actor']
        login = self.api(self.admin, 'POST', '/api/v1/auth/login',
                         json={'email': user['email'], 'password': user['password']})
        require(login.get('token') and login.get('user', {}).get('id') == user['id'],
                'TEST_ACTOR_LOGIN_PREREQUISITE', 'BLOCKED')
        user['login'] = login
        session = self.shared.client(dict(self.stored, login=login))
        user['login'] = self.api(session, 'POST', '/api/v1/auth/switch-tenant',
                                 json={'tenant_id': self.args.tenant_id})
        self.persist()
        self.actor = self.shared.client(dict(self.stored, login=user['login']))
        current = self.api(self.actor, 'GET', '/api/v1/auth/me')['data']
        roles = [row['role'] for row in current['memberships'] if row['tenant_id'] == self.args.tenant_id]
        require(current['user']['id'] == user['id'] and current['user'].get('is_active') and
                not current['user'].get('is_system_admin') and
                current['tenant']['id'] == self.args.tenant_id and
                roles == ['admin'],
                'CURRENT_ACTOR_OR_SPACE_AUTHORITY_NOT_VERIFIED', 'BLOCKED')

    def body(self, fixture, document):
        return ('# Synthetic pagination fixture\n\n' + document['name'] + '\n\n' +
                'Ordinary retained knowledge, fixture ' + str(fixture['index']) +
                ', document ' + str(document['index']) + '.\n').encode('utf8')

    def documents(self):
        return [(fixture, document) for fixture in self.run['fixtures'] for document in fixture['documents']]

    def original(self, document):
        return self.api(self.actor, 'GET', '/api/v1/knowledge/' + document['id'])['data']

    def download(self, document):
        return self.api(self.actor, 'GET', '/api/v1/knowledge/' + document['id'] + '/download', binary=True)

    def ready(self):
        complete = 0
        for fixture, document in self.documents():
            require(document.get('id') and fixture.get('id'), 'SEED_NOT_COMPLETE', 'PARTIAL')
            current = self.original(document)
            document['latest'] = current
            require(current.get('parse_status') != 'failed', 'NORMAL_PARSE_FAILED')
            require(current['knowledge_base_id'] == fixture['id'] and
                    current['tenant_id'] == self.args.tenant_id and current.get('file_name') == document['name'] and
                    current.get('folder_path') == fixture['folder'], 'FIXTURE_LOCATION_OR_FILENAME_CHANGED')
            complete += current.get('parse_status') == 'completed' and not current.get('pending_subtasks_count', 0)
        self.persist()
        return complete

    def cohort(self):
        rows = [record for fixture in self.run['fixtures'] for record in fixture.get('records', [])]
        require(len(rows) == 24 and len({row['record_id'] for row in rows}) == 24,
                'EXACT_24_RECORD_COHORT_REQUIRED', 'BLOCKED')
        return {row['record_id']: row for row in rows}


def seed(h):
    me = h.api(h.admin, 'GET', '/api/v1/auth/me')['data']
    require(me['user'].get('is_system_admin') and me['tenant']['id'] == h.args.tenant_id,
            'BOOTSTRAP_SYSTEM_ADMIN_AND_TARGET_SPACE_REQUIRED', 'BLOCKED')
    actor = h.run.setdefault('actor', {'username': 'asset_page_' + h.args.run_id[:16],
                                      'email': 'asset_page_' + h.args.run_id + '@example.invalid',
                                      'password': 'Ap!' + uuid.uuid4().hex[:24] + 'Z9'})
    h.persist()
    created = h.api(h.admin, 'POST', '/api/v1/system/admin/users/create', key='create-actor',
                    expected_status=201,
                    json={name: actor[name] for name in ('username', 'email', 'password')})
    actor['id'] = created['user']['id']
    h.persist()
    # Assign only the dedicated new actor; never update existing members or roles.
    h.api(h.admin, 'POST', '/api/v1/tenants/' + str(h.args.tenant_id) + '/members', key='add-actor',
          json={'email': actor['email'], 'role': 'admin'})
    h.identity()
    empty = h.api(h.actor, 'GET', RECYCLE, params={'scope': 'mine', 'page_size': 20})['data']
    require(empty['total'] == 0 or h.run.get('trash_started'), 'DEDICATED_ACTOR_HAS_UNEXPECTED_HISTORY', 'BLOCKED')
    models = h.api(h.actor, 'GET', '/api/v1/models')['data']
    embedding = next((row['id'] for row in models if row['type'] == 'Embedding' and row['status'] == 'active'), None)
    summary = next((row['id'] for row in models if row['type'] == 'KnowledgeQA' and row['status'] == 'active'), None)
    require(embedding and summary, 'ACTIVE_EXISTING_MODELS_REQUIRED', 'BLOCKED')
    for fixture in h.run['fixtures']:
        index = str(fixture['index'])
        result = h.api(h.actor, 'POST', '/api/v1/knowledge-bases', key='kb-' + index,
                       json={'name': h.run['marker'] + '-' + index, 'type': 'document',
                             'embedding_model_id': embedding, 'summary_model_id': summary})
        fixture['id'] = result['data']['id']
        h.persist()
        for document in fixture['documents']:
            body = h.body(fixture, document)
            document['sha256'], document['size'] = digest(body), len(body)
            result = h.api(h.actor, 'POST', '/api/v1/knowledge-bases/' + fixture['id'] + '/knowledge/file',
                           key='upload-' + index + '-' + str(document['index']),
                           files={'file': (document['name'], io.BytesIO(body), 'text/markdown')})
            document['id'] = result['data']['id']
            h.persist()
        h.api(h.actor, 'POST', '/api/v1/knowledge/folder', key='folder-' + index,
              json={'kb_id': fixture['id'], 'knowledge_ids': [d['id'] for d in fixture['documents']],
                    'folder_path': fixture['folder']})
    require(len({d['id'] for _, d in h.documents()}) == 30 and
            len({f['id'] for f in h.run['fixtures']}) == 6, 'FIXTURE_IDENTITIES_NOT_INDEPENDENT')
    return status(h)


def status(h):
    require(not h.run.get('trash_started'), 'USE_VERIFY_PAGES_OR_RESTORE_FOR_TRASHED_COHORT', 'PARTIAL')
    deadline = time.monotonic() + h.args.wait_seconds
    while True:
        complete = h.ready()
        if complete == 30 or time.monotonic() >= deadline:
            return ('PASS' if complete == 30 else 'PARTIAL'), {'completed_documents': complete, 'expected_documents': 30}
        time.sleep(min(5, max(0, deadline - time.monotonic())))


def trash(h):
    require(not h.run.get('restore_started'), 'COHORT_ALREADY_ENTERED_RESTORE', 'BLOCKED')
    if not h.run.get('trash_started'):
        require(h.ready() == 30, 'WAIT_FOR_ALL_30_NORMAL_PARSES', 'PARTIAL')
        for fixture, document in h.documents():
            document['before_trash'] = h.original(document)
            require(document['before_trash'].get('file_hash'), 'SERVER_FILE_HASH_MISSING')
            require(digest(h.download(document)) == document['sha256'], 'BASELINE_FILE_BYTES_MISMATCH')
        h.run['trash_started'] = True
        h.persist()
    for fixture in h.run['fixtures']:
        selected = fixture['documents'][:4]
        key = 'trash-' + str(fixture['index'])
        if key not in h.run['writes']:
            for document in selected:
                current = h.original(document)
                require(current.get('parse_status') == 'completed' and
                        all(current.get(field) == document['before_trash'].get(field) for field in ORIGINAL),
                        'CURRENT_TRASH_PRECONDITION_CHANGED')
        result = h.api(h.actor, 'POST', '/api/v1/knowledge-assets/trash',
                       key=key,
                       json={'ids': [d['id'] for d in selected], 'knowledge_base_id': fixture['id'],
                             'operation_id': fixture['trash_operation'], 'reason': 'Synthetic pagination acceptance'})
        records = result['data']['records']
        require(len(records) == 4 and {r['knowledge_id'] for r in records} == {d['id'] for d in selected} and
                all(r['state'] == 'trashed' for r in records), 'TRASH_EXACT_FOUR_RESULT_MISMATCH')
        fixture['records'] = records
        h.persist()
        page = h.api(h.actor, 'GET', RECYCLE,
                     params={'scope': 'mine', 'knowledge_base_id': fixture['id'], 'page_size': 20})['data']
        require(page['total'] == 4 and {r['id'] for r in page['items']} == {r['record_id'] for r in records},
                'CURRENT_FOUR_RECORD_BATCH_NOT_RETAINED')
        sibling = fixture['documents'][4]
        require(digest(h.download(sibling)) == sibling['sha256'], 'UNTOUCHED_SIBLING_CHANGED')
    h.cohort()
    return 'PARTIAL', {'trashed_records': 24, 'untouched_siblings': 6,
                       'while_trashed_physical_hash': 'NOT_RUN', 'round_trip_hash_verification': 'NOT_RUN'}


def verify_pages(h, restored=False):
    expected = h.cohort()
    locations = {d['id']: f['id'] for f, d in h.documents()}
    snapshots = []
    for scope in ('mine', 'space'):
        sequences = []
        for _ in range(2):
            ordered = []
            for number in (1, 2):
                query = {'scope': scope, 'search': h.run['marker'], 'page': number, 'page_size': 20}
                page = h.api(h.actor, 'GET', RECYCLE, params=query)['data']
                items = page['items']
                require(page['total'] == (0 if restored else 24) and page['page'] == number and
                        page['page_size'] == 20 and len(items) == (0 if restored else (20 if number == 1 else 4)),
                        'PAGINATION_TOTAL_OR_SIZE_MISMATCH')
                for row in items:
                    require(row['id'] in expected and row['knowledge_id'] == expected[row['id']]['knowledge_id'] and
                            row['knowledge_base_id'] == locations[row['knowledge_id']] and
                            row['actor_id'] == h.run['actor']['id'] and row['tenant_id'] == h.args.tenant_id and
                            row['state'] == 'trashed' and row['can_restore'] and not row['metadata_redacted'],
                            'RECYCLE_ROW_OUTSIDE_EXACT_OWN_COHORT')
                ordered.extend(row['id'] for row in items)
                snapshots.append({'query': query, 'total': page['total'], 'item_count': len(items),
                                  'items': [{key: row[key] for key in ('id', 'knowledge_id', 'knowledge_base_id',
                                                                    'state', 'version', 'can_restore')} for row in items]})
            require(len(ordered) == len(set(ordered)) and set(ordered) == (set() if restored else set(expected)),
                    'PAGINATION_DUPLICATE_OR_MISSING_ID')
            sequences.append(ordered)
        require(sequences[0] == sequences[1], 'PAGINATION_CHANGED_BETWEEN_IDENTICAL_READS')
    if not restored:
        h.run['verified_pages'] = snapshots
        h.persist()
    return 'PASS', {'records': 0 if restored else 24, 'pages': snapshots, 'browser_page2': 'NOT_RUN'}


def restore(h):
    require(h.run.get('verified_pages'), 'VERIFY_PAGE_2_BEFORE_RESTORE', 'BLOCKED')
    expected = h.cohort()
    h.run['restore_started'] = True
    h.persist()
    result = h.api(h.actor, 'POST', '/api/v1/knowledge-assets/restore', key='restore-all-24',
                   json={'record_ids': sorted(expected), 'operation_id': h.run['restore_operation']})
    records = result['data']['records']
    require(len(records) == 24 and {r['record_id'] for r in records} == set(expected) and
            all(r['state'] == 'active' and r['knowledge_id'] == expected[r['record_id']]['knowledge_id'] for r in records),
            'RESTORE_EXACT_COHORT_RESULT_MISMATCH')
    for fixture, document in h.documents():
        current = h.original(document)
        require(all(current.get(key) == document['before_trash'].get(key) for key in ORIGINAL),
                'ORIGINAL_ID_KB_FOLDER_OR_FILE_METADATA_CHANGED')
        require(current['knowledge_base_id'] == fixture['id'] and current.get('folder_path') == fixture['folder'],
                'RESTORED_LOCATION_MISMATCH')
        require(digest(h.download(document)) == document['sha256'], 'RESTORED_OR_SIBLING_BYTES_MISMATCH')
    verify_pages(h, restored=True)
    h.run['restored'] = True
    h.persist()
    return 'PASS', {'restored_records': 24, 'records_remaining': 0, 'untouched_siblings': 6,
                    'round_trip_original_hashes': 'PASS', 'while_trashed_physical_hash': 'NOT_RUN',
                    'browser_page2': 'NOT_RUN'}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('phase', choices=PHASES)
    parser.add_argument('--source-sha', required=True)
    parser.add_argument('--tenant-id', type=int, required=True)
    parser.add_argument('--run-id', help='seed generates this once; all later phases require that same ID')
    parser.add_argument('--evidence-dir', type=Path, required=True, help='unique receipts outside the repository')
    parser.add_argument('--wait-seconds', type=int, default=0, help='bounded normal parse wait, 0..1800 seconds')
    args = parser.parse_args()
    if not re.fullmatch('[0-9a-f]{40}', args.source_sha):
        parser.error('full lowercase SHA required')
    if not args.run_id and args.phase == 'seed':
        args.run_id = uuid.uuid4().hex
    if not args.run_id or not re.fullmatch('[0-9a-f]{32}', args.run_id):
        parser.error('supply the seed run_id (32 lowercase hex characters)')
    if args.tenant_id < 1 or not 0 <= args.wait_seconds <= 1800:
        parser.error('positive tenant ID and wait-seconds in 0..1800 required')
    root = Path(__file__).resolve().parents[2]
    directory = args.evidence_dir.resolve()
    if directory == root or root in directory.parents:
        parser.error('public receipts must be outside the repository')
    directory.mkdir(parents=True, exist_ok=True)
    receipt = {'source_sha': args.source_sha, 'run_id': args.run_id, 'phase': args.phase,
               'status': 'NOT_RUN', 'browser_page2': 'NOT_RUN'}
    h, descriptor, lock = None, None, None
    try:
        # Lazy import: syntax/static checks never load crypto, credentials or API clients.
        import knowledge_asset_acceptance as shared
        lock = shared.PRIVATE.with_name(shared.PRIVATE.name + '.pagination.lock')
        try:
            descriptor = os.open(lock, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        except FileExistsError:
            raise Stop('BLOCKED', 'ANOTHER_PAGINATION_PROCESS_OR_STALE_LOCK_REQUIRES_REVIEW') from None
        encrypted = shared.PRIVATE.read_bytes()
        stored = json.loads(shared.crypto.crypt(encrypted, False))
        h = Harness(shared, args, stored, digest(encrypted))
        if args.phase == 'seed':
            outcome, facts = seed(h)
        else:
            h.identity()
            outcome, facts = {'status': status, 'trash': trash,
                              'verify-pages': verify_pages, 'restore': restore}[args.phase](h)
        receipt.update(facts, status=outcome)
    except Stop as exc:
        receipt.update(status=exc.status, code=exc.code)
        if h and exc.status in ('FAIL', 'BLOCKED'):
            h.run['stopped_for_review'] = True
            try:
                h.persist()
            except Exception:
                receipt['state_save'] = 'BLOCKED'
    except (Exception, KeyboardInterrupt) as exc:
        receipt.update(status='BLOCKED', code='LOCAL_OR_INTERRUPTED_' + type(exc).__name__)
        if h:
            h.run['stopped_for_review'] = True
            try:
                h.persist()
            except Exception:
                receipt['state_save'] = 'BLOCKED'
    finally:
        if h:
            receipt['actor_id'] = h.run.get('actor', {}).get('id')
            receipt['fixtures'] = [{'knowledge_base_id': f.get('id'),
                                    'knowledge_ids': [d.get('id') for d in f['documents']],
                                    'record_ids': [r['record_id'] for r in f.get('records', [])],
                                    'sha256': [d.get('sha256') for d in f['documents']]} for f in h.run['fixtures']]
        stamp = datetime.now(timezone.utc).strftime('%Y%m%dT%H%M%SZ')
        destination = directory / ('pagination-' + args.run_id + '-' + args.phase + '-' + stamp + '-' + uuid.uuid4().hex + '.json')
        try:
            with destination.open('x', encoding='utf8') as stream:
                json.dump(receipt, stream, indent=2)
                stream.write('\n')
        finally:
            if descriptor is not None:
                os.close(descriptor)
                lock.unlink()
    print(json.dumps(receipt))
    return 0 if receipt['status'] == 'PASS' else 2 if receipt['status'] in ('PARTIAL', 'NOT_RUN') else 1


if __name__ == '__main__':
    raise SystemExit(main())
