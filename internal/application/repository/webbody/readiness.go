// Package webbody contains the read-only PostgreSQL readiness fence shared by
// Web member candidate selection and the final body admission check.
package webbody

import "strings"

// PendingWikiPredicate accepts only ordinary native documents with a complete
// current parse attempt and exactly its original Wiki slot remaining. The alias
// is a server-owned SQL identifier, never request text. ACL/source lifecycle and
// canonical index predicates must additionally be applied by the caller.
func PendingWikiPredicate(alias string) string {
	return pendingWikiPredicate(alias, "doc.channel IN ('web','api')",
		"root.kind='root' AND root.name='knowledge_processing' AND root.status='done'")
}

func pendingWikiPredicate(alias, source, completed string) string {
	return strings.ReplaceAll(`(doc.parse_status='finalizing' AND doc.pending_subtasks_count=1
 AND doc.enable_status='enabled' AND doc.deleted_at IS NULL
 AND doc.type IN ('file','manual','url','file_url') AND (`+source+`)
 AND doc.summary_status IN ('none','completed')
 AND NOT EXISTS(SELECT 1 FROM knowledge_access_policies p WHERE p.knowledge_id=doc.id)
 AND NOT EXISTS(SELECT 1 FROM task_pending_ops p WHERE p.tenant_id=doc.tenant_id
  AND p.scope_id=doc.knowledge_base_id AND p.dedup_key=doc.id
  AND p.scope IN ('wiki_skipped_ops','wiki_document_skip') AND p.op IS DISTINCT FROM 'resolved')
 AND EXISTS(SELECT 1 FROM knowledge_processing_spans root WHERE root.knowledge_id=doc.id
  AND root.attempt>0 AND root.attempt=(SELECT MAX(s.attempt) FROM knowledge_processing_spans s `+
		`WHERE s.knowledge_id=doc.id)
  AND `+completed+`
  AND root.output->>'wiki_slot_owned'='true'
  AND NOT EXISTS(SELECT 1 FROM knowledge_processing_spans s WHERE s.knowledge_id=doc.id AND `+
		`s.attempt=root.attempt
   AND COALESCE(s.name,'')<>'postprocess.wiki' AND COALESCE(s.name,'') NOT LIKE 'postprocess.wiki.%'
   AND (s.status IS NULL OR s.status NOT IN ('done','skipped')))
  AND NOT EXISTS(SELECT 1 FROM (SELECT 'docreader' AS name UNION ALL SELECT 'chunking' UNION ALL `+
		`SELECT 'embedding' UNION ALL SELECT 'postprocess') required
   WHERE NOT EXISTS(SELECT 1 FROM knowledge_processing_spans s WHERE s.knowledge_id=doc.id
    AND s.attempt=root.attempt AND s.kind='stage' AND s.name=required.name AND s.status='done'))
  AND (SELECT count(*) FROM task_pending_ops p WHERE p.tenant_id=doc.tenant_id
   AND p.scope='knowledge_base' AND p.scope_id=doc.knowledge_base_id AND p.task_type='wiki:ingest'
   AND p.op='ingest' AND p.dedup_key=doc.id)=1
  AND EXISTS(SELECT 1 FROM task_pending_ops p WHERE p.tenant_id=doc.tenant_id
   AND p.scope='knowledge_base' AND p.scope_id=doc.knowledge_base_id AND p.task_type='wiki:ingest'
   AND p.op='ingest' AND p.dedup_key=doc.id AND p.payload->>'knowledge_id'=doc.id
   AND p.payload->>'op'='ingest' AND p.payload->>'attempt'=root.attempt::text))
 AND EXISTS(SELECT 1 FROM chunks body WHERE body.knowledge_id=doc.id
  AND body.tenant_id=doc.tenant_id AND body.knowledge_base_id=doc.knowledge_base_id
  AND body.deleted_at IS NULL AND body.is_enabled=true AND body.chunk_type='text')
 AND NOT EXISTS(SELECT 1 FROM chunks body WHERE body.knowledge_id=doc.id
  AND body.deleted_at IS NULL AND body.is_enabled=true AND body.chunk_type='text'
  AND (body.tenant_id IS DISTINCT FROM doc.tenant_id OR body.knowledge_base_id IS DISTINCT FROM `+
		`doc.knowledge_base_id
   OR body.index_status IS DISTINCT FROM 'ready' OR NOT EXISTS(
    SELECT 1 FROM embeddings idx WHERE idx.knowledge_id=doc.id AND `+
		`idx.knowledge_base_id=doc.knowledge_base_id
     AND idx.chunk_id=body.id AND idx.source_id=body.id AND idx.source_type=0
     AND (idx.is_enabled IS NULL OR idx.is_enabled=true) AND idx.embedding IS NOT NULL AND `+
		`idx.dimension>0
     AND `+CanonicalIndexText("doc", "body", "idx")+`))))`, "doc.", alias+".")
}

// CanonicalIndexText mirrors the native writers, matching complete current
// bytes rather than prefixes or index-only text.
func CanonicalIndexText(knowledge, chunk, index string) string {
	trim := func(column string) string {
		const whitespace = "\t\n\v\f\r \u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005" +
			"\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000"
		return "btrim(" + column + ", '" + whitespace + "')"
	}
	body := trim(chunk + ".content")
	header := chunk + ".context_header"
	body = "(CASE WHEN coalesce(" + header + ",'')='' THEN " + body +
		" ELSE " + header + " || E'\\n\\n' || " + body + " END)"
	title := trim("coalesce(" + knowledge + ".title,'')")
	content := index + ".content"
	return "(" + content + "=" + chunk + ".content OR " + content + "=" + body +
		" OR " + content + "=(CASE WHEN " + title + "='' THEN " + body +
		" ELSE " + title + " || E'\\n' || " + body + " END)" +
		" OR " + content + "=(coalesce(" + knowledge + ".title,'') || E'\\n\\n' || " + body + "))"
}
