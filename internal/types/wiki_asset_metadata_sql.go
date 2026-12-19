package types

import (
	"fmt"
	"strings"

	"github.com/Tencent/WeKnora/internal/assetlifecycle/wikiref"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// WikiAssetMetadataAffectedSQL is a restrictive lineage locator. A resolved
// hold never certifies metadata: a later missing-contributor publication needs
// independent fresh-output evidence, even when its old ordinary seal is valid.
func WikiAssetMetadataAffectedSQL(db *gorm.DB, alias string) (string, error) {
	if db == nil || db.Statement == nil || db.Statement.Context == nil {
		return "", fmt.Errorf("invalid Wiki metadata execution context")
	}
	db = db.Session(&gorm.Session{NewDB: true})
	if err := db.Statement.Context.Err(); err != nil {
		return "", err
	}
	if !assetSQLIdentifier.MatchString(alias) {
		return "", fmt.Errorf("invalid Wiki metadata alias")
	}
	q := `"` + alias + `"`
	sources, err := wikiref.SourceArraySQL(db.Name(), q)
	if err != nil {
		return "", err
	}
	expand := "json_each(" + sources + ") metadata_ref"
	id := "split_part(metadata_ref.value,'|',1)"
	if db.Name() == "postgres" {
		expand = "jsonb_array_elements_text(" + sources + ") metadata_ref(value)"
	} else {
		id = "CASE WHEN instr(metadata_ref.value,'|')>0 THEN substr(metadata_ref.value,1," +
			"instr(metadata_ref.value,'|')-1) ELSE metadata_ref.value END"
	}
	missingSeal := "1=1"
	hasSeal, err := wikiMetadataHasProvenance(db)
	if err != nil {
		return "", err
	}
	if hasSeal {
		if db.Name() == "postgres" {
			var softJSON bool
			if err := db.Raw("SELECT to_regprocedure('pg_catalog.pg_input_is_valid(text,text)') IS NOT NULL").
				Scan(&softJSON).Error; err != nil {
				return "", err
			}
			// Older backends cannot safely inspect malformed text JSON. Unknown
			// later lineage is then conservatively affected, never a raw cast
			// exception that blocks healthy unrelated rows or an implicit grant.
			if softJSON {
				parsed := `CASE WHEN pg_catalog.pg_input_is_valid(metadata_seal.source_versions,'jsonb')
 THEN metadata_seal.source_versions::jsonb ELSE '{}'::jsonb END`
				missingSeal = `NOT EXISTS(SELECT 1 FROM wiki_mcp_provenance metadata_seal
 WHERE metadata_seal.page_id=` + q + `.id AND metadata_seal.tenant_id=` + q + `.tenant_id
 AND metadata_seal.knowledge_base_id=` + q + `.knowledge_base_id
 AND jsonb_typeof(` + parsed + `)='object'
 AND jsonb_exists(` + parsed + `,metadata_hold.knowledge_id))`
			}
		} else {
			missingSeal = `NOT EXISTS(SELECT 1 FROM wiki_mcp_provenance metadata_seal,
 json_each(CASE WHEN json_valid(metadata_seal.source_versions) THEN metadata_seal.source_versions ELSE '{}' END) sv
 WHERE metadata_seal.page_id=` + q + `.id AND metadata_seal.tenant_id=` + q + `.tenant_id
 AND metadata_seal.knowledge_base_id=` + q + `.knowledge_base_id AND sv.key=metadata_hold.knowledge_id)`
		}
	}
	return `EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds metadata_hold
 WHERE metadata_hold.tenant_id=` + q + `.tenant_id AND metadata_hold.page_id=` + q + `.id
 AND metadata_hold.resolved_at IS NOT NULL AND metadata_hold.page_version<` + q + `.version
 AND (NOT EXISTS(SELECT 1 FROM ` + expand + ` WHERE ` + id + `=metadata_hold.knowledge_id) OR (` + missingSeal + `)))`, nil
}

func wikiMetadataHasProvenance(db *gorm.DB) (bool, error) {
	if db == nil || db.Statement == nil || db.Statement.Context == nil {
		return false, fmt.Errorf("invalid Wiki metadata execution context")
	}
	if err := db.Statement.Context.Err(); err != nil {
		return false, err
	}
	var query string
	switch db.Name() {
	case "postgres":
		query = "SELECT to_regclass('wiki_mcp_provenance') IS NOT NULL"
	case "sqlite":
		query = "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='wiki_mcp_provenance')"
	default:
		return false, fmt.Errorf("unsupported Wiki metadata backend")
	}
	var exists bool
	err := db.Session(&gorm.Session{NewDB: true}).Raw(query).Scan(&exists).Error
	return exists, err
}

// WikiAssetMetadataReadPredicate never replaces source/private/lifecycle
// checks. SQL only admits exact private fresh receipts for affected rows;
// operational failures remain errors and missing backend capability denies
// affected rows without hiding unrelated healthy pages.
func WikiAssetMetadataReadPredicate(db *gorm.DB, alias string) (clause.Expression, error) {
	if db == nil || db.Statement == nil || !assetSQLIdentifier.MatchString(alias) {
		return nil, fmt.Errorf("invalid Wiki metadata alias")
	}
	return wikiMetadataDeferredPredicate{alias: alias}, nil
}

type wikiMetadataDeferredPredicate struct{ alias string }

func (p wikiMetadataDeferredPredicate) Build(builder clause.Builder) {
	statement, ok := builder.(*gorm.Statement)
	if ok && statement != nil && statement.DB == nil {
		// AddError is promoted through Statement.DB; an invalid builder must
		// record an operational error rather than panic through a nil receiver.
		statement.DB = &gorm.DB{Config: &gorm.Config{}}
		builder.AddError(fmt.Errorf("invalid Wiki metadata execution database"))
		return
	}
	if ok && statement == nil {
		return // no error receiver exists on a nil *gorm.Statement
	}
	if !ok || statement.Context == nil {
		builder.AddError(fmt.Errorf("unsupported Wiki metadata SQL builder"))
		return
	}
	// Capability/schema reads belong to execution, not construction. A
	// cancelled builder remains a valid expression; executing it preserves
	// cancellation/dependency errors rather than fabricating a denial/grant.
	db := statement.DB.WithContext(statement.Context).Session(&gorm.Session{NewDB: true})
	visible, err := wikiAssetMetadataReadPredicate(db, p.alias)
	if err != nil {
		builder.AddError(err)
		return
	}
	visible.Build(builder)
}

func wikiAssetMetadataReadPredicate(db *gorm.DB, alias string) (clause.Expression, error) {
	if err := db.Statement.Context.Err(); err != nil {
		return nil, err
	}
	if owner, scoped := db.Statement.Context.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot); scoped && !owner.owns(db) {
		return nil, ErrAssetNotVisible
	}
	if db.Name() == "sqlite" {
		if probe, ok := db.Statement.Context.Value(wikiMetadataProbeKey{}).(*wikiMetadataProbe); ok {
			if probe == nil || !probe.active.Load() || !probe.owner.owns(db) {
				return nil, ErrAssetNotVisible
			}
			return clause.Expr{SQL: "true"}, nil // private bounded header Scan only, never returned to a caller
		}
	}
	affected, err := WikiAssetMetadataAffectedSQL(db, alias)
	if err != nil {
		return nil, err
	}
	if db.Name() == "sqlite" {
		if selected, ok := db.Statement.Context.Value(wikiMetadataSelectedKey{}).(*wikiMetadataSelected); ok {
			return selected.predicate(db, alias, affected)
		}
		// A server-issued verified page-read guard already proved current page
		// provenance and source closure for its exact allowlist. Affected rows
		// may reach SQL only when they are in that exact KB/ID allowlist; the
		// ordinary AfterFind verified-page guard revalidates each returned row.
		if scope, ok := db.Statement.Context.Value(wikiVerifiedReadKey{}).(wikiVerifiedRead); ok && scope.Guard != nil && scope.PageRestricted && scope.KB != "" {
			ids := scope.PageIDs
			if scope.GenerationPages != nil {
				ids = scope.GenerationPages()
			}
			if len(ids) > 4096 {
				return nil, ErrAssetNotVisible
			}
			if len(ids) > 0 {
				var b strings.Builder
				vars := make([]any, 0, len(ids)+1)
				vars = append(vars, scope.KB)
				for i, id := range ids {
					if id == "" || len(id) > 256 {
						return nil, ErrAssetNotVisible
					}
					if i > 0 {
						b.WriteByte(',')
					}
					b.WriteByte('?')
					vars = append(vars, id)
				}
				q := `"` + alias + `"`
				return clause.Expr{SQL: "NOT (" + affected + ") OR (" + q + ".knowledge_base_id=? AND " + q + ".id IN (" + b.String() + "))", Vars: vars}, nil
			}
		}
	}
	ready, err := WikiAssetMetadataSQLReady(db)
	if err != nil {
		return nil, err
	}
	if !ready {
		return clause.Expr{SQL: "NOT (" + affected + ")"}, nil
	}
	row, err := WikiAssetMetadataRowDigestSQL(alias)
	if err != nil {
		return nil, err
	}
	valid, arguments, err := wikiAssetMetadataValidSQL(db, alias, row)
	if err != nil {
		return nil, err
	}
	return clause.Expr{
		SQL: "CASE WHEN NOT (" + affected + ") THEN true ELSE " +
			"(SELECT count(*) FROM task_pending_ops metadata_receipt WHERE " + valid + ")=1 END",
		Vars: arguments,
	}, nil
}

func wikiAssetMetadataValidSQL(db *gorm.DB, alias, row string) (string, []any, error) {
	source, err := AssetSourceReadPredicate(db, "metadata_k")
	if err != nil {
		return "", nil, err
	}
	q := `"` + alias + `"`
	keys := []string{
		"protocol", "tenant_id", "knowledge_base_id", "page_id", "version", "row_sha256", "go_sha256",
		"seal_sha256", "dependency_sha256", "source_versions", "source_epochs", "navigation", "hold_sha256", "input_sha256",
		"immutable_sha256", "origin_receipt", "previous_receipt", "transfer_depth",
	}
	for i, key := range keys {
		keys[i] = "'" + key + "'"
	}
	p := "metadata_receipt.payload::jsonb"
	object := func(field string) string {
		return "CASE WHEN jsonb_typeof(" + p + "->'" + field + "')='object' THEN " +
			p + "->'" + field + "' ELSE '{}'::jsonb END"
	}
	array := func(field string) string {
		return "CASE WHEN jsonb_typeof(" + p + "->'" + field + "')='array' THEN " +
			p + "->'" + field + "' ELSE '[]'::jsonb END"
	}
	valid := `metadata_receipt.tenant_id=` + q + `.tenant_id AND metadata_receipt.scope=?
 AND metadata_receipt.scope_id=` + q + `.knowledge_base_id AND metadata_receipt.task_type='wiki:metadata_attestation'
 AND metadata_receipt.op='attested' AND metadata_receipt.claimed_at IS NULL AND metadata_receipt.fail_count=0
	AND metadata_receipt.dedup_key=encode(pg_catalog.sha256(convert_to(metadata_receipt.payload::jsonb::text,'UTF8')),'hex')
 AND octet_length(metadata_receipt.payload::jsonb::text)<=262144
 AND jsonb_typeof(` + p + `)='object' AND (` + p + `-ARRAY[` + strings.Join(keys, ",") + `])='{}'::jsonb
 AND (SELECT count(*) FROM jsonb_object_keys(` + p + `))=18
 AND ` + p + `->>'protocol'=? AND ` + p + `->>'tenant_id'=` + q + `.tenant_id::text
 AND ` + p + `->>'knowledge_base_id'=` + q + `.knowledge_base_id AND ` + p + `->>'page_id'=` + q + `.id
 AND jsonb_typeof(` + p + `->'version')='number' AND ` + p + `->>'version'=` + q + `.version::text
 AND ` + p + `->>'row_sha256'=` + row + `
 AND jsonb_typeof(` + p + `->'source_versions')='object' AND jsonb_typeof(` + p + `->'source_epochs')='object'
 AND jsonb_typeof(` + p + `->'navigation')='array'
 AND (SELECT count(*) FROM jsonb_object_keys(` + object("source_versions") + `)) BETWEEN 1 AND 2048
 AND (SELECT count(*) FROM jsonb_object_keys(` + object("source_versions") + `))=
 (SELECT count(*) FROM jsonb_object_keys(` + object("source_epochs") + `))
 AND NOT EXISTS(SELECT 1 FROM jsonb_each(` + object("source_versions") + `) metadata_source
 LEFT JOIN knowledges metadata_k ON metadata_k.id=metadata_source.key
 LEFT JOIN document_access_epochs metadata_epoch ON metadata_epoch.knowledge_id=metadata_k.id
 WHERE metadata_k.id IS NULL OR metadata_k.tenant_id<>` + q + `.tenant_id
	OR metadata_k.knowledge_base_id<>` + q + `.knowledge_base_id OR metadata_k.deleted_at IS NOT NULL
	OR NOT COALESCE((` + source.SQL + `),false)
	OR metadata_epoch.generation IS NULL OR metadata_epoch.generation<1
	OR metadata_epoch.incarnation IS NULL OR metadata_epoch.incarnation !~ '^[0-9a-f]{32}$'
 OR jsonb_typeof(metadata_source.value)<>'string' OR trim(both '"' from metadata_source.value::text)!~'^[0-9a-f]{64}$'
 OR (` + p + `->'source_epochs'->metadata_source.key) IS DISTINCT FROM
 jsonb_build_array(metadata_k.tenant_id::text,metadata_k.knowledge_base_id,
 metadata_epoch.generation::text,metadata_epoch.incarnation))
 AND jsonb_array_length(` + array("navigation") + `)<=64`
	folderDigest, err := WikiAssetMetadataNavigationDigestSQL("folder", "metadata_folder")
	if err != nil {
		return "", nil, err
	}
	parentDigest, err := WikiAssetMetadataParentDigestSQL("metadata_parent")
	if err != nil {
		return "", nil, err
	}
	valid += ` AND NOT EXISTS(SELECT 1 FROM jsonb_array_elements(` + array("navigation") + `) metadata_nav
 LEFT JOIN wiki_folders metadata_folder ON metadata_nav->>'kind'='folder'
 AND metadata_folder.id=metadata_nav->>'id' AND metadata_folder.tenant_id=` + q + `.tenant_id
 AND metadata_folder.knowledge_base_id=` + q + `.knowledge_base_id AND metadata_folder.deleted_at IS NULL
 LEFT JOIN wiki_pages metadata_parent ON metadata_nav->>'kind'='page'
 AND metadata_parent.id=metadata_nav->>'id' AND metadata_parent.tenant_id=` + q + `.tenant_id
 AND metadata_parent.knowledge_base_id=` + q + `.knowledge_base_id AND metadata_parent.deleted_at IS NULL
 WHERE jsonb_typeof(metadata_nav)<>'object' OR (metadata_nav-ARRAY['kind','id','sha256'])<>'{}'::jsonb
 OR COALESCE(metadata_nav->>'kind','') NOT IN ('folder','page')
 OR CASE WHEN metadata_nav->>'kind'='folder' THEN
 metadata_folder.id IS NULL OR metadata_nav->>'sha256' IS DISTINCT FROM ` + folderDigest + `
 ELSE metadata_parent.id IS NULL OR metadata_parent.slug<>` + q + `.parent_slug
 OR metadata_nav->>'sha256' IS DISTINCT FROM ` + parentDigest + `
 OR EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds metadata_parent_hold
 WHERE metadata_parent_hold.tenant_id=metadata_parent.tenant_id AND metadata_parent_hold.page_id=metadata_parent.id
 AND metadata_parent_hold.resolved_at IS NULL) END)
 AND jsonb_array_length(` + array("navigation") + `)=(SELECT count(DISTINCT (n->>'kind',n->>'id'))
 FROM jsonb_array_elements(` + array("navigation") + `) n)
 AND (` + q + `.folder_id='' OR EXISTS(SELECT 1 FROM jsonb_array_elements(` + array("navigation") + `) n
 WHERE n->>'kind'='folder' AND n->>'id'=` + q + `.folder_id))
 AND ((` + q + `.parent_slug='' AND NOT EXISTS(SELECT 1 FROM jsonb_array_elements(` + array("navigation") + `) n
 WHERE n->>'kind'='page')) OR (` + q + `.parent_slug<>'' AND
 (SELECT count(*) FROM jsonb_array_elements(` + array("navigation") + `) n WHERE n->>'kind'='page')=1))`
	for _, field := range []string{"go_sha256", "seal_sha256", "dependency_sha256", "hold_sha256", "input_sha256"} {
		valid += " AND " + p + "->>'" + field + "' ~ '^[0-9a-f]{64}$'"
	}
	immutable, err := WikiAssetMetadataImmutableDigestSQL(alias)
	if err != nil {
		return "", nil, err
	}
	valid += " AND " + p + "->>'immutable_sha256'=" + immutable
	valid += " AND " + wikiMetadataLineageSQL()
	valid += " AND " + wikiPublishedSnapshotMetadataSQL(alias)
	arguments := append([]any{WikiAssetMetadataAttestationScope, WikiAssetMetadataProtocol}, source.Vars...)
	return valid, arguments, nil
}
