"""Offline tests: no Docker, HTTP, credentials or external process execution."""
import argparse
import json
import pathlib
import sys
import tempfile
import unittest
from unittest import mock
import urllib.parse
import zipfile

import oa_artifact_startup as probe
import load_oa_official_artifacts as loader


class ProbeTests(unittest.TestCase):
    def test_redirect_contract_and_no_untrusted_fields_in_report(self):
        query = urllib.parse.urlencode({'client_id': 'knowhub', 'redirect_uri': probe.CALLBACK,
                                      'response_type': 'code', 'state': 's' * 32, 'nonce': 'n' * 32})
        result = probe.entry_proof(302, {'Location': probe.ISSUER + '/oidc/authorize?' + query})
        self.assertTrue(result['state_present'])
        self.assertNotIn('s' * 32, json.dumps(result))
        for location in ['https://attacker.invalid/oidc/authorize?' + query,
                         probe.ISSUER + '/oidc/authorize?client_id=wrong',
                         'http://sid.ruijie.com.cn/oidc/authorize?' + query]:
            with self.assertRaises(ValueError):
                probe.entry_proof(302, {'Location': location})

    def test_non_runner_and_mutable_image_rejected_before_commands(self):
        with mock.patch.dict(probe.os.environ, {}, clear=True), mock.patch.object(probe, 'docker') as docker:
            with self.assertRaises(ValueError):
                probe.run(argparse.Namespace())
            docker.assert_not_called()
        for value in ['latest', 'image:tag', 'sha256:bad']:
            with self.assertRaises(ValueError):
                probe.immutable(value)

    def test_http_blocks_provider_url(self):
        with mock.patch.object(probe.urllib.request, 'build_opener') as opener:
            with self.assertRaises(ValueError):
                probe.get_local(probe.ISSUER, '/oidc/profile')
            opener.assert_not_called()
        self.assertIsNone(probe.NoRedirect().redirect_request(None, None, None, None, None, None))

    def fixture_run(self, fail_http=False):
        commands = []

        def docker(*args, **kwargs):
            commands.append(args)
            if args[:2] == ('exec', db_name[0]):
                if 'psql' in args:
                    return '3055|false\n'
            if 'DBSIZE' in args:
                return '0\n'
            if args[0] == 'run' and args[-1] == images['postgres']:
                db_name[0] = args[args.index('--name') + 1]
            return ''

        def inspect(kind, identity):
            if kind == 'image':
                return {'Config': {'Labels': {'org.opencontainers.image.revision': probe.MAIN}}}
            if kind == 'network':
                networks.append(identity)
                return {'Internal': True}
            return {'Config': {'Labels': {'oa.synthetic': networks[0]}}, 'Image': images['app'],
                    'NetworkSettings': {'Networks': {networks[0]: {'IPAddress': '172.25.0.2'}}},
                    'State': {'OOMKilled': False}}

        def http(base, path):
            if fail_http and path.endswith('/config'):
                return 500, {}, b'private failure must not persist'
            if path.endswith('/start'):
                query = urllib.parse.urlencode({'client_id': 'knowhub', 'redirect_uri': probe.CALLBACK,
                                                'response_type': 'code', 'state': 's' * 32, 'nonce': 'n' * 32})
                return 302, {'Location': probe.ISSUER + '/oidc/authorize?' + query}, b''
            return 200, {}, b'{"data":{"enabled":true,"unavailable":false}}'

        images = {name: 'sha256:' + str(index) * 64 for index, name in enumerate(
            ['app', 'frontend', 'postgres', 'redis'], 1)}
        db_name, networks = ['not-started'], []
        with tempfile.TemporaryDirectory() as directory:
            output = pathlib.Path(directory) / 'new-owned-fixture'
            args = argparse.Namespace(**images, source=probe.MAIN, frontend_source=probe.MAIN,
                                      probe_source='a' * 40, output=output)
            with mock.patch.dict(probe.os.environ, {'GITHUB_ACTIONS': 'true', 'RUNNER_ENVIRONMENT': 'github-hosted'}), \
                    mock.patch.object(probe, 'docker', side_effect=docker), \
                    mock.patch.object(probe, 'inspect', side_effect=inspect), \
                    mock.patch.object(probe, 'get_local', side_effect=http), \
                    mock.patch.object(probe.subprocess, 'run', return_value=argparse.Namespace(stdout=b'', stderr=b'')), \
                    mock.patch.object(probe.subprocess, 'check_call') as chown:
                if fail_http:
                    with self.assertRaises(ValueError):
                        probe.run(args)
                else:
                    probe.run(args)
                chown.assert_called_once()
            result = json.loads((output / 'report.json').read_text())
            self.assertEqual(result['probe_source_sha'], 'a' * 40)
            self.assertFalse((output / 'synthetic.env').exists())
            self.assertNotIn('private failure', json.dumps(result))
            runs = [c for c in commands if c[0] == 'run']
            self.assertEqual(len(runs), 4)
            self.assertTrue(all('--pull=never' in c and '--network' in c for c in runs))
            self.assertTrue(all(c[c.index('--network') + 1] == networks[0] for c in runs))
            self.assertEqual(len([c for c in commands if c[0] == 'rm']), 4)
            self.assertTrue(result['own_fixture_removed'])
            return result

    def test_actual_main_path_mock_success_and_cleanup(self):
        self.assertTrue(self.fixture_run()['passed'])

    def test_actual_main_path_http_failure_still_cleans(self):
        self.assertFalse(self.fixture_run(fail_http=True)['passed'])

    def test_synthetic_policy_no_provider_credentials_or_renewal(self):
        env = probe.synthetic_env('synthetic-password')
        self.assertEqual(env['SOURCEID_TLS_USERINFO_EXPIRES_AT'], '2026-11-29T06:00:00+08:00')
        self.assertEqual(env['SOURCEID_VALIDATION_STRATEGY'], 'oauth2_code_userinfo')
        self.assertEqual(env['OIDC_AUTH_CLIENT_ID'], 'knowhub')
        self.assertEqual(env['OIDC_AUTH_DISCOVERY_URL'], probe.ISSUER + '/oidc/.well-known/openid-configuration')
        self.assertTrue(all('synthetic' in v for k, v in env.items() if k.endswith('_POLICY_REF')))

    def test_artifact_zip_traversal_rejected_without_extracting(self):
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            archive = root / 'bad.zip'
            with zipfile.ZipFile(archive, 'w') as stream:
                stream.writestr('../escape', 'bad')
            with self.assertRaises(ValueError):
                loader.extract_verified(archive, root, probe.MAIN, 'app')
            self.assertFalse((root.parent / 'escape').exists())


if __name__ == '__main__':
    if len(sys.argv) == 3 and sys.argv[1] == '--write-go-fixture':
        path = pathlib.Path(sys.argv[2])
        with path.open('x', encoding='utf8') as stream:
            json.dump(probe.synthetic_env('synthetic-private-config-test-only'), stream)
        path.chmod(0o600)
    else:
        unittest.main()
