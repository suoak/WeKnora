"""Source-only checks. No Go build, database, model, or network operations."""
import pathlib
import re
import subprocess
import tempfile
import unittest
from unittest import mock

from prepare_overlay import BASE, SOURCE, SPECS, prepare

WORKTREE = pathlib.Path(__file__).resolve().parents[2]


class ObservationOverlayTest(unittest.TestCase):
    def test_modified_baseline_is_rejected_before_output(self):
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            source = root / SOURCE
            source.parent.mkdir(parents=True)
            source.write_bytes(b'modified source\n')
            output = root / 'output'
            with mock.patch('prepare_overlay.subprocess.check_output',
                            side_effect=[b'original source\n', 'fixed-blob\n']):
                with self.assertRaisesRegex(ValueError, 'differs from exact'):
                    prepare(root, output)
            self.assertFalse(output.exists())

    def test_exact_source_recovery_and_closed_gates(self):
        original = subprocess.check_output(
            ['git', 'show', BASE + ':' + SOURCE], cwd=WORKTREE
        ).decode()
        with tempfile.TemporaryDirectory() as directory:
            manifest = prepare(WORKTREE, directory)
            observed = (pathlib.Path(directory) / 'portal_mcp.observed.go').read_text()
        stripped = re.sub(
            r'^([ \t]*)// PORTAL_GATE_REPLAY_OBSERVE [a-z_]+\n'
            r'\1portalGateObserve\([^\n]*\)\n', '', observed, flags=re.M
        )
        marker = '\n// Present only in the reviewed test overlay, never in production source.\n'
        self.assertEqual(stripped[:stripped.index(marker)], original)
        labels = [row['gate'] for row in manifest['observations']]
        self.assertEqual(len(labels), 52)
        self.assertEqual(len(set(labels)), 52)
        self.assertEqual(labels, [row[0] for rows in SPECS.values() for row in rows])
        # The suspected cap and its error are the original implementation.
        self.assertIn('if len(chunks) > 1000 {', observed)
        cap = observed.index('// PORTAL_GATE_REPLAY_OBSERVE read_full_chunk_cap')
        self.assertRegex(observed[cap:cap + 240],
                         r'portalGateObserve\(ctx, portalGateReadFullChunkCap, 0, len\(chunks\), read\)\n'
                         r'\s*return nil, access.ErrForbidden')
        for row in manifest['observations']:
            self.assertGreater(row['source_line'], 0)
            self.assertEqual(len(row['return_sha256']), 64)

    def test_injected_expressions_have_no_authorization_or_io_calls(self):
        expressions = '\n'.join(' '.join(row[1:]) for rows in SPECS.values() for row in rows)
        calls = set(re.findall(r'([a-zA-Z_][a-zA-Z_0-9.]*)\(', expressions))
        self.assertEqual(calls, {
            'len', 'portalGateAdmissionMask', 'portalGateKnowledgeMask',
            'portalGateCandidateMask', 'portalGateReadChunkMask',
            'portalGateCanonicalChunkMask', 'portalGateFinalChunkMask',
        })
        for forbidden in ['Revalidate', 'SearchContext', 'portalContains', 'Sanitize', 'Digest', '.Get', '.Read']:
            self.assertNotIn(forbidden, expressions)

    def test_tagged_files_are_absent_from_default_application(self):
        for relative in [
            'internal/application/service/portal_gate_replay_observer.go',
            'internal/application/service/portal_readonly_published_binding.go',
            'internal/router/portal_gate_replay_test.go',
        ]:
            source = (WORKTREE / relative).read_text(encoding='utf8')
            self.assertTrue(source.startswith('//go:build portal_gate_replay\n'))
        source = (WORKTREE / 'internal/router/portal_gate_replay_test.go').read_text()
        self.assertNotIn('WithPortalSetProof', source)
        self.assertNotIn('Dialector.Explain', source)
        self.assertIn('CONTROLLED_PORTAL_GATE_REPLAY', source)
        self.assertIn('os.Getuid() != 1000 || os.Getgid() != 1000', source)
        self.assertIn('driver.Statements = nil', source)
        self.assertIn('driver.Outstanding = nil', source)


if __name__ == '__main__':
    unittest.main()
