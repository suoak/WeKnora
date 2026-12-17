package types

import (
	"fmt"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AssetSourceReadPredicate excludes explicit revocation per document, including
// local published snapshots. Temporary connector failures/holds are not treated
// as permanent revocation. The alias is server-owned and strictly validated.
func AssetSourceReadPredicate(db *gorm.DB, alias string) (clause.Expr, error) {
	if !assetSQLIdentifier.MatchString(alias) {
		return clause.Expr{}, fmt.Errorf("invalid asset source alias")
	}
	if !AssetLifecycleGuardsEnabled(db) || !LegacyReadGuardsEnabled(db) {
		return clause.Expr{SQL: "1=1"}, nil
	}
	var quoted string
	if db.Name() == "postgres" {
		quoted = `"` + alias + `"`
	} else {
		quoted = "`" + alias + "`"
	}
	prefix := assetPredicatePrefix(quoted)
	source := quoted + ".metadata->>'datasource_id'"
	if db.Name() == "sqlite" {
		source = "CASE WHEN json_valid(" + quoted + ".metadata) THEN json_extract(" + quoted +
			".metadata,'$.datasource_id') ELSE NULL END"
	}
	return clause.Expr{SQL: fmt.Sprintf(`NOT EXISTS(SELECT 1 FROM feishu_legacy_resources %[2]sr
WHERE %[2]sr.knowledge_id=%[1]s.id AND %[2]sr.knowledge_base_id=%[1]s.knowledge_base_id AND %[2]sr.state='revoked')
AND NOT EXISTS(SELECT 1 FROM data_sources %[2]sd WHERE %[2]sd.id=(%[3]s)
AND %[2]sd.knowledge_base_id=%[1]s.knowledge_base_id AND %[2]sd.legacy_access_state='revoked')`,
		quoted, prefix, source)}, nil
}

func checkExplicitAssetSourceRevocation(db *gorm.DB, knowledge string) (err error) {
	started, beginErr := beginNativeNBusiness(db, knowledge, "", NativeWikiNamespaceNRevocationBusiness)
	if beginErr != nil {
		return beginErr
	}
	if started {
		defer finishNativeNBusiness(db, knowledge, "", NativeWikiNamespaceNRevocationBusiness, &err)
	}

	if knowledge == "" || !AssetLifecycleGuardsEnabled(db) || !LegacyReadGuardsEnabled(db) {
		return nil
	}
	predicate, err := AssetSourceReadPredicate(db, "asset_source")
	if err != nil {
		return err
	}
	if err = beginNativeNRead(db, "", NativeWikiNamespaceNRevocationSQL); err != nil {
		return err
	}
	var denied bool
	readErr := db.Raw(`SELECT EXISTS(SELECT 1 FROM knowledges asset_source WHERE asset_source.id=? AND NOT (`+
		predicate.SQL+`))`, knowledge).Scan(&denied).Error
	if err := endNativeNRead(db, "", NativeWikiNamespaceNRevocationSQL, readErr); err != nil {
		return err
	}
	if denied {
		return ErrLegacySourceRestricted
	}
	return nil
}
