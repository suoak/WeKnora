"""Pure closed output validation and one-session collection."""
import time, json, re
from query_plan import ENUMS, UNKNOWN, QUERY_NAMES

class DiagnosticStop(Exception):
    pass
CLOSED_REASONS = frozenset(('ROW_COUNT', 'PROJECTION', 'COUNT', 'BOOLEAN', 'ENUM_LIST', 'ENUM', 'CAP_OR_DUPLICATE', 'SCOPE_OR_SCHEMA_DRIFT', 'INVALID_TIME_METADATA', 'PLAN', 'KNOWN_RUNTIME_CONFLICT', 'DEADLINE', 'OUTPUT_LIMIT'))

def check(ok, reason):
    if not ok:
        raise DiagnosticStop(reason)

def check_row(rows, q):
    check(isinstance(rows, list) and len(rows) == 1, 'ROW_COUNT')
    r = rows[0]
    check(isinstance(r, dict) and set(r) == set(q['columns']), 'PROJECTION')
    for (k, t) in q['columns'].items():
        v = r[k]
        if t == 'int':
            check(type(v) is int and 0 <= v <= 1000000000, 'COUNT')
        elif t == 'bool':
            check(type(v) is bool, 'BOOLEAN')
        elif t in ('phases', 'errors'):
            check(isinstance(v, list) and len(v) <= 16 and all((type(x) is str and x in ENUMS[t] for x in v)) and (len(v) == len(set(v))), 'ENUM_LIST')
        else:
            check(type(v) is str and v in ENUMS[t], 'ENUM')
    check(not r.get('cap_exceeded', False), 'CAP_OR_DUPLICATE')
    if q['name'] == 'identity_gate':
        check(r['identity_matches'] and r['schema_clean'], 'SCOPE_OR_SCHEMA_DRIFT')
    check(r.get('retry_time_class') != 'INVALID', 'INVALID_TIME_METADATA')
    return r

def collect(driver, catalog, begin, sets, validate_access, validate_runtime, clock=time, budget=60):
    start = clock.monotonic()
    deadline = start + min(float(budget), 60)
    success = False
    position = 0
    stage = 'PREFLIGHT'
    out = {'status': 'stopped', 'source_results': [], 'remaining': [1, 2, 3, 4], 'queries_completed': 0, 'reads_started': 0, 'recovery_authorized': False, 'replay_authorized': False, 'unknowns': list(UNKNOWN), 'server_cancellation': 'not_required'}
    try:
        check(0 < budget <= 60 and catalog['format'] == 'INCREMENT_V3' and (catalog['select_count'] == 20) and (len(catalog['plans']) == 4), 'PLAN')
        for (i, p) in enumerate(catalog['plans'], 1):
            check(p['position'] == i and [q['name'] for q in p['queries']] == list(QUERY_NAMES), 'PLAN')
            for q in p['queries']:
                check(q['sql'].startswith('SELECT COALESCE(json_agg(row_to_json(r))') and q['sql'].count(';') == 1 and (not re.search('\\b(INSERT|UPDATE|DELETE|COPY|CALL|CREATE|ALTER|DROP|GRANT|EXECUTE|pg_sleep|dblink|lo_import)\\b', q['sql'], re.I)), 'PLAN')
        validate_access(driver.access)
        runtime = driver.runtime(deadline)
        validate_runtime(runtime)
        check(runtime.get('paid_call_safety') not in ('KNOWN_UNRESOLVED_CALL', 'KNOWN_CONFLICT') and runtime.get('active_lease') is not True, 'KNOWN_RUNTIME_CONFLICT')
        driver.open(deadline)
        driver.execute(begin, deadline)
        for s in sets:
            driver.execute(s, deadline)
        for p in catalog['plans']:
            position = p['position']
            out['reads_started'] += 1
            driver.start_source()
            source = {'position': position, 'status': 'observed', 'observations': {}}
            for q in p['queries']:
                stage = q['name']
                check(clock.monotonic() < deadline, 'DEADLINE')
                row = check_row(driver.query(q['sql'], deadline), q)
                source['observations'][stage] = row
                out['queries_completed'] += 1
            out['source_results'].append(source)
            out['remaining'].pop(0)
            check(len(json.dumps(out).encode('utf-8', 'strict')) <= 65536, 'OUTPUT_LIMIT')
        driver.execute('COMMIT;', deadline)
        driver.finish(deadline)
        check(clock.monotonic() < deadline, 'DEADLINE')
        out['status'] = 'observed'
        success = True
    except Exception as e:
        out['reason'] = str(e) if isinstance(e, DiagnosticStop) and str(e) in CLOSED_REASONS else 'CLIENT_OR_FRAMEWORK_FAILURE'
        out['failure_position'] = position
        out['failure_query_class'] = stage
        out['server_cancellation'] = 'UNKNOWN_no_server_completion_attestation'
    finally:
        if hasattr(driver, 'diagnostic_snapshot'):
            out['client_diagnostics'] = driver.diagnostic_snapshot()
        driver.close(success)
    out['elapsed_seconds'] = clock.monotonic() - start
    return out
