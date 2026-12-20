package types

import (
	"errors"
	"fmt"
	"strings"
)

// Schema 000037 stores exactly these seven JSONB fields. Ordered flags retain
// SQL NULL separately from JSONB null, which jsonb_populate_record otherwise
// collapses. An eight-element/unknown-shape payload is never silently accepted.
var wikiPublishedJSONColumns = [...]string{
	"aliases", "category_path", "source_refs", "chunk_refs", "in_links", "out_links", "page_metadata",
}

const wikiPublishedNullProtocol = "wiki-published-sql-nulls/v1"

func WikiPublishedNullMetadataSQL(alias string) (string, error) {
	if !assetSQLIdentifier.MatchString(alias) {
		return "", errors.New("invalid published null alias")
	}
	flags := make([]string, 0, len(wikiPublishedJSONColumns))
	for _, name := range wikiPublishedJSONColumns {
		flags = append(flags, `"`+alias+`"."`+name+`" IS NULL`)
	}
	return "jsonb_build_object('protocol','" + wikiPublishedNullProtocol + "','sql_nulls',jsonb_build_array(" +
		strings.Join(flags, ",") + "))", nil
}

// payload is built only by these fixed server SQL factories, never model or
// request SQL. Hashes are locators/integrity checks, NOT freshness authority.
func wikiPublishedNullMetadataValidSQL(payload string) string {
	// Extraction must be a complete operand before subtraction. A bare
	// arrow/key expression followed by -ARRAY changes PostgreSQL precedence
	// and can coerce the key literal as JSON during planning.
	n := "(" + payload + "->'null_metadata')"
	flags := "(" + n + "->'sql_nulls')"
	parts := []string{
		"jsonb_typeof(" + n + ")='object'", "(" + n + "-ARRAY['protocol','sql_nulls'])='{}'::jsonb",
		n + "->>'protocol'='" + wikiPublishedNullProtocol + "'", "jsonb_typeof(" + flags + ")='array'",
		"jsonb_array_length(CASE WHEN jsonb_typeof(" + flags + ")='array' THEN " + flags + " ELSE '[]'::jsonb END)=7",
		payload + "->>'null_metadata_digest'=encode(pg_catalog.sha256(convert_to(jsonb_build_array(" +
			payload + "->'page'," + n + ")::text,'UTF8')),'hex')",
	}
	for i, name := range wikiPublishedJSONColumns {
		flag := fmt.Sprintf("(%s->%d)", flags, i)
		parts = append(parts, "jsonb_typeof("+flag+")='boolean'",
			"jsonb_exists("+payload+"->'page','"+name+"')",
			"("+flag+"='false'::jsonb OR "+payload+"->'page'->'"+name+"'='null'::jsonb)")
	}
	return "COALESCE((" + strings.Join(parts, " AND ") + "),false)"
}

func wikiPublishedSnapshotMetadataSQL(alias string) string {
	q := `"` + alias + `"`
	return `NOT EXISTS(SELECT 1 FROM wiki_pages null_physical JOIN task_pending_ops null_snapshot
 ON null_snapshot.tenant_id=null_physical.tenant_id AND null_snapshot.scope='wiki_published_snapshot'
 AND null_snapshot.scope_id=null_physical.knowledge_base_id AND null_snapshot.dedup_key=null_physical.id
 AND null_snapshot.task_type='wiki:published_snapshot' AND null_snapshot.op='retained'
 WHERE null_physical.id=` + q + `.id AND null_physical.tenant_id=` + q + `.tenant_id
 AND null_physical.knowledge_base_id=` + q + `.knowledge_base_id AND null_physical.status='draft'
 AND null_snapshot.payload->'page'->>'version'=` + q + `.version::text
 AND NOT (` + wikiPublishedNullMetadataValidSQL("null_snapshot.payload") + `))`
}
