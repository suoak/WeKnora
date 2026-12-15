"""Exercise the real refresh controller with a large build evidence receipt."""
import ast
import contextlib
import importlib.util
import io
import json
from pathlib import Path
import shlex
import sys
import tempfile
import types
import unittest
from unittest.mock import patch


class RefreshPayloadTest(unittest.TestCase):
    def test_large_source_evidence_stays_local_to_the_controller(self):
        sha = 'a' * 40
        required = {'source_sha': sha, 'app_image': 'task-app', 'app_image_id': 'sha256:' + '1' * 64,
                    'frontend_image': 'task-ui', 'frontend_image_id': 'sha256:' + '2' * 64,
                    'binary_sha256': '3' * 64}
        images = dict(required, status='PASS', app_started=False,
                      source_sha256={f'frontend/source-{i}.ts': 'f' * 64 for i in range(6000)})
        self.assertGreater(len(json.dumps(images)), 500_000)
        captured = []
        result = dict(status='PREFLIGHT_PASS', activated=False, source_sha=sha,
                      final_acceptance_passed=False)

        class Client:
            def exec_command(self, command, timeout):
                script = shlex.split(command)[-1]
                captured.append(script)
                # Test the controller's actual transport argument, before any
                # remote code or network operation, rather than a copied helper.
                if len(command.encode()) > 64_000:
                    raise ValueError('SSH exec transport budget exceeded')
                output = io.BytesIO(json.dumps(result).encode())
                output.channel = types.SimpleNamespace(recv_exit_status=lambda: 0)
                return None, output, io.BytesIO()

        connector = types.SimpleNamespace(connect=lambda: contextlib.nullcontext(Client()))
        path = Path(__file__).with_name('web_workspace_refresh_main.py')
        spec = importlib.util.spec_from_file_location('refresh_payload_under_test', path)
        module = importlib.util.module_from_spec(spec)
        with patch.dict(sys.modules, office_test_remote=connector):
            spec.loader.exec_module(module)
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            manifest = dict(project='knowhub-cross-space-live-payload', started=True,
                            knowhub_web_knowledge_scope_enabled=True, backend_source_sha='b' * 40)
            (root / 'manifest.json').write_text(json.dumps(manifest), encoding='utf-8')
            (root / 'images.json').write_text(json.dumps(images), encoding='utf-8')
            argv = ['refresh', '--manifest', str(root / 'manifest.json'), '--images', str(root / 'images.json'),
                    '--source-sha', sha, '--output-dir', str(root / 'output')]
            with patch.object(sys, 'argv', argv), patch.object(module.subprocess, 'check_output', return_value=sha.encode()), \
                    patch.object(module.subprocess, 'run'), contextlib.redirect_stdout(io.StringIO()):
                module.main()
            receipt = json.loads((root / 'output/refresh-result.json').read_text(encoding='utf-8'))
            self.assertEqual(receipt['status'], 'PREFLIGHT_PASS')
            self.assertFalse(receipt['activated'])
        cfg_assignment = next(node for node in ast.parse(captured[0]).body
                              if isinstance(node, ast.Assign) and node.targets[0].id == 'cfg')
        cfg = json.loads(ast.literal_eval(cfg_assignment.value.args[0]))
        self.assertEqual(cfg['build'], required)
        self.assertNotIn('source_sha256', cfg['build'])
        self.assertFalse(cfg['activate'])


if __name__ == '__main__':
    unittest.main()
