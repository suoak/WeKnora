import hashlib
from pathlib import Path
import unittest

from prepare_overlay import BASE, BATCH, EXPECTED, MCP, transform

ROOT = Path(__file__).resolve().parents[2]


class OverlayTest(unittest.TestCase):
    def test_only_trusted_cap_and_worker_observation_added(self):
        for path in [MCP, BATCH]:
            original = (ROOT / path).read_text(encoding='utf-8').replace('\r\n', '\n')
            self.assertEqual(hashlib.sha256(original.encode()).hexdigest(), EXPECTED[path])
            proposed = transform(path, original)
            self.assertNotIn('WithPortalSetProof', proposed)
            self.assertNotIn('WithPortalLexicalScalarTransport', proposed)
            self.assertNotIn('FreshPortalFinalReadFacts', proposed)
            if path == MCP:
                insertion = '\t\t\tworkerDone := portalParallelismWorker(ctx)\n\t\t\tdefer workerDone()\n'
            else:
                insertion = ('\t\tif limit, ok := portalParallelismLimit(ctx); ok {\n'
                             '\t\t\treturn limit\n\t\t}\n')
            constant = 'portalParallelismCapOverlayBase' if path == BATCH else 'portalParallelismWorkerOverlayBase'
            footer = '\nconst ' + constant + ' = "' + BASE + '"\n'
            self.assertEqual(proposed.removesuffix(footer).replace(insertion, '', 1), original)
            with self.assertRaises(ValueError):
                transform(path, original + '\n// unreviewed drift\n')


if __name__ == '__main__':
    unittest.main()
