package types

import (
	"context"
	"errors"
	"fmt"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrLegacySourceRestricted = errors.New("Feishu source access requires verification")

const legacyReadGuardSetting = "knowhub.feishu_legacy_read_guard"

type legacyReadGuardPlugin struct {
	filter                            func(*gorm.DB)
	nativeQuery, nativeRow, nativeRaw func(*gorm.DB)
}

func (*legacyReadGuardPlugin) Name() string { return legacyReadGuardSetting }
func (p *legacyReadGuardPlugin) Initialize(db *gorm.DB) error {
	// Scan projections (wiki title/summary/index/count endpoints) do not run
	// AfterFind. Apply the same KB restriction before executing their SQL.
	filter := func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		// A private closed execution must pass its gate before ANY legacy
		// bypass. This only restricts execution; it grants no source access.
		if err := p.wikiNativeLegacyGate(tx); err != nil {
			_ = tx.AddError(err)
			return
		}
		if _, internal := SyncExecutionFromContext(tx.Statement.Context); internal {
			return
		}
		base, table := resourceQueryIdentity(tx)
		switch base {
		case "wiki_pages", "wiki_page_revisions", "wiki_folders", "wiki_page_issues":
			if kb := LegacyWikiCleanupKB(tx.Statement.Context); kb != "" {
				tx.Statement.AddClause(clause.Where{Exprs: []clause.Expression{clause.Eq{
					Column: clause.Column{Table: table, Name: "knowledge_base_id"}, Value: kb,
				}}})
				return
			}
			if scope, ok := tx.Statement.Context.Value(wikiVerifiedReadKey{}).(wikiVerifiedRead); ok &&
				scope.Guard != nil {
				if base == "wiki_page_revisions" || base == "wiki_page_issues" {
					_ = tx.AddError(ErrLegacySourceRestricted)
					return
				}
				if err := scope.Guard(tx, "", scope.KB, nil); err != nil {
					_ = tx.AddError(err)
					return
				}
				tx.Statement.AddClause(
					clause.Where{
						Exprs: []clause.Expression{
							clause.Eq{
								Column: clause.Column{Table: table, Name: "knowledge_base_id"},
								Value:  scope.KB,
							},
						},
					},
				)
				if base == "wiki_pages" && scope.PageRestricted {
					ids := scope.PageIDs
					if scope.GenerationPages != nil {
						ids = scope.GenerationPages()
					}
					values := make([]interface{}, 0, len(ids))
					for _, id := range ids {
						values = append(values, id)
					}
					tx.Statement.AddClause(
						clause.Where{
							Exprs: []clause.Expression{
								clause.IN{Column: clause.Column{Table: table, Name: "id"}, Values: values},
							},
						},
					)
				}
				return
			}
			if LocalSourceContentRead(tx.Statement.Context) {
				return
			}
			column := clause.Column{Table: table, Name: "knowledge_base_id"}
			tx.Statement.AddClause(clause.Where{Exprs: []clause.Expression{
				legacySourceKBReadExpression(tx.Statement.Context, column),
			}})
		}
	}
	p.filter = filter
	if err := p.installWikiNativeGates(db); err != nil {
		return err
	}
	if err := db.Callback().Query().Before("gorm:query").Register(legacyReadGuardSetting, filter); err != nil {
		return err
	}
	return db.Callback().Row().Before("gorm:row").Register(legacyReadGuardSetting, filter)
}

// Reuse the existing source projection policy for each derived contribution.
// Server-issued exact/generation proofs retain their existing guarded path;
// their validity is checked by the source plugin and final output boundary.
func assetSourceProjectionRequired(db *gorm.DB) bool {
	if !LegacyReadGuardsEnabled(db) {
		return false
	}
	ctx := db.Statement.Context
	if _, internal := SyncExecutionFromContext(ctx); internal {
		return false
	}
	if LegacyWikiCleanupKB(ctx) != "" || LocalSourceContentRead(ctx) {
		return false
	}
	scope, ok := ctx.Value(wikiVerifiedReadKey{}).(wikiVerifiedRead)
	return !ok || scope.Guard == nil
}

func legacySourceKBReadExpression(ctx context.Context, column clause.Column) clause.Expr {
	prefix := assetPredicatePrefix(column.Table)
	predicate := fmt.Sprintf(`NOT EXISTS (SELECT 1 FROM feishu_legacy_resources %[1]sr
WHERE %[1]sr.knowledge_base_id=? AND %[1]sr.state IN ('hold','revoked'))
AND NOT EXISTS (SELECT 1 FROM data_sources %[1]sd WHERE %[1]sd.knowledge_base_id=?
AND (%[1]sd.legacy_access_state='revoked' OR (%[1]sd.legacy_access_state='hold' AND NOT EXISTS (
SELECT 1 FROM knowledge_bases %[1]sb WHERE %[1]sb.id=%[1]sd.knowledge_base_id AND %[1]sb.tenant_id=?))))`, prefix)
	return clause.Expr{SQL: predicate, Vars: []any{column, column, WorkspaceWebReadTenant(ctx)}}
}

// Installed on the real APP database after formal migration. Tests that use
// deliberately partial schemas do not silently invent source policy tables.
func EnableLegacyReadGuards(db *gorm.DB) *gorm.DB {
	// Register once at startup. GORM intentionally discards statement Settings
	// in some NewDB sessions (including hooks), whereas database plugins survive
	// those clones. Never put this security switch on a mutable request statement.
	if _, enabled := db.Config.Plugins[legacyReadGuardSetting]; !enabled {
		if err := db.Use(&legacyReadGuardPlugin{}); err != nil {
			panic("cannot install mandatory Feishu source read guards")
		}
	}
	return db.Session(&gorm.Session{NewDB: true})
}

func LegacyReadGuardsEnabled(db *gorm.DB) bool {
	if db == nil || db.Config == nil {
		return false
	}
	_, enabled := db.Config.Plugins[legacyReadGuardSetting]
	return enabled
}

// Until derived provenance and mixed document ACLs are reliable, an uncertain
// legacy source closes the whole affected KB. No body is released then filtered.
func CheckLegacySourceRead(db *gorm.DB, knowledgeID, kbID string) error {
	if err := CheckAssetDocumentRead(db, knowledgeID, kbID); err != nil {
		return err
	}
	return CheckKnowledgeSourceAuthority(db, knowledgeID, kbID)
}

// CheckKnowledgeSourceAuthority checks the existing private/source policy only.
// It grants no document read or lifecycle exemption. Lifecycle orchestration
// uses it for retained identities; every body reader must still call
// CheckLegacySourceRead. The caller must load the persisted KB/tenant binding.
func CheckKnowledgeSourceAuthority(db *gorm.DB, knowledgeID, kbID string) error {
	if err := checkNativeWikiKBSourceShape(db, knowledgeID); err != nil {
		return err
	}
	if err := CheckPrivateKBRead(db, knowledgeID, kbID); err != nil {
		return err
	}
	if err := checkExplicitAssetSourceRevocation(db, knowledgeID); err != nil {
		return err
	}
	if !LegacyReadGuardsEnabled(db) {
		return nil
	}
	if _, internal := SyncExecutionFromContext(db.Statement.Context); internal {
		return nil
	}
	if kbID == "" && knowledgeID != "" {
		if err := db.Raw("SELECT knowledge_base_id FROM knowledges WHERE id=?", knowledgeID).Scan(&kbID).
			Error; err != nil {
			return err
		}
	}
	if kbID == "" {
		return nil
	}
	if knowledgeID == "" && kbID == LegacyWikiCleanupKB(db.Statement.Context) {
		return nil
	}
	if scoped, err := CheckExactDocumentRead(db.Statement.Context, knowledgeID, kbID); scoped {
		return err
	}
	if scoped, err := CheckWikiVerifiedRead(db, knowledgeID, kbID, nil); scoped {
		return err
	}
	if scoped, err := checkOrdinaryTaskDocumentRead(db, knowledgeID, kbID); scoped {
		return err
	}
	if LocalSourceContentRead(db.Statement.Context) {
		var alive bool
		if err := db.Raw(`SELECT EXISTS(SELECT 1 FROM knowledge_bases k
JOIN tenants t ON t.id=k.tenant_id WHERE k.id=? AND k.deleted_at IS NULL
AND t.status='active' AND t.deleted_at IS NULL)`, kbID).Scan(&alive).Error; err != nil {
			return err
		}
		if !alive {
			return ErrLegacySourceRestricted
		}
		if knowledgeID != "" {
			recordLegacyDocumentRead(db.Statement.Context, knowledgeID, kbID)
		}
		recordLegacyRead(db.Statement.Context, kbID)
		return nil
	}
	// Read source classification in one current SQL snapshot. This path is
	// repeated by candidate hydration and final validation; separate per-flag
	// queries multiplied that work without adding an authorization boundary.
	const managedSQL = `EXISTS(SELECT 1 FROM feishu_legacy_resources WHERE knowledge_base_id=?)
OR EXISTS(SELECT 1 FROM data_sources WHERE knowledge_base_id=? AND
(type IN ('feishu','feishu_drive','lark','lark_drive') OR legacy_access_state<>'unmanaged'))`
	var source struct{ Personal, ExactReceipt, Managed bool }
	if knowledgeID == "" {
		if err := beginNativeWikiKBStep(db, kbID, NativeWikiKBManaged); err != nil {
			return err
		}
		readErr := db.Raw("SELECT ("+managedSQL+") AS managed", kbID, kbID).Scan(&source).Error
		if err := endNativeWikiKBStep(db, kbID, NativeWikiKBManaged, readErr); err != nil {
			return err
		}
	} else {
		if err := db.Raw(`SELECT
EXISTS(SELECT 1 FROM knowledges WHERE id=? AND channel='feishu_personal') AS personal,
EXISTS(SELECT 1 FROM task_pending_ops WHERE scope=? AND scope_id=?) AS exact_receipt,
(`+managedSQL+`) AS managed`, knowledgeID, PersonalExactReceiptScope, knowledgeID, kbID, kbID).
			Scan(&source).Error; err != nil {
			return err
		}
		if source.Personal {
			handedOff, err := VerifiedSourceHandoff(db, knowledgeID, kbID)
			if err != nil {
				return err
			}
			if handedOff {
				recordSourceHandoffRead(db.Statement.Context, knowledgeID, kbID)
			} else {
				// Published personal content requires its local receipt capability;
				// missing receipts and pre-publication files never fall back to a
				// generic workspace read, even in an otherwise unmanaged KB.
				return ErrLegacySourceRestricted
			}
		}
		// A work receipt is not serving permission. Until a current exact
		// serving proof is issued, even a workspace Web read stays closed.
		if source.ExactReceipt {
			return ErrLegacySourceRestricted
		}
	}
	if !source.Managed {
		return nil
	}
	var valid struct{ TenantID uint64 }
	if err := beginNativeWikiKBStep(db, kbID, NativeWikiKBTenant); err != nil {
		return err
	}
	err := db.Raw(`SELECT k.tenant_id FROM knowledge_bases k JOIN tenants t ON t.id=k.tenant_id
WHERE k.id=? AND k.deleted_at IS NULL AND t.status='active' AND t.deleted_at IS NULL`, kbID).Scan(&valid).Error
	err = endNativeWikiKBStep(db, kbID, NativeWikiKBTenant, err)
	if err != nil {
		return err
	}
	if valid.TenantID == 0 {
		return ErrLegacySourceRestricted
	}
	// A connector's health is not a workspace membership decision. Metadata,
	// settings and deletion admission remain available to local Web members;
	// document output still goes through its own receipt/ACL boundary.
	if WorkspaceWebReadTenant(db.Statement.Context) == valid.TenantID && knowledgeID == "" &&
		KnowledgeBaseCatalogTenant(db.Statement.Context) == 0 {
		recordLegacyRead(db.Statement.Context, kbID)
		return nil
	}
	if WorkspaceWebReadTenant(db.Statement.Context) == valid.TenantID && knowledgeID != "" {
		var denied bool
		if err := db.Raw(`SELECT
 EXISTS(SELECT 1 FROM feishu_legacy_resources
 WHERE knowledge_base_id=? AND knowledge_id=? AND state IN ('hold','revoked'))
 OR EXISTS(SELECT 1 FROM data_sources d JOIN knowledges k ON k.metadata->>'datasource_id'=d.id
 WHERE k.id=? AND d.knowledge_base_id=? AND d.deleted_at IS NULL AND d.legacy_access_state='revoked')`,
			kbID, knowledgeID, knowledgeID, kbID).Scan(&denied).Error; err != nil {
			return err
		}
		if denied {
			return ErrLegacySourceRestricted
		}
		recordLegacyDocumentRead(db.Statement.Context, knowledgeID, kbID)
		recordLegacyRead(db.Statement.Context, kbID)
		return nil
	}
	var denied bool
	sourceStates := []string{"hold", "revoked"}
	if WorkspaceWebReadTenant(db.Statement.Context) == valid.TenantID {
		sourceStates = []string{"revoked"}
	}
	if err := beginNativeWikiKBStep(db, kbID, NativeWikiKBDenied); err != nil {
		return err
	}
	err = db.Raw(`SELECT EXISTS(SELECT 1 FROM feishu_legacy_resources lr
WHERE knowledge_base_id=? AND state IN ('hold','revoked')
 AND (?=0 OR EXISTS(SELECT 1 FROM knowledges existing_doc
 WHERE existing_doc.id=lr.knowledge_id AND existing_doc.deleted_at IS NULL)))
 OR EXISTS(SELECT 1 FROM data_sources WHERE knowledge_base_id=? AND legacy_access_state IN ?)`,
		kbID, WorkspaceWebReadTenant(db.Statement.Context), kbID, sourceStates).Scan(&denied).Error
	err = endNativeWikiKBStep(db, kbID, NativeWikiKBDenied, err)
	if err != nil {
		return err
	}
	if denied {
		return ErrLegacySourceRestricted
	}
	recordLegacyRead(db.Statement.Context, kbID)
	return nil
}

func (k *Knowledge) AfterFind(tx *gorm.DB) error {
	return CheckLegacySourceRead(tx, k.ID, k.KnowledgeBaseID)
}

func (c *Chunk) AfterFind(tx *gorm.DB) error {
	return CheckLegacySourceRead(tx, c.KnowledgeID, c.KnowledgeBaseID)
}

type legacyKBAdminMetadataKey struct{}

// Narrow server-side metadata lookup for datasource administration. This does
// not authorize Knowledge, Chunk, Wiki, file or model content and is never
// derived from an HTTP header. Existing tenant/key/role checks still apply.
func WithLegacyKBAdminMetadata(ctx context.Context, kb string) context.Context {
	return context.WithValue(ctx, legacyKBAdminMetadataKey{}, kb)
}

func (k *KnowledgeBase) AfterFind(tx *gorm.DB) (err error) {
	if err = enterNativeWikiKBHook(tx, k); err != nil {
		return err
	}
	defer finishNativeWikiKBHook(tx, k, &err)
	owner, err := PrivateKBOwner(tx, k.ID)
	if err != nil {
		return err
	}
	k.PrivateOwnerID = owner
	if err := CheckPrivateKBRead(tx, "", k.ID); err != nil {
		return err
	}
	if kb, ok := tx.Statement.Context.Value(legacyKBAdminMetadataKey{}).(string); ok && kb == k.ID {
		k.ContentUpdatedAt = nil // Metadata administration conveys no content authority.
		k.ContentUpdatedAtSource = ""
		k.LatestDocumentAddedAt = nil
		return nil
	}
	if err := CheckLegacySourceRead(tx, "", k.ID); err != nil {
		return err
	}
	if k.ContentUpdatedAt != nil {
		k.ContentUpdatedAtSource = "content_change"
	} else if k.LatestDocumentAddedAt != nil {
		k.ContentUpdatedAt = k.LatestDocumentAddedAt
		k.ContentUpdatedAtSource = "document_added"
	}
	return nil
}

func (p *WikiPageRevision) AfterFind(tx *gorm.DB) error {
	if scoped, _ := CheckWikiVerifiedRead(tx, "", p.KnowledgeBaseID, nil); scoped {
		return ErrLegacySourceRestricted
	}
	return CheckLegacySourceRead(tx, "", p.KnowledgeBaseID)
}

func (m *Message) AfterFind(tx *gorm.DB) error {
	if !LegacyReadGuardsEnabled(tx) {
		return nil
	}
	for _, ref := range m.KnowledgeReferences {
		if ref != nil {
			if err := CheckLegacySourceRead(tx, ref.KnowledgeID, ""); err != nil {
				return err
			}
		}
	}
	return nil
}
