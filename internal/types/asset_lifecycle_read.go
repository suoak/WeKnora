package types

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrAssetNotVisible is a lifecycle denial, independent of source and document ACL.
var ErrAssetNotVisible = errors.New("knowledge asset is not active")

const assetLifecyclePluginName = "knowhub.asset_lifecycle_read"

// WithAssetReadScope preserves an existing response/worker ledger or creates
// one for direct service calls. It records provenance and grants no authority.
func WithAssetReadScope(ctx context.Context) context.Context {
	if scope, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope); ok && scope != nil {
		return ctx
	}
	return WithLegacyReadScope(ctx)
}

type assetLifecyclePlugin struct{}

func (assetLifecyclePlugin) Name() string { return assetLifecyclePluginName }

func (assetLifecyclePlugin) Initialize(db *gorm.DB) error {
	filter := func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		table := tx.Statement.Table
		var predicate string
		switch table {
		case "knowledges":
			predicate = `NOT EXISTS(SELECT 1 FROM knowledge_asset_lifecycles a
WHERE a.tenant_id=knowledges.tenant_id AND a.knowledge_id=knowledges.id AND a.state<>'active')`
		case "chunks":
			predicate = `EXISTS(SELECT 1 FROM knowledges ak WHERE ak.id=chunks.knowledge_id
AND ak.tenant_id=chunks.tenant_id AND ak.deleted_at IS NULL) AND
NOT EXISTS(SELECT 1 FROM knowledge_asset_lifecycles a WHERE a.tenant_id=chunks.tenant_id
AND a.knowledge_id=chunks.knowledge_id AND a.state<>'active')`
		case "wiki_pages":
			predicate = assetWikiVisibleSQL(tx.Name()) + ` AND NOT EXISTS(
SELECT 1 FROM knowledge_asset_wiki_holds h JOIN knowledge_asset_lifecycles a
ON a.tenant_id=h.tenant_id AND a.knowledge_id=h.knowledge_id WHERE h.tenant_id=wiki_pages.tenant_id
AND h.page_id=wiki_pages.id AND h.resolved_at IS NULL AND a.state<>'active')`
		case "wiki_page_revisions":
			predicate = `NOT EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds h JOIN knowledge_asset_lifecycles a
ON a.tenant_id=h.tenant_id AND a.knowledge_id=h.knowledge_id WHERE h.tenant_id=wiki_page_revisions.tenant_id
AND h.page_id=wiki_page_revisions.page_id AND h.page_version>=wiki_page_revisions.version AND a.state<>'active')`
		default:
			return
		}
		tx.Statement.AddClause(clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: predicate}}})
	}
	if err := db.Callback().Query().Before("gorm:query").Register(assetLifecyclePluginName, filter); err != nil {
		return err
	}
	if err := db.Callback().Row().Before("gorm:row").Register(assetLifecyclePluginName, filter); err != nil {
		return err
	}
	write := func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		id, _, scoped := AssetTaskFence(tx.Statement.Context)
		if !scoped || id == "" {
			return
		}
		table := tx.Statement.Table
		if table != "knowledges" && table != "chunks" && table != "wiki_pages" &&
			!strings.HasPrefix(table, "embeddings") {
			return
		}
		if err := CheckAssetDocumentRead(tx.Session(&gorm.Session{NewDB: true}), id, ""); err != nil {
			_ = tx.AddError(err)
		}
	}
	if err := db.Callback().Create().Before("gorm:create").Register(assetLifecyclePluginName, write); err != nil {
		return err
	}
	if err := db.Callback().Update().Before("gorm:update").Register(assetLifecyclePluginName, write); err != nil {
		return err
	}
	return db.Callback().Delete().Before("gorm:delete").Register(assetLifecyclePluginName, write)
}

// EnableAssetLifecycleGuards installs visibility checks on a migrated database.
// Neither internal source-sync contexts nor Unscoped confer a read exemption.
func EnableAssetLifecycleGuards(db *gorm.DB) (*gorm.DB, error) {
	if !AssetLifecycleGuardsEnabled(db) {
		if err := db.Use(assetLifecyclePlugin{}); err != nil {
			return nil, err
		}
	}
	return db.Session(&gorm.Session{NewDB: true}), nil
}

// AssetLifecycleGuardsEnabled is a database property, never a request flag.
func AssetLifecycleGuardsEnabled(db *gorm.DB) bool {
	if db == nil || db.Config == nil {
		return false
	}
	_, enabled := db.Config.Plugins[assetLifecyclePluginName]
	return enabled
}

// CheckAssetObservedVersions prevents a trash/restore cycle from validating an
// earlier response merely because the asset is active again by output time.
func CheckAssetObservedVersions(db *gorm.DB) error {
	if !AssetLifecycleGuardsEnabled(db) {
		return nil
	}
	scope, ok := db.Statement.Context.Value(legacyReadScopeContextKey).(*legacyReadScope)
	if !ok {
		return nil
	}
	scope.mu.Lock()
	observed := make(map[string]int64, len(scope.assetVersions))
	for id, version := range scope.assetVersions {
		observed[id] = version
	}
	scope.mu.Unlock()
	for id, version := range observed {
		var current int64
		if err := db.Raw(`SELECT COALESCE((SELECT version FROM knowledge_asset_lifecycles WHERE knowledge_id=?),0)`,
			id).Scan(&current).Error; err != nil {
			return err
		}
		if current != version {
			return ErrAssetTaskSuperseded
		}
	}
	return nil
}

// CheckAssetDocumentRead covers direct-ID/hydrated reads and final response
// validation. It deliberately precedes all legacy source bypass paths.
func CheckAssetDocumentRead(db *gorm.DB, id, kb string) error {
	if !AssetLifecycleGuardsEnabled(db) || id == "" {
		return nil
	}
	var visible bool
	err := db.Raw(`SELECT EXISTS(SELECT 1 FROM knowledges k WHERE k.id=? AND k.deleted_at IS NULL
AND NOT EXISTS(SELECT 1 FROM knowledge_asset_lifecycles a WHERE a.tenant_id=k.tenant_id
AND a.knowledge_id=k.id AND a.state<>'active'))`, id).Scan(&visible).Error
	if err != nil {
		return err
	}
	if !visible {
		return ErrAssetNotVisible
	}
	var version int64
	if err := db.Raw(`SELECT COALESCE((SELECT version FROM knowledge_asset_lifecycles WHERE knowledge_id=?),0)`,
		id).Scan(&version).Error; err != nil {
		return err
	}
	if taskID, expected, task := AssetTaskFence(db.Statement.Context); task && (taskID != id || expected != version) {
		if taskID == id || version != 0 {
			return ErrAssetTaskSuperseded
		}
	}
	if scope, ok := db.Statement.Context.Value(legacyReadScopeContextKey).(*legacyReadScope); ok {
		scope.mu.Lock()
		if scope.assetVersions == nil {
			scope.assetVersions = map[string]int64{}
		}
		previous, observed := scope.assetVersions[id]
		if !observed {
			scope.assetVersions[id] = version
		}
		scope.mu.Unlock()
		if observed && previous != version {
			return ErrAssetTaskSuperseded
		}
	}
	recordLegacyDocumentRead(db.Statement.Context, id, kb)
	return nil
}

func assetWikiVisibleSQL(dialect string) string {
	if dialect == "postgres" {
		return `NOT EXISTS(SELECT 1 FROM
jsonb_array_elements_text(COALESCE(wiki_pages.source_refs::jsonb,'[]'::jsonb)) ref(id)
JOIN knowledge_asset_lifecycles a ON a.knowledge_id=ref.id AND a.tenant_id=wiki_pages.tenant_id
WHERE a.state<>'active')`
	}
	return `NOT EXISTS(SELECT 1 FROM json_each(COALESCE(wiki_pages.source_refs,'[]')) ref
JOIN knowledge_asset_lifecycles a ON a.knowledge_id=ref.value AND a.tenant_id=wiki_pages.tenant_id
WHERE a.state<>'active')`
}

// CheckAssetWikiPageRead refuses the entire stale body if any contribution is
// inactive. The surviving source records and page identity remain intact.
func CheckAssetWikiPageRead(db *gorm.DB, page *WikiPage) error {
	if !AssetLifecycleGuardsEnabled(db) || page == nil || len(page.SourceRefs) == 0 {
		return nil
	}
	var blocked int64
	err := db.Table("knowledge_asset_lifecycles").Where("tenant_id=? AND knowledge_id IN ? AND state<>'active'",
		page.TenantID, []string(page.SourceRefs)).Count(&blocked).Error
	if err != nil {
		return err
	}
	if blocked != 0 {
		return fmt.Errorf("wiki contribution invalid: %w", ErrAssetNotVisible)
	}
	var known []string
	if err := db.Table("knowledges").Where("tenant_id=? AND id IN ? AND deleted_at IS NULL",
		page.TenantID, []string(page.SourceRefs)).Pluck("id", &known).Error; err != nil {
		return err
	}
	for _, id := range known {
		recordLegacyDocumentRead(db.Statement.Context, id, page.KnowledgeBaseID)
	}
	return nil
}
