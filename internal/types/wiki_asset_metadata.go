package types

import (
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"
)

// WikiAssetMetadataAttestationScope is a private, insert-only application
// ledger. It is never a task queue or a request/model supplied capability.
// Application retention does not protect against privileged direct SQL.
const WikiAssetMetadataAttestationScope = "wiki_asset_metadata_attest"

var ErrWikiMetadataAttestationReserved = errors.New("Wiki metadata attestation is a reserved ledger")

// Fixed persisted fields, not a payload-selected projection. Keep this list
// exhaustive: catalog and struct differential tests reject silent additions.
var wikiAssetMetadataColumns = [...]string{
	"id", "tenant_id", "knowledge_base_id", "slug", "title", "page_type", "status", "content", "summary",
	"aliases", "parent_slug", "folder_id", "category_path", "wiki_path", "depth", "sort_order", "source_refs",
	"chunk_refs", "in_links", "out_links", "page_metadata", "version", "last_edit_source", "last_editor_id",
	"created_at", "updated_at", "deleted_at",
}

// WikiAssetMetadataRowDigestSQL binds the complete selected row. Call only on
// a validated native row alias, including AFTER retained snapshot substitution.
// A digest is an identity check, never evidence of fresh source-only generation.
func WikiAssetMetadataRowDigestSQL(alias string) (string, error) {
	return wikiAssetMetadataTupleSQL(alias, "wiki-asset-selected-row/v1", wikiAssetMetadataColumns[:])
}

// A private bookkeeping transfer may change only these four columns. Even
// SQL NULL/JSON null and timestamp spelling in every other column remain
// independently bound; Go hydration is not a substitute for physical identity.
func WikiAssetMetadataImmutableDigestSQL(alias string) (string, error) {
	columns := make([]string, 0, len(wikiAssetMetadataColumns)-4)
	for _, name := range wikiAssetMetadataColumns {
		if name != "in_links" && name != "out_links" && name != "updated_at" && name != "status" {
			columns = append(columns, name)
		}
	}
	return wikiAssetMetadataTupleSQL(alias, "wiki-asset-bookkeeping-immutable/v1", columns)
}

func wikiAssetMetadataTupleSQL(alias, protocol string, columns []string) (string, error) {
	if !assetSQLIdentifier.MatchString(alias) {
		return "", errors.New("invalid Wiki metadata row alias")
	}
	fields := []string{"'" + protocol + "'"}
	for _, name := range columns {
		column := `"` + alias + `"."` + name + `"`
		value := column
		switch name {
		case "tenant_id":
			value += "::text"
		case "created_at", "updated_at", "deleted_at":
			value = "to_char(" + column + ` AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US"Z"')`
		}
		fields = append(fields, "jsonb_build_array("+column+" IS NULL,"+value+")")
	}
	return "encode(pg_catalog.sha256(convert_to(jsonb_build_array(" +
		strings.Join(fields, ",") + ")::text,'UTF8')),'hex')", nil
}

// Kind is selected by trusted code, never interpolated from a ledger payload.
func WikiAssetMetadataNavigationDigestSQL(kind, alias string) (string, error) {
	switch kind {
	case "page":
		return WikiAssetMetadataRowDigestSQL(alias)
	case "folder":
		return wikiAssetMetadataTupleSQL(alias, "wiki-asset-folder-row/v1", []string{
			"id", "tenant_id", "knowledge_base_id", "parent_id", "name", "path", "depth", "sort_order",
			"origin", "retain_empty", "created_at", "updated_at", "deleted_at",
		})
	default:
		return "", errors.New("invalid Wiki metadata navigation kind")
	}
}

// A parent's row alone does not bind its complete source closure. Bind the
// original provenance transport too: a closure-only reseal must invalidate
// this dependency even if the parent's display/navigation bytes did not move.
// This is an identity dependency, not an alternate source authorization path.
func WikiAssetMetadataParentDigestSQL(alias string) (string, error) {
	row, err := WikiAssetMetadataRowDigestSQL(alias)
	if err != nil {
		return "", err
	}
	q := `"` + alias + `"`
	return `(SELECT CASE WHEN count(*)=1 THEN min(encode(pg_catalog.sha256(convert_to(
 jsonb_build_array('wiki-asset-parent-dependency/v1',` + row + `,metadata_parent_seal.page_sha256,
 metadata_parent_seal.dependency_sha256,metadata_parent_seal.source_versions)::text,'UTF8')),'hex')) END
 FROM wiki_mcp_provenance metadata_parent_seal WHERE metadata_parent_seal.page_id=` + q + `.id
 AND metadata_parent_seal.tenant_id=` + q + `.tenant_id
 AND metadata_parent_seal.knowledge_base_id=` + q + `.knowledge_base_id)`, nil
}

// WikiAssetMetadataSQLReady checks the exact built-in/schema contract without
// installing an extension or accepting an observed legacy digest as authority.
// Missing capability permits callers to deny affected rows while preserving
// unrelated healthy reads; operational and cancellation errors propagate.
func WikiAssetMetadataSQLReady(db *gorm.DB) (bool, error) {
	db = db.Session(&gorm.Session{NewDB: true})
	if err := db.Statement.Context.Err(); err != nil {
		return false, err
	}
	if db.Name() != "postgres" {
		return false, nil
	}
	var ready bool
	if err := db.Raw(`SELECT to_regprocedure('pg_catalog.sha256(bytea)') IS NOT NULL
	 AND to_regprocedure('pg_catalog.convert_to(text,name)') IS NOT NULL
	 AND to_regprocedure('pg_catalog.pg_input_is_valid(text,text)') IS NOT NULL`).Row().Scan(&ready); err != nil {
		return false, err
	}
	if !ready {
		return false, nil
	}
	var columns []struct {
		Name string
		Type string
	}
	if err := db.Raw(`SELECT attname AS name,format_type(atttypid,atttypmod) AS type
 FROM pg_attribute WHERE attrelid='wiki_pages'::regclass AND attnum>0 AND NOT attisdropped
 ORDER BY attnum`).Scan(&columns).Error; err != nil {
		return false, err
	}
	if len(columns) != len(wikiAssetMetadataColumns) {
		return false, nil
	}
	expected := map[string]bool{}
	for _, name := range wikiAssetMetadataColumns {
		expected[name] = true
	}
	for _, column := range columns {
		if !expected[column.Name] {
			return false, nil
		}
		delete(expected, column.Name)
		switch column.Name {
		case "created_at", "updated_at", "deleted_at":
			if column.Type != "timestamp with time zone" {
				return false, nil
			}
		case "aliases", "category_path", "source_refs", "chunk_refs", "in_links", "out_links", "page_metadata":
			if column.Type != "jsonb" {
				return false, nil
			}
		}
	}
	if len(expected) != 0 {
		return false, fmt.Errorf("Wiki metadata catalog identity changed")
	}
	return true, nil
}
