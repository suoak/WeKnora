"""Synthetic full-image startup only; execute exclusively on a disposable CI runner.

No provider redirect, callback, Token or UserInfo request is made. Image IDs must
already have been verified/loaded by the separate official-artifact loader.
"""
import argparse
import json
import os
import pathlib
import re
import secrets
import signal
import subprocess
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid

MAIN = 'b83676498172458db27c8bc3f282d339fea99737'
ISSUER = 'https://sid.ruijie.com.cn'
CALLBACK = 'http://knowhub.ruijie.com.cn/api/v1/auth/oidc/callback'


def docker(*args, timeout=60):
    return subprocess.check_output(['docker', *args], stderr=subprocess.PIPE, timeout=timeout).decode()


def inspect(kind, identity):
    return json.loads(docker(kind, 'inspect', identity))[0]


def immutable(value):
    if not re.fullmatch(r'sha256:[0-9a-f]{64}', value):
        raise ValueError('A verified local immutable image ID is required')
    return value


def synthetic_env(password):
    values = {
        'GIN_MODE': 'release', 'DB_DRIVER': 'postgres', 'DB_HOST': 'fixture-db',
        'DB_PORT': '5432', 'DB_USER': 'postgres', 'DB_PASSWORD': password,
        'DB_NAME': 'synthetic', 'RETRIEVE_DRIVER': 'postgres', 'AUTO_MIGRATE': 'true',
        'KNOWHUB_WIKI_PHYSICAL_CALLS': '0', 'KNOWHUB_WIKI_PAGE_RECOVERY': '0',
        'KNOWHUB_WIKI_BLOCK_DEPENDENCY_RECOVERY': '0', 'REDIS_ADDR': 'fixture-redis:6379', 'REDIS_PASSWORD': '', 'REDIS_DB': '0',
        'STREAM_MANAGER_TYPE': 'redis', 'JWT_SECRET': secrets.token_hex(32),
        'DOCREADER_ADDR': '127.0.0.1:50051', 'GOMAXPROCS': '2', 'GOMEMLIMIT': '1500MiB',
        'OIDC_AUTH_ENABLE': 'true', 'SOURCEID_ENABLE': 'true',
        'SOURCEID_CONTRACT_CONFIRMED': 'true', 'SOURCEID_PROTOCOL_ONLY': 'false',
        # The real loader replaces an empty Discovery URL with issuer+/.well-known,
        # which violates the pinned SID /oidc/ contract even with explicit endpoints.
        # All three endpoints below are supplied, so this URL is never requested.
        'OIDC_AUTH_ISSUER_URL': ISSUER,
        'OIDC_AUTH_DISCOVERY_URL': ISSUER + '/oidc/.well-known/openid-configuration',
        'OIDC_AUTH_AUTHORIZATION_ENDPOINT': ISSUER + '/oidc/authorize',
        'OIDC_AUTH_TOKEN_ENDPOINT': ISSUER + '/oidc/accessToken',
        'OIDC_AUTH_USER_INFO_ENDPOINT': ISSUER + '/oidc/profile',
        'OIDC_AUTH_JWKS_URI': '', 'OIDC_AUTH_CLIENT_ID': 'knowhub',
        'OIDC_AUTH_CLIENT_SECRET': secrets.token_hex(32), 'OIDC_AUTH_REDIRECT_URI': CALLBACK,
        'OIDC_AUTH_CLIENT_AUTH_METHOD': 'client_secret_basic', 'OIDC_AUTH_SCOPES': 'openid',
        'OIDC_AUTH_PKCE_ENABLE': 'false', 'OIDC_AUTH_USER_INFO_TRANSPORT': 'bearer_get',
        'SOURCEID_VALIDATION_STRATEGY': 'oauth2_code_userinfo',
        'SOURCEID_OAUTH2_USERINFO_CONFIRMED': 'true', 'SOURCEID_BASIC_ENCODING': 'oauth_form',
        'SOURCEID_CLAIMS_SOURCE': 'userinfo', 'SOURCEID_EMPLOYEE_CLAIM': 'attributes.RJGH',
        'SOURCEID_SESSION_MODE': 'local_approved', 'SOURCEID_ADMISSION_MODE': 'oidc_sso_approved',
        'SOURCEID_SSO_POLICY_CONFIRMED': 'true', 'SOURCEID_FORCE_REAUTH_PROMPT_LOGIN': 'false',
        'SOURCEID_LOCAL_REFRESH_ENABLE': 'false', 'SOURCEID_LOCAL_ACCESS_TTL': '24h',
        'SOURCEID_LOCAL_ABSOLUTE_TTL': '24h', 'SOURCEID_LOCAL_IDLE_TTL': '8h',
        'SOURCEID_ADMISSION_MAX_AGE': '24h', 'SOURCEID_ACCOUNT_SCOPE': 'enterprise_all',
        'SOURCEID_ACCOUNT_LINK_MODE': 'verified_email_policy', 'SOURCEID_JIT_ENABLE': 'false',
        'SOURCEID_VERIFIED_EMAIL_POLICY_CONFIRMED': 'true', 'SOURCEID_EMAIL_BINDING_ENABLE': 'true',
        'SOURCEID_AUTO_BINDING_ENABLE': 'true', 'SOURCEID_EMAIL_CONTRACT_CONFIRMED': 'true',
        'SOURCEID_TLS_USERINFO_LIFECYCLE': 'time_limited',
        'SOURCEID_TLS_USERINFO_EXPIRES_AT': '2026-11-29T06:00:00+08:00',
        'SSRF_WHITELIST': 'sid.ruijie.com.cn',
    }
    for key in ['OAUTH2_USERINFO', 'LOCAL', 'ADMISSION', 'VERIFIED_EMAIL', 'AUTO_BINDING']:
        values['SOURCEID_' + key + '_POLICY_REF'] = 'synthetic-disposable-ci-only'
    return values


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def get_local(base, path):
    parsed = urllib.parse.urlsplit(base)
    if parsed.scheme != 'http' or not re.fullmatch(r'\d+\.\d+\.\d+\.\d+', parsed.hostname or ''):
        raise ValueError('Only owned fixture IPv4 HTTP requests are permitted')
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    try:
        response = opener.open(base + path, timeout=5)
    except urllib.error.HTTPError as error:
        response = error
    with response:
        return response.code, dict(response.headers), response.read(1024 * 1024)


def entry_proof(status, headers):
    headers = {k.lower(): v for k, v in headers.items()}
    location = urllib.parse.urlsplit(headers.get('location', ''))
    query = urllib.parse.parse_qs(location.query)
    proof = {
        'path': '/api/v1/auth/oidc/start', 'status': status,
        'sid_authorize_target_matches': location.scheme == 'https' and
        location.netloc == 'sid.ruijie.com.cn' and location.path == '/oidc/authorize',
        'client_callback_matches': query.get('client_id') == ['knowhub'] and
        query.get('redirect_uri') == [CALLBACK] and query.get('response_type') == ['code'],
        'state_present': len(query.get('state', [''])[0]) >= 16,
        'nonce_present': len(query.get('nonce', [''])[0]) >= 16,
    }
    if status != 302 or not all(v for k, v in proof.items() if k not in ['path', 'status']):
        raise ValueError('Authorization entry proof failed')
    return proof


def run(args):
    if os.environ.get('GITHUB_ACTIONS') != 'true' or os.environ.get('RUNNER_ENVIRONMENT') != 'github-hosted':
        raise ValueError('Execution is restricted to GitHub-hosted disposable runners')
    if args.source != MAIN:
        raise ValueError('This reviewed fixture is bounded to the reviewed exact main')
    output = args.output.resolve()
    output.mkdir(mode=0o700, parents=True, exist_ok=False)
    os.umask(0o077)
    names = []
    network = 'oa-synthetic-' + uuid.uuid4().hex[:12]
    created_network = False
    report = {'source_sha': args.source, 'passed': False, 'test_only': True,
              'probe_source_sha': args.probe_source,
              'provider_authorize_requests': 0, 'provider_token_requests': 0,
              'provider_userinfo_requests': 0, 'http': [], 'employee_login': 'NOT_EXECUTED'}
    try:
        for kind in ['app', 'frontend', 'postgres', 'redis']:
            image = immutable(getattr(args, kind))
            metadata = inspect('image', image)
            if kind in ['app', 'frontend']:
                expected = args.source if kind == 'app' else args.frontend_source
                if metadata.get('Config', {}).get('Labels', {}).get('org.opencontainers.image.revision') != expected:
                    raise ValueError('Verified image OCI source mismatch')
        docker('network', 'create', '--internal', '--label', 'oa.synthetic=' + network, network)
        created_network = True
        report['app_network_internal'] = inspect('network', network)['Internal'] is True
        if not report['app_network_internal']:
            raise ValueError('Fixture network must be internal')

        def start(role, image, extra):
            name = network + '-' + role
            names.append(name)  # Retain ownership even if docker run partially fails.
            docker('run', '--pull=never', '-d', '--name', name, '--network', network,
                   '--label', 'oa.synthetic=' + network, '--cpus', '2', *extra, image)
            return name

        password = secrets.token_hex(24)
        db = start('db', args.postgres, ['--network-alias', 'fixture-db', '--memory', '768m',
                   '-e', 'POSTGRES_USER=postgres', '-e', 'POSTGRES_DB=synthetic',
                   '-e', 'POSTGRES_PASSWORD=' + password])
        redis = start('redis', args.redis, ['--network-alias', 'fixture-redis', '--memory', '128m'])
        for attempt in range(60):
            try:
                docker('exec', db, 'pg_isready', '-h', '127.0.0.1', '-U', 'postgres', '-d', 'synthetic')
                break
            except subprocess.CalledProcessError:
                time.sleep(2)
        else:
            raise ValueError('Fresh PostgreSQL readiness timeout')
        if docker('exec', redis, 'redis-cli', 'DBSIZE').strip() != '0':
            raise ValueError('Redis fixture must start empty')
        data = output / 'files'
        data.mkdir(mode=0o700)
        # Runner sudo changes only this newly created leaf, never a shared path.
        subprocess.check_call(['sudo', '-n', 'chown', '1000:1000', str(data)])
        envfile = output / 'synthetic.env'
        envfile.write_text(''.join(k + '=' + v + '\n' for k, v in synthetic_env(password).items()))
        envfile.chmod(0o600)
        app = start('app', args.app, ['--network-alias', 'app', '--memory', '2g',
                    '--env-file', str(envfile), '--add-host', 'sid.ruijie.com.cn:127.0.0.1',
                    '--mount', 'type=bind,src=' + str(data) + ',dst=/data/files'])
        fe = start('frontend', args.frontend, ['--memory', '256m', '-e', 'APP_HOST=app',
                    '-e', 'APP_PORT=8080'])

        def base(name, port):
            info = inspect('container', name)
            if set(info['NetworkSettings']['Networks']) != {network}:
                raise ValueError('Unexpected fixture network attachment')
            return 'http://' + info['NetworkSettings']['Networks'][network]['IPAddress'] + ':' + str(port)

        app_base, fe_base = base(app, 8080), base(fe, 80)
        for attempt in range(120):
            try:
                if get_local(app_base, '/health')[0] == 200 and get_local(fe_base, '/')[0] == 200:
                    break
            except (OSError, urllib.error.URLError):
                pass
            time.sleep(2)
        else:
            raise ValueError('APP/frontend readiness timeout')
        state = docker('exec', db, 'psql', '-U', 'postgres', '-d', 'synthetic', '-Atqc',
                       "SELECT version::text || '|' || dirty::text FROM schema_migrations").strip()
        if state != '3055|false':
            raise ValueError('Fresh migration did not reach clean3055')
        report['schema'] = {'version': 3055, 'dirty': False, 'fresh_database': True, 'redis_initially_empty': True}
        for path, url in [('/', fe_base), ('/health', app_base), ('/api/v1/auth/oidc/config', fe_base)]:
            status, _, body = get_local(url, path)
            if status != 200:
                raise ValueError('Fixture HTTP readiness failed')
            row = {'path': path, 'status': status}
            if path.endswith('/config'):
                value = json.loads(body)
                value = value.get('data', value)
                row.update(enabled=value.get('enabled'), unavailable=value.get('unavailable', False))
                if row['enabled'] is not True or row['unavailable'] is not False:
                    raise ValueError('OAuth2 configuration is not enabled')
            report['http'].append(row)
        status, headers, _ = get_local(fe_base, '/api/v1/auth/oidc/start')
        report['http'].append(entry_proof(status, headers))
        info = inspect('container', app)
        report.update(oauth2_entry_302_verified=True, app_oom_killed=info['State']['OOMKilled'],
                      app_image=info['Image'], frontend_image=args.frontend,
                      frontend_source=args.frontend_source, passed=not info['State']['OOMKilled'])
    except Exception as error:
        report['failure_category'] = type(error).__name__  # Never serialize provider/body/ENV/errors.
        raise
    finally:
        cleanup_ok = True
        for name in reversed(names):
            try:
                info = inspect('container', name)
                if info['Config']['Labels'].get('oa.synthetic') != network:
                    raise ValueError('Fixture ownership mismatch')
            except Exception:
                cleanup_ok = False
                continue  # No deletion if ownership cannot be established.
            try:
                logs = subprocess.run(['docker', 'logs', name], capture_output=True, timeout=30)
                (output / (name + '.private.log')).write_bytes(logs.stdout + logs.stderr)
            except Exception:
                cleanup_ok = False  # Still remove our fixture if log collection fails.
            try:
                docker('rm', '-f', '-v', name)
            except Exception:
                cleanup_ok = False
        if created_network:
            try:
                docker('network', 'rm', network)
            except Exception:
                cleanup_ok = False
        report['own_fixture_removed'] = cleanup_ok
        report['passed'] = report['passed'] and cleanup_ok
        (output / 'report.json').write_text(json.dumps(report, indent=2))
        (output / 'synthetic.env').unlink(missing_ok=True)
        if not cleanup_ok:
            raise RuntimeError('Owned fixture cleanup failed; inspect private logs')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for key in ['app', 'frontend', 'postgres', 'redis']:
        parser.add_argument('--' + key, required=True, type=immutable)
    parser.add_argument('--source', required=True, choices=[MAIN])
    parser.add_argument('--frontend-source', required=True)
    parser.add_argument('--probe-source', required=True)
    parser.add_argument('--output', type=pathlib.Path, required=True)
    def interrupted(signum, frame):
        raise InterruptedError('Disposable runner interrupted')
    signal.signal(signal.SIGTERM, interrupted)
    args = parser.parse_args()
    if not re.fullmatch('[0-9a-f]{40}', args.probe_source):
        parser.error('Explicit full probe source SHA required')
    run(args)


if __name__ == '__main__':
    main()
