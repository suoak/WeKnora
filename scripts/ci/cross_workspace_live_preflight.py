"""Read-only preflight and prerequisite inventory for live cross-workspace Web QA.

Uses the pinned CurrentUser-DPAPI connector (`scripts/ci/office_test_remote.py`).
Performs zero host/container/database mutations and never reads or prints
credentials, API keys, passwords, container env, or application document data.
"""

from __future__ import annotations

import argparse
import json
from pathlib import Path
import shutil
import subprocess
import sys

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from cross_workspace_live_common import (  # noqa: E402
    DEFAULT_BASE_GO_IMAGE,
    DEFAULT_DOCREADER_IMAGE,
    DEFAULT_PG_IMAGE,
    DEFAULT_REDIS_IMAGE,
    DEFAULT_TASK_IMAGE,
    PRIOR_TASK_IMAGE,
    EXPECTED_REMOTE_HOST,
    EXPECTED_REMOTE_UID,
    PRIOR_GO_CACHE_SNAPSHOT,
    REMOTE_BUILDS_ROOT,
    REMOTE_HOST_ASSERT,
    REPO_ROOT,
    TASK_LABEL_KEY,
    TASK_LABEL_VALUE,
    connect,
    inspect_source_root,
    load_and_validate_model_bindings,
    remote_exec_json,
    utc_now_iso,
)

REMOTE_PREFLIGHT = REMOTE_HOST_ASSERT + r'''
import datetime, ipaddress, json, pathlib, shutil, subprocess, urllib.parse, urllib.request

def run(argv, data=None, timeout=20):
    p = subprocess.run(argv, input=data, capture_output=True, timeout=timeout)
    return p.returncode, p.stdout.decode('utf-8', 'replace'), p.stderr.decode('utf-8', 'replace')

disk = shutil.disk_usage('/mnt/sata0')
mem = dict(line.split(':', 1) for line in open('/proc/meminfo'))
builds_root = pathlib.Path(REMOTE_BUILDS_ROOT)
prior_cache = builds_root / PRIOR_GO_CACHE_SNAPSHOT / '.go-cache'
go_pkg_mod = pathlib.Path('/home/aqyfzx/go/pkg/mod')

required_images = [
    DEFAULT_PG_IMAGE,
    DEFAULT_REDIS_IMAGE,
    DEFAULT_TASK_IMAGE,
    PRIOR_TASK_IMAGE,
    DEFAULT_BASE_GO_IMAGE,
    DEFAULT_DOCREADER_IMAGE,
    'node:22-bookworm',
    'nginx:1.30.3-alpine',
]
image_inventory = {}
for ref in required_images:
    rc, out, _ = run(['docker', 'image', 'inspect', '--format', '{{.Id}}', ref], timeout=10)
    image_inventory[ref] = {'present': rc == 0, 'id': out.strip() if rc == 0 else None}

# Check active containers carrying our task label (safe fields only).
fmt = '{{.Names}}\t{{.Image}}\t{{.Status}}\t{{.Ports}}'
_, task_ps, _ = run(['docker', 'ps', '-a', '--filter', f'label={TASK_LABEL_KEY}={TASK_LABEL_VALUE}', '--format', fmt])
task_containers = [line for line in task_ps.splitlines() if line.strip()]

# Compute conflict-free /28 private subnet against ALL Docker networks and kernel routes.
_, net_ids_raw, _ = run(['docker', 'network', 'ls', '-q'])
used_v4 = []
net_ids = net_ids_raw.split()
if net_ids:
    rc_ni, out_ni, _ = run(['docker', 'network', 'inspect', *net_ids], timeout=25)
    if rc_ni == 0:
        for net in json.loads(out_ni):
            for cfg in (net.get('IPAM') or {}).get('Config') or []:
                sub = cfg.get('Subnet')
                if sub:
                    n = ipaddress.ip_network(sub, strict=False)
                    if n.version == 4:
                        used_v4.append(n)
rc_rt, out_rt, _ = run(['ip', '-j', 'route', 'show', 'table', 'all'], timeout=15)
if rc_rt == 0 and out_rt.strip():
    for r in json.loads(out_rt):
        dst = r.get('dst')
        if dst and dst != 'default':
            try:
                n = ipaddress.ip_network(dst, strict=False)
                if n.version == 4:
                    used_v4.append(n)
            except ValueError:
                pass

free_subnet = None
for third in range(224, 240):
    for fourth in range(0, 256, 16):
        cand = ipaddress.ip_network(f'10.254.{third}.{fourth}/28')
        if all(not cand.overlaps(u) for u in used_v4):
            free_subnet = str(cand)
            break
    if free_subnet:
        break

# Verify candidate loopback ports are free.
candidate_ports = [39880, 39881, 39882, 39883]
free_ports = {}
for port in candidate_ports:
    s = socket.socket()
    try:
        s.bind(('127.0.0.1', port))
        free_ports[str(port)] = True
    except OSError:
        free_ports[str(port)] = False
    finally:
        s.close()

# Safe localhost Ollama tag check (non-secret metadata only).
ollama = {'reachable': False}
try:
    with urllib.request.urlopen('http://127.0.0.1:11434/api/tags', timeout=2) as resp:
        payload = json.loads(resp.read(65536).decode('utf-8', 'replace'))
        ollama = {'reachable': True, 'models': [m.get('name') for m in payload.get('models', [])]}
except Exception as exc:
    ollama = {'reachable': False, 'error_type': type(exc).__name__}

# Optional read-only sanitized model catalog scan across running PG containers.
model_catalog_summary = None
if SCAN_TEST_PG_CATALOG:
    _, ps_all, _ = run(['docker', 'ps', '--format', '{{.Names}}\t{{.Image}}'])
    pg_names = [
        row.split('\t')[0]
        for row in ps_all.splitlines()
        if row.strip() and any(k in row.lower() for k in ('postgres', 'paradedb'))
    ]
    def psql_ro(cname, db, query):
        stmt = "BEGIN READ ONLY; SET LOCAL statement_timeout='10s'; " + query + "; ROLLBACK;\n"
        rc_q, out_q, _ = run(
            ['docker', 'exec', '-i', '-u', 'postgres', cname, 'psql', '-X', '-w', '-U', 'postgres', '-d', db, '-qAt', '-v', 'ON_ERROR_STOP=1'],
            data=stmt.encode(),
            timeout=15,
        )
        return rc_q, out_q.strip()

    sql = (
        "SELECT COALESCE(json_agg(row_to_json(m)), '[]'::json)::text FROM ("
        " SELECT type, source, name, status, is_builtin,"
        " COALESCE(parameters->>'provider', '') AS provider,"
        " COALESCE(parameters->>'interface_type', '') AS interface_type,"
        " COALESCE(parameters->>'base_url', '') AS raw_base_url,"
        " COALESCE(parameters->'embedding_parameters'->>'dimension', '') AS dimension,"
        " (COALESCE(parameters->>'api_key', '') <> '') AS has_api_key,"
        " COUNT(*) AS row_count"
        " FROM models WHERE deleted_at IS NULL"
        " GROUP BY 1,2,3,4,5,6,7,8,9,10"
        ") m"
    )
    unique_models = {}
    scanned_containers = {}
    for cname in pg_names:
        rc_db, out_db = psql_ro(
            cname,
            'postgres',
            "SELECT COALESCE(json_agg(datname ORDER BY datname), '[]'::json)::text FROM pg_database WHERE NOT datistemplate AND datallowconn",
        )
        if rc_db != 0:
            scanned_containers[cname] = {'databases_scanned': 0, 'error': 'db_list_unavailable'}
            continue
        dbs = [d for d in json.loads(out_db or '[]') if d != 'postgres']
        db_with_models = 0
        for db in dbs:
            rc_t, out_t = psql_ro(cname, db, "SELECT CASE WHEN to_regclass('public.models') IS NOT NULL THEN 'true' ELSE 'false' END")
            if rc_t != 0 or out_t != 'true':
                continue
            rc_m, out_m = psql_ro(cname, db, sql)
            if rc_m != 0:
                continue
            db_with_models += 1
            for row in json.loads(out_m or '[]'):
                raw_url = row.pop('raw_base_url', '')
                origin = ''
                if raw_url:
                    u = urllib.parse.urlsplit(raw_url)
                    if u.scheme and u.hostname:
                        origin = f"{u.scheme}://{u.hostname}" + (f":{u.port}" if u.port else "")
                    else:
                        origin = '<redacted>'
                key = (
                    row['type'],
                    row['source'],
                    row['name'],
                    row['provider'],
                    row['interface_type'],
                    origin,
                    row['dimension'],
                    bool(row['has_api_key']),
                    row['status'],
                )
                unique_models.setdefault(key, []).append(db)
        scanned_containers[cname] = {'databases_with_models_table': db_with_models}

    dedup_list = []
    for k in sorted(unique_models):
        dedup_list.append({
            'type': k[0],
            'source': k[1],
            'name': k[2],
            'provider': k[3],
            'interface_type': k[4],
            'endpoint_origin': k[5],
            'dimension': k[6],
            'has_api_key': k[7],
            'status': k[8],
            'db_count': len(unique_models[k]),
        })
    model_catalog_summary = {
        'read_only': True,
        'mutations_performed': False,
        'secrets_emitted': False,
        'containers': scanned_containers,
        'unique_active_models': dedup_list,
    }

_, docker_ver, _ = run(['docker', 'version', '--format', '{{.Server.Version}}'])
_, compose_ver, _ = run(['docker', 'compose', 'version', '--short'])
print(json.dumps({
    'checked_at_utc': datetime.datetime.now(datetime.timezone.utc).isoformat(),
    'host_verified': True,
    'hostname': socket.gethostname(),
    'euid': os.geteuid(),
    'cpu_count': os.cpu_count(),
    'disk_sata0_free_gib': round(disk.free / 1024**3, 2),
    'mem_available_gib': round(int(mem['MemAvailable'].split()[0]) / 1024**2, 2),
    'docker_version': docker_ver.strip(),
    'compose_version': compose_ver.strip(),
    'builds_root': REMOTE_BUILDS_ROOT,
    'builds_root_writable': os.access(builds_root, os.W_OK | os.X_OK),
    'prior_go_cache_exists': prior_cache.is_dir(),
    'prior_go_cache_writable': os.access(prior_cache, os.W_OK) if prior_cache.is_dir() else False,
    'go_pkg_mod_exists': go_pkg_mod.is_dir(),
    'image_inventory': image_inventory,
    'existing_task_containers': task_containers,
    'checked_ipv4_routes_and_networks': len(used_v4),
    'verified_free_subnet_28': free_subnet,
    'verified_free_loopback_ports': free_ports,
    'ollama_localhost': ollama,
    'existing_test_stack_model_catalog': model_catalog_summary,
}))
'''


def inspect_local_environment(source_root: Path) -> dict:
    edge_path = Path(r"C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe")
    chrome_path = Path(r"C:\Program Files\Google\Chrome\Application\chrome.exe")
    playwright_pkg = source_root / "frontend/node_modules/playwright"
    fallback_playwright = REPO_ROOT / "frontend/node_modules/playwright"
    node_exe = shutil.which("node")
    go_exe = shutil.which("go")
    node_ver = None
    if node_exe:
        try:
            node_ver = subprocess.check_output([node_exe, "--version"], text=True, timeout=10).strip()
        except Exception:
            pass
    return {
        "python_version": sys.version.split()[0],
        "node_available": bool(node_exe),
        "node_version": node_ver,
        "go_available": bool(go_exe),
        "playwright_in_source_root": playwright_pkg.is_dir(),
        "playwright_in_worktree": fallback_playwright.is_dir(),
        "edge_available": edge_path.is_file(),
        "chrome_available": chrome_path.is_file(),
    }


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", type=Path, required=True, help="Output JSON receipt path")
    parser.add_argument(
        "--source-root",
        type=Path,
        default=REPO_ROOT,
        help="Read-only source checkout to inspect for release gates and contract hashes",
    )
    parser.add_argument(
        "--model-config",
        type=Path,
        help="Optional private untracked model binding JSON to validate (no secrets emitted)",
    )
    parser.add_argument(
        "--scan-test-pg-catalog",
        action="store_true",
        help="Run strictly read-only sanitized model catalog projection on running test PG",
    )
    args = parser.parse_args()

    source_info = inspect_source_root(args.source_root)
    local_info = inspect_local_environment(args.source_root)

    model_binding_check: dict = {"config_loaded": False}
    if args.model_config is not None:
        try:
            _, summary = load_and_validate_model_bindings(args.model_config)
            model_binding_check = summary
        except Exception as exc:
            model_binding_check = {"config_loaded": False, "validation_error": str(exc)}

    preamble = (
        f"REMOTE_BUILDS_ROOT = {REMOTE_BUILDS_ROOT!r}\n"
        f"PRIOR_GO_CACHE_SNAPSHOT = {PRIOR_GO_CACHE_SNAPSHOT!r}\n"
        f"DEFAULT_PG_IMAGE = {DEFAULT_PG_IMAGE!r}\n"
        f"DEFAULT_REDIS_IMAGE = {DEFAULT_REDIS_IMAGE!r}\n"
        f"DEFAULT_TASK_IMAGE = {DEFAULT_TASK_IMAGE!r}\n"
        f"PRIOR_TASK_IMAGE = {PRIOR_TASK_IMAGE!r}\n"
        f"DEFAULT_BASE_GO_IMAGE = {DEFAULT_BASE_GO_IMAGE!r}\n"
        f"DEFAULT_DOCREADER_IMAGE = {DEFAULT_DOCREADER_IMAGE!r}\n"
        f"TASK_LABEL_KEY = {TASK_LABEL_KEY!r}\n"
        f"TASK_LABEL_VALUE = {TASK_LABEL_VALUE!r}\n"
        f"SCAN_TEST_PG_CATALOG = {bool(args.scan_test_pg_catalog)!r}\n"
    )
    with connect() as client:
        remote_info = remote_exec_json(client, preamble + REMOTE_PREFLIGHT, timeout=90)

    # Derive exact readiness blockers without claiming unrun acceptance passed.
    blockers = []
    if not source_info.get("backend_knowledge_scope_present"):
        blockers.append(
            "Backend637 (internal/handler/session/knowledge_scope.go, catalog endpoint, "
            "and scoped retrieval wiring) is not yet integrated into inspected source root"
        )
    elif source_info.get("scoped_retrieval_wired") == "env_gated_default_off":
        blockers.append(
            "Startup rollout gate KNOWHUB_WEB_KNOWLEDGE_SCOPE_ENABLED defaults to off "
            "(enable only in isolated test app after Root coordination)"
        )
    elif source_info.get("scoped_retrieval_wired") is not True:
        blockers.append(
            "scopedRetrievalWired is false in inspected source root "
            "(HTTP cross-workspace QA fails closed with 503 until Root activates)"
        )
    if not remote_info.get("verified_free_subnet_28"):
        blockers.append("No free /28 subnet found in 10.254.224.0/20 on test host")
    if not all(remote_info.get("verified_free_loopback_ports", {}).values()):
        blockers.append("One or more candidate loopback ports (39880-39883) are occupied")
    if not model_binding_check.get("config_loaded"):
        emb_routes = []
        cat = remote_info.get("existing_test_stack_model_catalog") or {}
        for item in cat.get("unique_active_models", []):
            if item.get("type") == "Embedding" and item.get("has_api_key") and item.get("status") == "active":
                emb_routes.append(f"{item.get('name')}(dim={item.get('dimension')})")
        if len(set(emb_routes)) < 2:
            blockers.append(
                "Private model binding config not supplied yet, and existing test PG catalog "
                f"contains only {len(set(emb_routes))} active real embedding route(s) ({emb_routes}); "
                "need 2 distinct real embedding routes (compatible A/B + incompatible C)"
            )
        else:
            blockers.append("Private model binding config not supplied yet")
    blockers.append(
        "Candidate app and frontend images must be built and activated only after Root coordination"
    )

    receipt = {
        "schema_version": "cross-workspace-live-preflight.v1",
        "generated_at_utc": utc_now_iso(),
        "read_only": True,
        "live_backend_acceptance": False,
        "acceptance_status": "NOT_RUN",
        "source": source_info,
        "local": local_info,
        "remote": remote_info,
        "model_binding_validation": model_binding_check,
        "remaining_gates_and_blockers": blockers,
    }
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(receipt, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
    print(json.dumps({
        "status": "PREFLIGHT_OK",
        "output": str(args.output),
        "host": f"{EXPECTED_REMOTE_HOST} (uid {EXPECTED_REMOTE_UID})",
        "scoped_retrieval_wired": source_info.get("scoped_retrieval_wired"),
        "verified_free_subnet_28": remote_info.get("verified_free_subnet_28"),
        "blockers_count": len(blockers),
    }, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
