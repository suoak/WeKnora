package types

import (
	"fmt"
	"strings"
)

// WikiCanonicalPublishedRowsSQL is the fixed server-owned row substitution.
// Its sole placeholder is the current tenant. It grants no rights: callers
// must apply WikiPageReadPredicate AFTER substitution and final row guards.
// Keeping this expression shared makes retained receipt identity identical at
// selection and final proof; arbitrary user/model SQL is never accepted here.
func WikiCanonicalPublishedRowsSQL() string {
	condition := `p.status='draft' AND s.n=1
  AND s.payload->'page'->>'id'=p.id
  AND s.payload->'page'->>'knowledge_base_id'=p.knowledge_base_id
  AND (s.payload->'page'->>'tenant_id')::text=p.tenant_id::text
  AND s.payload->'page'->>'status'='published'
  AND s.payload->'page'->>'slug'=p.slug
  AND s.payload->'page'->>'deleted_at' IS NULL
  AND md5((s.payload->'page')::text)=s.payload->>'row_digest'`
	jsonPosition := map[string]int{}
	for i, name := range wikiPublishedJSONColumns {
		jsonPosition[name] = i
	}
	columns := make([]string, 0, len(wikiAssetMetadataColumns))
	for _, name := range wikiAssetMetadataColumns {
		value := `(published_projection.selected_row)."` + name + `"`
		if index, ok := jsonPosition[name]; ok {
			value = "CASE WHEN published_projection.snapshot_selected AND " +
				wikiPublishedNullMetadataValidSQL("published_projection.snapshot_payload") +
				fmt.Sprintf(" AND published_projection.snapshot_payload->'null_metadata'->'sql_nulls'->%d='false'::jsonb", index) +
				" AND published_projection.snapshot_payload->'page'->'" + name + "'='null'::jsonb " +
				"THEN 'null'::jsonb ELSE " + value + "::jsonb END"
		}
		columns = append(columns, value+` AS "`+name+`"`)
	}
	return "(SELECT " + strings.Join(columns, ",") + " FROM (SELECT (CASE WHEN " + condition + `
 THEN jsonb_populate_record(NULL::wiki_pages,s.payload->'page') ELSE p END) AS selected_row,
 (` + condition + `) AS snapshot_selected,s.payload AS snapshot_payload
 FROM wiki_pages p
 LEFT JOIN LATERAL (SELECT payload,count(*) OVER() AS n FROM task_pending_ops
  WHERE tenant_id=p.tenant_id AND scope='wiki_published_snapshot'
   AND scope_id=p.knowledge_base_id AND dedup_key=p.id
   AND task_type='wiki:published_snapshot' AND op='retained' LIMIT 1) s ON true
 WHERE p.tenant_id=? AND p.deleted_at IS NULL
) AS published_projection) AS wiki_pages`
}
