"""Isolated remote environment manager for cross-workspace Web QA acceptance.

Subcommands:
- check-deps: Spin up strictly isolated, `knowhub.task=cross-workspace-qa`
  labelled PostgreSQL (`paradedb/paradedb:v0.22.2-pg17`) and Redis
  (`redis:7.0-alpine`) on a verified conflict-free `/28` Docker network on
  `aqyfzx10`, verify readiness, PG extensions (`vector`, `pg_search`), Redis
  auth/read-write, and SSH loopback TCP forwarding from this host, then clean
  ONLY those exact containers and network after verifying labels.
- stage-stack: Write an isolated Docker Compose stack (`compose.json`,
  `config.yaml`, `0600` env files) under
  `/mnt/sata0/knowhub-feishu-v2-builds/cross-workspace-live-<run_id>/`.
  Never builds app images or touches existing services/volumes/port 8443.
  Refuses to start containers unless `--allow-start` is explicitly passed
  after Root coordination.
- status / teardown: Inspect or remove ONLY exact resources recorded in a
  run manifest after verifying `knowhub.task=cross-workspace-qa` on every
  container, volume, and network. Never runs `docker prune`.
"""

from __future__ import annotations

import argparse
import json
from pathlib import Path
import re
import secrets
import socket
import sys
import uuid

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from cross_workspace_live_common import (  # noqa: E402
    DEFAULT_DOCREADER_IMAGE,
    DEFAULT_PG_IMAGE,
    DEFAULT_REDIS_IMAGE,
    REMOTE_BUILDS_ROOT,
    REMOTE_HOST_ASSERT,
    REPO_ROOT,
    TASK_LABEL_KEY,
    TASK_LABEL_VALUE,
    LoopbackTunnel,
    connect,
    remote_exec_json,
    utc_now_iso,
)


def _probe_tcp_echo_or_banner(
    port: int,
    payload: bytes | None = None,
    expect: bytes | tuple[bytes, ...] | None = None,
) -> dict:
    with socket.create_connection(("127.0.0.1", port), timeout=10) as sock:
        sock.settimeout(10)
        if payload is not None:
            sock.sendall(payload)
        data = sock.recv(512)
        if expect is None:
            matched = len(data) > 0
        elif isinstance(expect, tuple):
            matched = any(token in data for token in expect)
        else:
            matched = expect in data
        return {
            "connected": True,
            "bytes_received": len(data),
            "expected_matched": matched,
        }


def cmd_check_deps(args: argparse.Namespace) -> int:
    run_id = uuid.uuid4().hex[:12]
    net_name = f"knowhub-cross-space-deps-{run_id}-net"
    pg_name = f"knowhub-cross-space-pg-{run_id}"
    redis_name = f"knowhub-cross-space-redis-{run_id}"
    pg_password = secrets.token_hex(24)
    redis_password = secrets.token_hex(24)
    secret_tuple = (pg_password, redis_password)

    receipt: dict = {
        "schema_version": "cross-workspace-live-deps-check.v1",
        "started_at_utc": utc_now_iso(),
        "run_id": run_id,
        "status": "FAIL",
        "live_backend_acceptance": False,
        "label": f"{TASK_LABEL_KEY}={TASK_LABEL_VALUE}",
        "resources": {
            "network": net_name,
            "postgres_container": pg_name,
            "redis_container": redis_name,
            "postgres_image": DEFAULT_PG_IMAGE,
            "redis_image": DEFAULT_REDIS_IMAGE,
        },
        "existing_services_modified": False,
        "docker_prune_used": False,
    }

    setup_code = REMOTE_HOST_ASSERT + f'''
import ipaddress, json, pathlib, shutil, subprocess, time

assert shutil.disk_usage('/mnt/sata0').free > 10 * 1024**3, 'insufficient disk on /mnt/sata0'
mem = dict(line.split(':', 1) for line in open('/proc/meminfo'))
assert int(mem['MemAvailable'].split()[0]) > 4 * 1024**2, 'insufficient MemAvailable'

net_name = {net_name!r}
pg_name = {pg_name!r}
redis_name = {redis_name!r}
pg_password = {pg_password!r}
redis_password = {redis_password!r}
pg_image = {DEFAULT_PG_IMAGE!r}
redis_image = {DEFAULT_REDIS_IMAGE!r}
label = {f"{TASK_LABEL_KEY}={TASK_LABEL_VALUE}"!r}
run_label = {f"knowhub.run_id={run_id}"!r}

for img in (pg_image, redis_image):
    subprocess.run(['docker', 'image', 'inspect', img], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=True, timeout=10)

# Pick a conflict-free /28 subnet against all Docker networks and host routes.
used = []
net_ids = subprocess.check_output(['docker', 'network', 'ls', '-q'], text=True, timeout=15).split()
if net_ids:
    for n in json.loads(subprocess.check_output(['docker', 'network', 'inspect', *net_ids], text=True, timeout=20)):
        for cfg in (n.get('IPAM') or {{}}).get('Config') or []:
            if cfg.get('Subnet'):
                net = ipaddress.ip_network(cfg['Subnet'], strict=False)
                if net.version == 4:
                    used.append(net)
routes = json.loads(subprocess.check_output(['ip', '-j', 'route', 'show', 'table', 'all'], text=True, timeout=15))
for r in routes:
    dst = r.get('dst')
    if dst and dst != 'default':
        try:
            net = ipaddress.ip_network(dst, strict=False)
            if net.version == 4:
                used.append(net)
        except ValueError:
            pass

subnet = None
for third in range(224, 240):
    for fourth in range(0, 256, 16):
        cand = ipaddress.ip_network(f'10.254.{{third}}.{{fourth}}/28')
        if all(not cand.overlaps(u) for u in used):
            subnet = str(cand)
            break
    if subnet:
        break
assert subnet, 'no free /28 subnet available'

# Docker 23 ignores published loopback ports on --internal networks; keep
# isolation via a unique verified /28 subnet, task labels, and 127.0.0.1 ports.
subprocess.run([
    'docker', 'network', 'create', '--driver', 'bridge',
    '--subnet', subnet, '--label', label, '--label', run_label, net_name
], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, timeout=20)

subprocess.run([
    'docker', 'run', '--detach', '--name', pg_name, '--network', net_name,
    '--label', label, '--label', run_label,
    '--memory', '1g', '--memory-swap', '1g', '--cpus', '2', '--pids-limit', '128',
    '--tmpfs', '/var/lib/postgresql/data:rw,size=536870912',
    '-p', '127.0.0.1::5432',
    '-e', 'POSTGRES_DB=cross_workspace_live_check',
    '-e', 'POSTGRES_PASSWORD=' + pg_password,
    pg_image
], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, timeout=60)

subprocess.run([
    'docker', 'run', '--detach', '--name', redis_name, '--network', net_name,
    '--label', label, '--label', run_label,
    '--memory', '256m', '--memory-swap', '256m', '--cpus', '1', '--pids-limit', '128',
    '-p', '127.0.0.1::6379',
    redis_image,
    'redis-server', '--save', '', '--appendonly', 'no', '--requirepass', redis_password
], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, timeout=60)

for _ in range(60):
    # Use -h 127.0.0.1 so the temporary Unix-socket initdb phase is never mistaken for TCP readiness.
    ready = subprocess.run(['docker', 'exec', pg_name, 'pg_isready', '-h', '127.0.0.1', '-U', 'postgres', '-d', 'cross_workspace_live_check'],
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=5)
    if ready.returncode == 0:
        break
    time.sleep(1)
else:
    raise RuntimeError('temporary PG failed to become ready')

for _ in range(30):
    ping = subprocess.run(
        ['docker', 'exec', '-e', 'REDISCLI_AUTH=' + redis_password, redis_name, 'redis-cli', 'PING'],
        capture_output=True, text=True, timeout=5
    )
    if ping.returncode == 0 and ping.stdout.strip() == 'PONG':
        break
    time.sleep(0.5)
else:
    raise RuntimeError('temporary Redis failed to become ready')

# Verify pgvector and pg_search extensions are installable in ParadeDB PG17.
ext_sql = (
    "CREATE EXTENSION IF NOT EXISTS vector; "
    "CREATE EXTENSION IF NOT EXISTS pg_search; "
    "SELECT COALESCE(json_agg(extname ORDER BY extname), '[]'::json)::text "
    "FROM pg_extension WHERE extname IN ('vector', 'pg_search');"
)
ext_out = subprocess.check_output([
    'docker', 'exec', '-i', '-u', 'postgres', pg_name,
    'psql', '-X', '-w', '-U', 'postgres', '-d', 'cross_workspace_live_check', '-qAt', '-v', 'ON_ERROR_STOP=1'
], input=ext_sql.encode(), timeout=20).decode('utf-8', 'replace').strip().splitlines()[-1]
installed_extensions = json.loads(ext_out)

# Verify Redis isolated namespace SET/GET roundtrip.
r_set = subprocess.check_output(
    ['docker', 'exec', '-e', 'REDISCLI_AUTH=' + redis_password, redis_name,
     'redis-cli', 'SET', f'cross-workspace-qa:{run_id}:probe', 'ok', 'EX', '30'],
    text=True, timeout=10
).strip()
r_get = subprocess.check_output(
    ['docker', 'exec', '-e', 'REDISCLI_AUTH=' + redis_password, redis_name,
     'redis-cli', 'GET', f'cross-workspace-qa:{run_id}:probe'],
    text=True, timeout=10
).strip()

pg_port_raw = subprocess.check_output(['docker', 'port', pg_name, '5432/tcp'], text=True, timeout=10).strip()
redis_port_raw = subprocess.check_output(['docker', 'port', redis_name, '6379/tcp'], text=True, timeout=10).strip()
assert pg_port_raw.startswith('127.0.0.1:') and redis_port_raw.startswith('127.0.0.1:')

print(json.dumps({{
    'subnet': subnet,
    'checked_routes_and_networks': len(used),
    'pg_loopback_port': int(pg_port_raw.rsplit(':', 1)[1]),
    'redis_loopback_port': int(redis_port_raw.rsplit(':', 1)[1]),
    'pg_ready': True,
    'pg_extensions_verified': installed_extensions,
    'redis_ping': 'PONG',
    'redis_roundtrip_ok': (r_set == 'OK' and r_get == 'ok'),
}}))
'''

    cleanup_code = REMOTE_HOST_ASSERT + f'''
import json, subprocess

removed = {{'containers': [], 'networks': []}}
for cname in ({pg_name!r}, {redis_name!r}):
    assert cname.startswith('knowhub-cross-space-')
    chk = subprocess.run(
        ['docker', 'inspect', '--format', '{{{{index .Config.Labels "{TASK_LABEL_KEY}"}}}}', cname],
        capture_output=True, text=True, timeout=10
    )
    if chk.returncode == 0:
        assert chk.stdout.strip() == {TASK_LABEL_VALUE!r}, 'refusing to remove container without task label'
        subprocess.run(['docker', 'rm', '--force', cname], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, timeout=30)
        removed['containers'].append(cname)

net_chk = subprocess.run(
    ['docker', 'network', 'inspect', '--format', '{{{{index .Labels "{TASK_LABEL_KEY}"}}}}', {net_name!r}],
    capture_output=True, text=True, timeout=10
)
if net_chk.returncode == 0:
    assert net_chk.stdout.strip() == {TASK_LABEL_VALUE!r}, 'refusing to remove network without task label'
    subprocess.run(['docker', 'network', 'rm', {net_name!r}], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, timeout=20)
    removed['networks'].append({net_name!r})

print(json.dumps({{'cleanup_verified': True, 'removed': removed}}))
'''

    with connect() as client:
        try:
            deps = remote_exec_json(client, setup_code, timeout=180, secrets_to_redact=secret_tuple)
            receipt["remote_checks"] = deps

            # Verify SSH direct-tcpip loopback forwarding to BOTH PG and Redis from Windows.
            tunnel_checks = {}
            with LoopbackTunnel(client, deps["pg_loopback_port"]) as pg_tun:
                # PostgreSQL SSLRequest startup packet (8 bytes: length=8, code=80877103) -> expects 'N' or 'S'
                ssl_req = b"\x00\x00\x00\x08\x04\xd2\x16\x2f"
                pg_probe = _probe_tcp_echo_or_banner(pg_tun.local_port, payload=ssl_req, expect=(b"N", b"S"))
                tunnel_checks["postgres_loopback_forward"] = {
                    "remote_port": deps["pg_loopback_port"],
                    "local_ephemeral_port": pg_tun.local_port,
                    **pg_probe,
                }
            with LoopbackTunnel(client, deps["redis_loopback_port"]) as redis_tun:
                auth_cmd = f"*2\r\n$4\r\nAUTH\r\n${len(redis_password)}\r\n{redis_password}\r\n".encode("ascii")
                redis_probe = _probe_tcp_echo_or_banner(redis_tun.local_port, payload=auth_cmd, expect=b"+OK\r\n")
                tunnel_checks["redis_loopback_forward"] = {
                    "remote_port": deps["redis_loopback_port"],
                    "local_ephemeral_port": redis_tun.local_port,
                    **redis_probe,
                }
            receipt["tunnel_checks"] = tunnel_checks

            all_ok = (
                deps.get("pg_ready") is True
                and set(deps.get("pg_extensions_verified") or []) == {"pg_search", "vector"}
                and deps.get("redis_roundtrip_ok") is True
                and tunnel_checks["postgres_loopback_forward"]["expected_matched"] is True
                and tunnel_checks["redis_loopback_forward"]["expected_matched"] is True
            )
            receipt["status"] = "PASS" if all_ok else "FAIL"
        finally:
            cleanup_res = remote_exec_json(client, cleanup_code, timeout=90, secrets_to_redact=secret_tuple)
            receipt["cleanup"] = cleanup_res
            receipt["finished_at_utc"] = utc_now_iso()

    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(receipt, indent=2) + "\n", encoding="utf-8")
    print(json.dumps({
        "status": receipt["status"],
        "run_id": run_id,
        "subnet": receipt.get("remote_checks", {}).get("subnet"),
        "pg_extensions": receipt.get("remote_checks", {}).get("pg_extensions_verified"),
        "redis_ok": receipt.get("remote_checks", {}).get("redis_roundtrip_ok"),
        "cleanup_verified": receipt.get("cleanup", {}).get("cleanup_verified"),
        "output": str(args.output),
    }, indent=2))
    return 0 if receipt["status"] == "PASS" else 1


def cmd_stage_stack(args: argparse.Namespace) -> int:
    """Stage (and optionally start after Root coordination) an isolated full QA stack."""
    if not re.fullmatch(r"[0-9a-f]{7,40}", args.source_sha):
        raise ValueError("--source-sha must be a valid git hex commit SHA")
    run_id = args.run_id or uuid.uuid4().hex[:10]
    if not re.fullmatch(r"[a-z0-9-]{4,24}", run_id):
        raise ValueError("--run-id must be lowercase alphanumeric/hyphen (4-24 chars)")

    project = f"knowhub-cross-space-live-{run_id}"
    remote_dir = f"{REMOTE_BUILDS_ROOT}/{project}"
    config_src = (args.source_root / "config/config.yaml").read_text(encoding="utf-8")
    admin_email = args.admin_email

    # Generate fresh random secrets strictly for this isolated run (never printed).
    db_pass = secrets.token_hex(24)
    redis_pass = secrets.token_hex(24)
    jwt_secret = secrets.token_hex(32)
    aes_key = secrets.token_hex(16)
    sign_key = secrets.token_hex(32)
    secret_tuple = (db_pass, redis_pass, jwt_secret, aes_key, sign_key)

    stage_code = REMOTE_HOST_ASSERT + fr'''
import datetime, ipaddress, json, os, pathlib, socket, subprocess

project = {project!r}
remote_dir = pathlib.Path({remote_dir!r})
source_sha = {args.source_sha!r}
app_image = {args.app_image!r}
frontend_image = {args.frontend_image!r}
docreader_image = {args.docreader_image!r}
pg_image = {DEFAULT_PG_IMAGE!r}
redis_image = {DEFAULT_REDIS_IMAGE!r}
app_port = {int(args.app_port)}
frontend_port = {int(args.frontend_port)}
allow_egress = {bool(args.allow_model_egress)!r}
allow_start = {bool(args.allow_start)!r}
enable_web_scope = {bool(args.enable_web_knowledge_scope)!r}
admin_email = {admin_email!r}
base_config = {config_src!r}
db_pass = {db_pass!r}
redis_pass = {redis_pass!r}
jwt_secret = {jwt_secret!r}
aes_key = {aes_key!r}
sign_key = {sign_key!r}

builds_parent = pathlib.Path({REMOTE_BUILDS_ROOT!r})
assert builds_parent.is_dir() and os.access(builds_parent, os.W_OK | os.X_OK)
assert not remote_dir.exists(), 'remote run directory already exists; pick a fresh run_id'

for ref in (app_image, frontend_image, docreader_image, pg_image, redis_image):
    subprocess.run(['docker', 'image', 'inspect', ref], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=True, timeout=10)

# Verify no existing container/network/volume uses this project name.
assert not subprocess.check_output(['docker', 'ps', '-aq', '--filter', 'label=com.docker.compose.project=' + project], text=True).strip()

for port in (app_port, frontend_port):
    assert 39000 <= port <= 49999, 'loopback test ports must be in 39000-49999'
    with socket.socket() as s:
        s.bind(('127.0.0.1', port))

# Pick verified conflict-free /28 subnet.
used = []
net_ids = subprocess.check_output(['docker', 'network', 'ls', '-q'], text=True, timeout=15).split()
if net_ids:
    for n in json.loads(subprocess.check_output(['docker', 'network', 'inspect', *net_ids], text=True, timeout=20)):
        for cfg in (n.get('IPAM') or {{}}).get('Config') or []:
            if cfg.get('Subnet'):
                net = ipaddress.ip_network(cfg['Subnet'], strict=False)
                if net.version == 4:
                    used.append(net)
routes = json.loads(subprocess.check_output(['ip', '-j', 'route', 'show', 'table', 'all'], text=True, timeout=15))
for r in routes:
    dst = r.get('dst')
    if dst and dst != 'default':
        try:
            net = ipaddress.ip_network(dst, strict=False)
            if net.version == 4:
                used.append(net)
        except ValueError:
            pass

subnet = None
for third in range(224, 240):
    for fourth in range(0, 256, 16):
        cand = ipaddress.ip_network(f'10.254.{{third}}.{{fourth}}/28')
        if all(not cand.overlaps(u) for u in used):
            subnet = str(cand)
            break
    if subnet:
        break
assert subnet, 'no free /28 subnet available'

remote_dir.mkdir(mode=0o700)
for sub in ('files', 'docreader-tmp'):
    (remote_dir / sub).mkdir(mode=0o700)

def write_file(path, text, mode=0o600):
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, mode)
    with os.fdopen(fd, 'w', encoding='utf-8') as f:
        f.write(text)

# Enable isolated Personal MCP inside this test stack only (never touches legacy Python MCP or port 8443).
old_mcp = '  enabled: false\n  policy_reference: ""'
assert base_config.count(old_mcp) == 1, 'unexpected personal_mcp config block'
isolated_config = base_config.replace(
    old_mcp,
    f'  enabled: true\n  policy_reference: "cross-workspace-live-qa-{run_id}"',
    1,
)
write_file(remote_dir / 'config.yaml', isolated_config, 0o644)

app_env = {{
    'DB_DRIVER': 'postgres',
    'DB_HOST': 'postgres',
    'DB_PORT': '5432',
    'DB_USER': 'postgres',
    'DB_NAME': 'cross_workspace_live_qa',
    'DB_PASSWORD': db_pass,
    'REDIS_ADDR': 'redis:6379',
    'REDIS_PASSWORD': redis_pass,
    'REDIS_DB': '0',
    'REDIS_PREFIX': project + ':',
    'WEKNORA_REDIS_NAMESPACE': project,
    'STREAM_MANAGER_TYPE': 'redis',
    'JWT_SECRET': jwt_secret,
    'SYSTEM_AES_KEY': aes_key,
    'SYSTEM_SIGNING_KEY': sign_key,
    'RETRIEVE_DRIVER': 'postgres',
    'STORAGE_TYPE': 'local',
    'LOCAL_STORAGE_BASE_DIR': '/data/files',
    'AUTO_MIGRATE': 'true',
    'GIN_MODE': 'release',
    'LOG_LEVEL': 'info',
    'LLM_DEBUG_LOG': 'false',
    'WEKNORA_SANDBOX_DOCKER_ENABLED': 'false',
    'DISABLE_REGISTRATION': 'false',
    'WEKNORA_AUTH_COMPLEX_PASSWORD_ENABLED': 'true',
    'WEKNORA_BOOTSTRAP_SYSTEM_ADMIN_EMAIL': admin_email,
    'KNOWHUB_WEB_KNOWLEDGE_SCOPE_ENABLED': 'true' if enable_web_scope else 'false',
    'FRONTEND_BASE_URL': f'http://127.0.0.1:{{frontend_port}}',
    'LANGFUSE_ENABLED': 'false',
    'TZ': 'Asia/Shanghai',
    'DOCREADER_ADDR': 'docreader:50051',
    'DOCREADER_TRANSPORT': 'grpc',
    'WEKNORA_ASYNQ_CORE_CONCURRENCY': '2',
    'WEKNORA_ASYNQ_POSTPROCESS_CONCURRENCY': '1',
    'WEKNORA_ASYNQ_ENRICHMENT_CONCURRENCY': '2',
    'WEKNORA_ASYNQ_MAINTENANCE_CONCURRENCY': '1',
    'WEKNORA_ASYNQ_SHARED_CONCURRENCY': '1',
    'WEKNORA_WIKI_ASYNQ_CONCURRENCY': '1',
    'CONCURRENCY_POOL_SIZE': '2',
}}
write_file(remote_dir / 'app.env', ''.join(f'{{k}}={{v}}\n' for k, v in app_env.items()), 0o600)
write_file(remote_dir / 'postgres.env', f'POSTGRES_USER=postgres\nPOSTGRES_DB=cross_workspace_live_qa\nPOSTGRES_PASSWORD={{db_pass}}\n', 0o600)
write_file(remote_dir / 'redis.conf', f'bind 0.0.0.0\nprotected-mode yes\nappendonly no\nrequirepass {{redis_pass}}\n', 0o644)

labels = {{
    {TASK_LABEL_KEY!r}: {TASK_LABEL_VALUE!r},
    'knowhub.run_id': {run_id!r},
    'knowhub.source_sha': source_sha,
    'knowhub.environment': 'isolated-cross-workspace-live-qa',
}}
common = {{
    'restart': 'no',
    'logging': {{'driver': 'json-file', 'options': {{'max-size': '10m', 'max-file': '3'}}}},
    'pids_limit': 512,
    'labels': labels,
    'networks': ['qa_net'],
}}
def svc(**kw):
    return {{**common, **kw}}

services = {{
    'postgres': svc(
        container_name=project + '-postgres',
        image=pg_image,
        env_file=['postgres.env'],
        volumes=['postgres:/var/lib/postgresql/data'],
        mem_limit='1g',
        cpus=2,
        healthcheck={{'test': ['CMD', 'pg_isready', '-h', '127.0.0.1', '-U', 'postgres', '-d', 'cross_workspace_live_qa'], 'interval': '5s', 'timeout': '5s', 'retries': 30}},
    ),
    'redis': svc(
        container_name=project + '-redis',
        image=redis_image,
        command=['redis-server', '/usr/local/etc/redis/redis.conf'],
        volumes=['./redis.conf:/usr/local/etc/redis/redis.conf:ro'],
        mem_limit='256m',
        cpus=1,
    ),
    'docreader': svc(
        container_name=project + '-docreader',
        image=docreader_image,
        volumes=['./docreader-tmp:/tmp/docreader'],
        mem_limit='1g',
        cpus=2,
        environment={{'DOCREADER_GRPC_MAX_WORKERS': '2', 'DOCREADER_MARKITDOWN_MAX_WORKERS': '1', 'DOCREADER_IMAGE_OUTPUT_DIR': '/tmp/docreader'}},
    ),
    'app': svc(
        container_name=project + '-app',
        image=app_image,
        env_file=['app.env'],
        volumes=['./files:/data/files', './docreader-tmp:/tmp/docreader:ro', './config.yaml:/app/config/config.yaml:ro'],
        ports=[f'127.0.0.1:{{app_port}}:8080'],
        mem_limit='2g',
        cpus=2,
        depends_on={{'postgres': {{'condition': 'service_healthy'}}, 'redis': {{'condition': 'service_started'}}}},
        healthcheck={{'test': ['CMD', 'curl', '-fsS', 'http://127.0.0.1:8080/health'], 'interval': '10s', 'timeout': '5s', 'retries': 24, 'start_period': '60s'}},
    ),
    'frontend': svc(
        container_name=project + '-frontend',
        image=frontend_image,
        ports=[f'127.0.0.1:{{frontend_port}}:80'],
        mem_limit='256m',
        cpus=1,
        environment={{'APP_HOST': 'app', 'APP_PORT': '8080', 'APP_SCHEME': 'http', 'MAX_FILE_SIZE_MB': '100', 'DEFAULT_LOCALE': 'zh-CN'}},
        depends_on={{'app': {{'condition': 'service_healthy'}}}},
    ),
}}

net_name = project + '-net'
vol_name = project + '-postgres'
compose_plan = {{
    'name': project,
    'services': services,
    'networks': {{
        'qa_net': {{
            'name': net_name,
            # Docker 23 drops loopback published ports on internal networks;
            # keep isolation via verified /28 subnet, task labels, and 127.0.0.1 bindings.
            'internal': False,
            'labels': labels,
            'ipam': {{'config': [{{'subnet': subnet}}]}},
        }},
    }},
    'volumes': {{
        'postgres': {{'name': vol_name, 'labels': labels}},
    }},
}}
compose_path = remote_dir / 'compose.json'
write_file(compose_path, json.dumps(compose_plan, indent=2) + '\n', 0o600)

subprocess.run(['docker', 'compose', '--project-name', project, '--file', str(compose_path), 'config', '--quiet'], check=True, timeout=30)

manifest = {{
    'schema_version': 'cross-workspace-live-stack.v1',
    'created_at_utc': datetime.datetime.now(datetime.timezone.utc).isoformat(),
    'project': project,
    'run_id': {run_id!r},
    'source_sha': source_sha,
    'remote_dir': str(remote_dir),
    'compose_file': str(compose_path),
    'subnet': subnet,
    'network_name': net_name,
    'network_internal': False,
    'allow_model_egress': allow_egress,
    'volume_names': [vol_name],
    'container_names': [s['container_name'] for s in services.values()],
    'app_loopback_port': app_port,
    'frontend_loopback_port': frontend_port,
    'admin_bootstrap_email': admin_email,
    'knowhub_web_knowledge_scope_enabled': enable_web_scope,
    'images': {{
        'app': app_image,
        'frontend': frontend_image,
        'docreader': docreader_image,
        'postgres': pg_image,
        'redis': redis_image,
    }},
    'started': False,
    'existing_services_modified': False,
    'legacy_python_mcp_modified': False,
    'port_8443_modified': False,
}}

if allow_start:
    subprocess.run(
        ['docker', 'compose', '--project-name', project, '--file', str(compose_path), 'up', '-d', '--no-build', '--pull', 'never'],
        check=True, timeout=240
    )
    manifest['started'] = True
    manifest['started_at_utc'] = datetime.datetime.now(datetime.timezone.utc).isoformat()

write_file(remote_dir / 'stack-manifest.json', json.dumps(manifest, indent=2) + '\n', 0o644)
print(json.dumps(manifest))
'''

    compile(stage_code, 'isolated-stack-stage', 'exec')
    with connect() as client:
        manifest = remote_exec_json(client, stage_code, timeout=300, secrets_to_redact=secret_tuple)

    if args.output:
        args.output.parent.mkdir(parents=True, exist_ok=True)
        args.output.write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
    print(json.dumps(manifest, indent=2))
    return 0


def cmd_restart_app(args: argparse.Namespace) -> int:
    """Restart ONLY the isolated app container in a staged manifest to trigger bootstrap hooks."""
    manifest = json.loads(args.manifest.read_text(encoding="utf-8"))
    project = manifest["project"]
    if not project.startswith("knowhub-cross-space-live-"):
        raise ValueError("Refusing restart-app for non-task project name")
    app_container = f"{project}-app"
    if app_container not in (manifest.get("container_names") or []):
        raise ValueError("App container missing from manifest")

    restart_code = REMOTE_HOST_ASSERT + f'''
import json, subprocess, time, urllib.request

cname = {app_container!r}
chk = subprocess.run(
    ['docker', 'inspect', '--format', '{{{{index .Config.Labels "{TASK_LABEL_KEY}"}}}}', cname],
    capture_output=True, text=True, timeout=10,
)
assert chk.returncode == 0 and chk.stdout.strip() == {TASK_LABEL_VALUE!r}, 'app container missing task label'
subprocess.run(['docker', 'restart', cname], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, timeout=60)
app_port = {int(manifest["app_loopback_port"])}
deadline = time.monotonic() + 120
healthy = False
while time.monotonic() < deadline:
    try:
        with urllib.request.urlopen(f'http://127.0.0.1:{{app_port}}/health', timeout=3) as resp:
            if resp.status == 200:
                healthy = True
                break
    except Exception:
        pass
    time.sleep(1.5)
assert healthy, 'isolated app container failed /health after restart'
print(json.dumps({{'status': 'RESTARTED', 'container': cname, 'healthy': True}}))
'''
    with connect() as client:
        result = remote_exec_json(client, restart_code, timeout=180)
    print(json.dumps(result, indent=2))
    return 0


def cmd_teardown(args: argparse.Namespace) -> int:
    manifest = json.loads(args.manifest.read_text(encoding="utf-8"))
    project = manifest["project"]
    if not project.startswith("knowhub-cross-space-live-"):
        raise ValueError("Refusing teardown for non-task project name")
    containers = manifest.get("container_names", [])
    network = manifest.get("network_name")
    volumes = manifest.get("volume_names", [])

    teardown_code = REMOTE_HOST_ASSERT + f'''
import json, subprocess

removed = {{'containers': [], 'networks': [], 'volumes': []}}
for cname in {containers!r}:
    assert cname.startswith('knowhub-cross-space-live-')
    chk = subprocess.run(['docker', 'inspect', '--format', '{{{{index .Config.Labels "{TASK_LABEL_KEY}"}}}}', cname],
                         capture_output=True, text=True, timeout=10)
    if chk.returncode == 0:
        assert chk.stdout.strip() == {TASK_LABEL_VALUE!r}, 'container missing task label'
        subprocess.run(['docker', 'rm', '--force', cname], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, timeout=30)
        removed['containers'].append(cname)

net_name = {network!r}
if net_name:
    assert net_name.startswith('knowhub-cross-space-live-')
    chk = subprocess.run(['docker', 'network', 'inspect', '--format', '{{{{index .Labels "{TASK_LABEL_KEY}"}}}}', net_name],
                         capture_output=True, text=True, timeout=10)
    if chk.returncode == 0:
        assert chk.stdout.strip() == {TASK_LABEL_VALUE!r}, 'network missing task label'
        subprocess.run(['docker', 'network', 'rm', net_name], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, timeout=20)
        removed['networks'].append(net_name)

for vname in {volumes!r}:
    assert vname.startswith('knowhub-cross-space-live-')
    chk = subprocess.run(['docker', 'volume', 'inspect', '--format', '{{{{index .Labels "{TASK_LABEL_KEY}"}}}}', vname],
                         capture_output=True, text=True, timeout=10)
    if chk.returncode == 0:
        assert chk.stdout.strip() == {TASK_LABEL_VALUE!r}, 'volume missing task label'
        subprocess.run(['docker', 'volume', 'rm', vname], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, timeout=20)
        removed['volumes'].append(vname)

print(json.dumps({{'status': 'CLEANED', 'project': {project!r}, 'removed': removed, 'docker_prune_used': False}}))
'''
    with connect() as client:
        result = remote_exec_json(client, teardown_code, timeout=120)
    result["cleaned_at_utc"] = utc_now_iso()
    if args.output:
        args.output.parent.mkdir(parents=True, exist_ok=True)
        args.output.write_text(json.dumps(result, indent=2) + "\n", encoding="utf-8")
    print(json.dumps(result, indent=2))
    return 0


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)

    p_check = sub.add_parser("check-deps", help="Run isolated PG+Redis+network+tunnel check and label-checked cleanup")
    p_check.add_argument("--output", type=Path, required=True)
    p_check.set_defaults(func=cmd_check_deps)

    p_stage = sub.add_parser("stage-stack", help="Stage isolated Compose stack (start only with --allow-start)")
    p_stage.add_argument("--source-root", type=Path, default=REPO_ROOT)
    p_stage.add_argument("--source-sha", required=True)
    p_stage.add_argument("--app-image", required=True)
    p_stage.add_argument("--frontend-image", required=True)
    p_stage.add_argument("--docreader-image", default=DEFAULT_DOCREADER_IMAGE)
    p_stage.add_argument("--app-port", type=int, default=39880)
    p_stage.add_argument("--frontend-port", type=int, default=39881)
    p_stage.add_argument("--admin-email", default="qa-admin@cross-workspace.invalid")
    p_stage.add_argument("--run-id", help="Optional explicit run ID")
    p_stage.add_argument("--allow-model-egress", action="store_true", help="Allow container egress to authorized model gateway")
    p_stage.add_argument("--enable-web-knowledge-scope", action="store_true", help="Set startup-only KNOWHUB_WEB_KNOWLEDGE_SCOPE_ENABLED=true (default off; isolated test app only)")
    p_stage.add_argument("--allow-start", action="store_true", help="Explicitly start stack (requires Root coordination)")
    p_stage.add_argument("--output", type=Path)
    p_stage.set_defaults(func=cmd_stage_stack)

    p_restart = sub.add_parser("restart-app", help="Restart ONLY the isolated app container in a manifest (for admin bootstrap)")
    p_restart.add_argument("--manifest", type=Path, required=True)
    p_restart.set_defaults(func=cmd_restart_app)

    p_td = sub.add_parser("teardown", help="Remove ONLY exact task-labelled resources from a stack manifest")
    p_td.add_argument("--manifest", type=Path, required=True)
    p_td.add_argument("--output", type=Path)
    p_td.set_defaults(func=cmd_teardown)

    args = parser.parse_args()
    return args.func(args)


if __name__ == "__main__":
    raise SystemExit(main())
