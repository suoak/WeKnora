package repository

import (
	"context"
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/models/physicalcall"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type wikiBacklinkRetirementKey struct{}

type wikiBacklinkRetirements struct {
	mu     sync.Mutex
	proof  *wikiGenerationProof
	tenant uint64
	kb     string
	rows   map[string]string
}

// WithWikiBacklinkRetirements records deny-only, server-observed tombstones.
// It grants no page read or mutation authority.
func WithWikiBacklinkRetirements(ctx context.Context, kb string) context.Context {
	p, _ := ctx.Value(wikiGenerationProofKey{}).(*wikiGenerationProof)
	tenant, _ := types.TenantIDFromContext(ctx)
	return context.WithValue(ctx, wikiBacklinkRetirementKey{}, &wikiBacklinkRetirements{
		proof: p, tenant: tenant, kb: kb, rows: map[string]string{},
	})
}

func wikiRetirementMetadata(tx *gorm.DB, tenant uint64, kb, slug string) (string, bool, error) {
	var rows []struct {
		ID        string
		TenantID  uint64
		Version   int
		DeletedAt *time.Time
	}
	// Exact slug, bounded metadata only. Include tenant IDs to reject corrupt
	// cross-tenant rows rather than misclassifying them as absent.
	if err := tx.Raw(`SELECT id,tenant_id,version,deleted_at FROM wiki_pages
 WHERE knowledge_base_id=? AND slug=? ORDER BY id LIMIT 3`, kb, slug).Scan(&rows).Error; err != nil {
		return "", false, err
	}
	if len(rows) > 2 {
		return "", false, ErrWikiCheckpointConflict
	}
	for _, row := range rows {
		if row.TenantID != tenant {
			return "", false, types.ErrLegacySourceRestricted
		}
		if row.DeletedAt == nil {
			return "", false, nil // Active-but-hidden is never a retirement.
		}
	}
	return wikiDigest(rows), true, nil
}

// The original ordinary worker can run without MCP generation enabled. Its
// metadata-only queue cleanup still requires the real guarded tenant/KB owner;
// this branch never issues a generation proof or admits a source recovery plan.
func lockWikiRetirementMetadataOwner(ctx context.Context, tx *gorm.DB, scope *wikiBacklinkRetirements) error {
	m, _ := physicalcall.MetadataFromContext(ctx)
	physicalcall.ApplySourceRecovery(ctx, &m)
	if m.RecoveryPlanID != "" || WikiBoundedSourceRecoveryActive(ctx) ||
		!types.LegacyReadGuardsEnabled(tx) || !types.AssetLifecycleGuardsEnabled(tx) {
		return ErrWikiMCPUnverified
	}
	snapshots := map[string]string{}
	for _, table := range []string{"data_sources", "feishu_legacy_resources"} {
		column := "legacy_access_state"
		if table == "feishu_legacy_resources" {
			column = "state"
		}
		var authorities []struct{ ID, State string }
		if err := tx.Table(table).Select("id,"+column+" AS state").
			Where("tenant_id=? AND knowledge_base_id=?", scope.tenant, scope.kb).
			Clauses(clause.Locking{Strength: "UPDATE"}).Order("id").Limit(2049).Find(&authorities).Error; err != nil {
			return err
		}
		if len(authorities) > 2048 {
			return ErrWikiMCPUnverified
		}
		for _, row := range authorities {
			if row.State != "active" && (table != "data_sources" || row.State != "unmanaged") {
				return types.ErrLegacySourceRestricted
			}
		}
		snapshots[table] = wikiDigest(authorities)
	}
	var anchor struct{ ID string }
	if err := tx.Table("knowledge_bases").Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("tenant_id=? AND id=? AND deleted_at IS NULL", scope.tenant, scope.kb).Take(&anchor).Error; err != nil {
		return err
	}
	// Reject authority identities which changed before the KB lock instead of
	// expanding the discovered lock set after acquiring it.
	for _, table := range []string{"data_sources", "feishu_legacy_resources"} {
		column := "legacy_access_state"
		if table == "feishu_legacy_resources" {
			column = "state"
		}
		var current []struct{ ID, State string }
		if err := tx.Table(table).Select("id,"+column+" AS state").
			Where("tenant_id=? AND knowledge_base_id=?", scope.tenant, scope.kb).
			Order("id").Limit(2049).Find(&current).Error; err != nil {
			return err
		}
		if wikiDigest(current) != snapshots[table] {
			return ErrWikiMCPInputsChanged
		}
	}
	return nil
}

func wikiRetirementFence(ctx context.Context, tx *gorm.DB, scope *wikiBacklinkRetirements) error {
	p := scope.proof
	if tx.Name() != "postgres" || scope.tenant == 0 || scope.kb == "" {
		return ErrWikiMCPUnverified
	}
	if tenant, ok := types.TenantIDFromContext(ctx); !ok || tenant != scope.tenant ||
		(p != nil && (p.Tenant != tenant || p.KB != scope.kb)) {
		return types.ErrLegacySourceRestricted
	}
	if err := physicalcall.SourceRecoveryDispatchError(ctx); err != nil {
		return err
	}
	if p != nil {
		ids := make([]string, 0, len(p.Sources))
		for id := range p.Sources {
			ids = append(ids, id)
		}
		// Reuse the established connector -> KB -> document-epoch lock order.
		if err := lockWikiAssetAuthority(tx, p.Tenant, p.KB, ids); err != nil {
			return err
		}
	} else if err := lockWikiRetirementMetadataOwner(ctx, tx, scope); err != nil {
		return err
	}
	// Every page insertion/restore/delete updates this row through the formal
	// trigger. Keep it locked through queue settlement to serialize slug reuse.
	var epoch wikiMCPEpoch
	if err := tx.Table("wiki_mcp_kb_epochs").Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("knowledge_base_id=?", scope.kb).Take(&epoch).Error; err != nil {
		return err
	}
	if err := beforeWikiMCPMutation(tx, ctx); err != nil {
		return err
	}
	if p == nil {
		return nil // Metadata queue retirement, never a generation/read proof.
	}
	var fresh *wikiGenerationProof
	var err error
	if len(p.SelectedSources) > 0 {
		fresh, err = wikiDependenciesSelected(tx, p.KB, nil, p.SelectedSources, p)
	} else {
		fresh, err = wikiDependencies(tx, p.KB, p)
	}
	if err != nil {
		return err
	}
	if fresh.Tenant != p.Tenant || fresh.DependencySHA256 != p.DependencySHA256 ||
		wikiDigest(fresh.Epochs) != wikiDigest(p.Epochs) {
		return ErrWikiMCPInputsChanged
	}
	return nil
}

// ObserveWikiBacklinkRetirement classifies only physically absent/deleted rows.
// Active rows remain refused, regardless of why the guarded read hid them.
func ObserveWikiBacklinkRetirement(
	ctx context.Context,
	repo interfaces.WikiPageRepository,
	kb, slug string,
) (bool, error) {
	r, ok := repo.(*wikiPageRepository)
	scope, _ := ctx.Value(wikiBacklinkRetirementKey{}).(*wikiBacklinkRetirements)
	p, _ := ctx.Value(wikiGenerationProofKey{}).(*wikiGenerationProof)
	if !ok || scope == nil || scope.proof != p || scope.kb != kb || slug == "" {
		return false, ErrWikiMCPUnverified
	}
	retired := false
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := wikiRetirementFence(ctx, tx, scope); err != nil {
			return err
		}
		digest, absent, err := wikiRetirementMetadata(tx, scope.tenant, kb, slug)
		if err == nil && absent {
			scope.mu.Lock()
			defer scope.mu.Unlock()
			if _, known := scope.rows[slug]; !known && len(scope.rows) >= 2048 {
				return ErrWikiCheckpointConflict
			}
			scope.rows[slug], retired = digest, true
		}
		return err
	})
	return retired, err
}

func checkWikiBacklinkRetirements(ctx context.Context, tx *gorm.DB) error {
	scope, _ := ctx.Value(wikiBacklinkRetirementKey{}).(*wikiBacklinkRetirements)
	if scope == nil {
		return nil
	}
	scope.mu.Lock()
	rows := make(map[string]string, len(scope.rows))
	for slug, digest := range scope.rows {
		rows[slug] = digest
	}
	scope.mu.Unlock()
	if len(rows) == 0 {
		return nil
	}
	p, _ := ctx.Value(wikiGenerationProofKey{}).(*wikiGenerationProof)
	if p != scope.proof {
		return ErrWikiMCPUnverified
	}
	if err := wikiRetirementFence(ctx, tx, scope); err != nil {
		return err
	}
	for slug, digest := range rows {
		current, retired, err := wikiRetirementMetadata(tx, scope.tenant, scope.kb, slug)
		if err != nil {
			return err
		}
		if !retired || current != digest {
			return ErrWikiMCPInputsChanged
		}
	}
	return nil
}

// SettleWikiRetiredFinalize checks recorded tombstones in the queue transaction.
// The false result keeps the ordinary settlement path unchanged when none exist.
func SettleWikiRetiredFinalize(
	ctx context.Context,
	repo interfaces.WikiPageRepository,
	kb string,
	ids []int64,
) (bool, error) {
	scope, _ := ctx.Value(wikiBacklinkRetirementKey{}).(*wikiBacklinkRetirements)
	if scope == nil {
		return false, nil
	}
	scope.mu.Lock()
	needed := len(scope.rows) != 0
	scope.mu.Unlock()
	if !needed {
		return false, nil
	}
	r, ok := repo.(*wikiPageRepository)
	if !ok || scope.kb != kb {
		return true, ErrWikiMCPUnverified
	}
	return true, r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := checkWikiBacklinkRetirements(ctx, tx); err != nil {
			return err
		}
		query, _, err := scopedWikiClaimWrite(ctx, tx, ids)
		if err != nil {
			return err
		}
		result := query.Where("tenant_id=? AND scope='knowledge_base' AND scope_id=? AND task_type='wiki:finalize' "+
			"AND claimed_at IS NULL",
			scope.tenant, kb).Where("id IN ?", ids).Delete(&types.TaskPendingOp{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != int64(len(ids)) {
			return types.ErrWikiClaimChanged
		}
		return nil
	})
}
