"""Offline checks only. No Go compilation, database, model or network."""
from pathlib import Path
import re
import subprocess
import tempfile
import unittest

from prepare_overlay import BASE,BATCH_BYTES,CANDIDATES,CHUNK_BYTES,PERSONAL,PROJECTION,prepare

ROOT=Path(__file__).resolve().parents[2]


class DocumentIndexOverlayTest(unittest.TestCase):
    def test_only_reviewed_branch_and_projection_change(self):
        with tempfile.TemporaryDirectory() as output:
            manifest=prepare(ROOT,output)
            personal=(Path(output)/'personal.go').read_text()
            projection=(Path(output)/'portal_scope.go').read_text()
        self.assertEqual(len(manifest['files']),2)
        self.assertTrue(all(row['reverse_patch_recovers_original_bytes'] for row in manifest['files']))
        self.assertEqual(CANDIDATES,100)
        self.assertLessEqual(CANDIDATES*CHUNK_BYTES,BATCH_BYTES)
        self.assertEqual(personal.count('if portalDocumentIndexProbeRequested(ctx)'),1)
        branch=personal.index('if portalDocumentIndexProbeRequested(ctx)')
        original_read=personal.index('rows, e := s.knowledge.ReadDocument(ctx, r.GetString("knowledge_id", ""))')
        empty_query=personal.index('if r.GetString("query", "") == ""')
        self.assertLess(empty_query,branch)
        self.assertLess(branch,original_read)
        original=subprocess.check_output(['git','show',BASE+':'+PROJECTION],cwd=ROOT).decode()
        # The only SQL change is an overflow-to-NULL content projection. All
        # authority/canonical WHERE, ordering and index matching source stays exact.
        replacement='CASE WHEN octet_length(acl_projection.content)<='+str(CHUNK_BYTES)+' THEN acl_projection.content ELSE NULL END'
        marker='\nfunc DocumentIndexProbeProjectionLimit() int { return '+str(CHUNK_BYTES)+' }\n'
        self.assertTrue(projection.endswith(marker))
        self.assertEqual(projection[:-len(marker)].replace(replacement,'acl_projection.content'),original)

    def test_default_builds_exclude_every_go_addition(self):
        paths=list(ROOT.glob('internal/**/portal_document_index_probe*.go'))
        paths += [ROOT/'internal/application/service/portal_readonly_published_binding.go',
                  ROOT/'internal/mcpserver/personal_document_index_probe.go']
        self.assertGreaterEqual(len(paths),7)
        for path in paths:
            self.assertTrue(path.read_text().startswith('//go:build portal_document_index_probe\n'))
        service=(ROOT/'internal/application/service/portal_document_index_probe.go').read_text()
        self.assertNotIn('s.Embed(',service)
        self.assertNotIn('consumer(',service)
        self.assertNotRegex(service,r'\.(?:Exec|Create|Update|Delete)\(')
        self.assertNotIn('s.retrievePublishedPortalDocuments(',service)
        self.assertIn('len(params.KnowledgeIDs) != 1',service)
        self.assertIn('params.KnowledgeIDs[0] != id',service)
        self.assertIn('CandidateCoverage: "unknown"',service)
        self.assertIn('TotalKnown:        false',service)

    def test_repo_neighbors_do_not_filter_index_status_or_select_unbounded_payloads(self):
        source=(ROOT/'internal/application/repository/portal_document_index_probe.go').read_text()
        self.assertNotRegex(source,r'(?i)WHERE[^\n]*index_status')
        self.assertIn('chunk_index DESC,id DESC',source)
        self.assertIn('chunk_index ASC,id ASC',source)
        self.assertIn('h.ContentBytes > remaining',source)
        self.assertIn('byteLength+"<=?)"',source.replace(' ',''))
        self.assertIn('Select("id,tenant_id,knowledge_id,knowledge_base_id,content,chunk_index,is_enabled,chunk_type,deleted_at")',source)
        self.assertNotRegex(source,r'\.(?:Exec|Create|Update|Delete)\(')


if __name__=='__main__':
    unittest.main()
