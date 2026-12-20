package repository

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type wikiDeleteSourceCapture struct {
	tenant   uint64
	kb       string
	versions map[string]string
	hashes   map[string]string
	epochs   map[string][4]string
}

// Data only. No phase context, handle, owner, selected set or receipt survives.
type wikiDeleteAdmission struct {
	authority types.WikiReadAuthoritySnapshot
	nodes     map[string]wikiDeleteSourceCapture
}

func wikiOrdinarySQLiteDelete(ctx context.Context, db *gorm.DB) bool {
	if ctx == nil || db == nil || db.Config == nil || db.Dialector == nil || db.Statement == nil || db.Name() != "sqlite" ||
		!types.AssetLifecycleGuardsEnabled(db) || types.WorkspaceWebReadTenant(ctx) == 0 || ctx.Value(wikiSQLiteSnapshotKey{}) != nil {
		return false
	}
	_, generation := WikiMCPGenerationTenant(ctx)
	return !generation && types.CheckWikiOrdinaryReadContext(ctx) == nil
}

func wikiDeletePageQuery(tx *gorm.DB, expected *types.WikiPage) *gorm.DB {
	return tx.Model(&types.WikiPage{}).Clauses(clause.Locking{Strength: "UPDATE"}).Where(
		"id=? AND tenant_id=? AND knowledge_base_id=? AND slug=?", expected.ID, expected.TenantID, expected.KnowledgeBaseID, expected.Slug)
}

func readWikiPageForDelete(tx *gorm.DB, expected, current *types.WikiPage) (*wikiDeleteAdmission, error) {
	// Preserve original successful/unaffected/non-Web/backend paths exactly.
	err := wikiDeletePageQuery(tx, expected).Take(current).Error
	if !errors.Is(err, gorm.ErrRecordNotFound) || !wikiOrdinarySQLiteDelete(tx.Statement.Context, tx) {
		return nil, err
	}
	authority, err := types.CaptureWikiReadAuthority(tx.Statement.Context, access.WikiReadIdentity)
	if err != nil {
		return nil, err
	}
	state := &wikiDeleteAdmission{authority: authority, nodes: map[string]wikiDeleteSourceCapture{}}
	err = WithWikiInteractiveSnapshot(WithWikiInteractiveRead(tx.Statement.Context), NewWikiPageRepository(tx),
		func(scoped context.Context, _ interfaces.WikiPageRepository, owned *gorm.DB) error {
			owned = owned.WithContext(types.WithWikiMetadataWriteRead(scoped))
			ordinary := func(work *gorm.DB, page *types.WikiPage) error {
				if !authority.Matches(work.Statement.Context) || !wikiSamePool(tx.Statement.ConnPool, work.Statement.ConnPool) {
					return ErrWikiMCPInputsChanged
				}
				if err := verifyWikiMetadataSelectionSource(work, page); err != nil {
					return err
				}
				return state.capture(work, page)
			}
			prepared, err := types.PrepareWikiAssetMetadataRead(wikiDeletePageQuery(owned, expected), "wiki_pages", ordinary, ordinary)
			if err != nil {
				return err
			}
			if err := prepared.Take(current).Error; err != nil {
				return err
			}
			if len(state.nodes) == 0 {
				return types.ErrAssetNotVisible
			}
			return types.CheckWikiAssetMetadataAttestation(prepared, current)
		})
	if err != nil {
		return nil, err
	}
	return state, nil
}

func (s *wikiDeleteAdmission) capture(db *gorm.DB, page *types.WikiPage) error {
	_, versions, err := readWikiMetadataSeal(db, db, page)
	if err != nil {
		return err
	}
	// The ordinary manual-parent protocol has no producer document closure.
	// It has already passed its complete native manual/private proof above.
	if versions[wikiManualProofKey] != "" {
		return nil
	}
	if len(versions) == 0 || len(versions) > 2048 {
		return types.ErrAssetNotVisible
	}
	if err := types.ReserveWikiMetadataSourceBytes(db, int64(len(versions))*1024); err != nil {
		return err
	}
	epochs, err := wikiAssetMetadataEpochs(db, page, versions)
	if err != nil {
		return err
	}
	affected, err := types.WikiAssetMetadataAffected(db, page)
	if err != nil {
		return err
	}
	if affected {
		if err := types.CheckWikiMetadataStagedSourceEpochs(db, page, versions, epochs); err != nil {
			return err
		}
	}
	selected := make(map[string]bool, len(versions))
	for id := range versions {
		selected[id] = true
	}
	work := db
	if types.LocalSourceContentRead(db.Statement.Context) {
		work = db.WithContext(context.WithValue(db.Statement.Context, wikiLocalPublishedReadKey{}, true))
	}
	if err := reserveWikiMetadataSourceInputs(work, page.TenantID, page.KnowledgeBaseID, selected); err != nil {
		return err
	}
	proof, err := wikiDependenciesSelected(work, page.KnowledgeBaseID, nil, selected)
	if err != nil {
		return err
	}
	node := wikiDeleteSourceCapture{tenant: page.TenantID, kb: page.KnowledgeBaseID, versions: versions, hashes: proof.Sources, epochs: epochs}
	key := page.KnowledgeBaseID + ":" + page.ID
	if previous, ok := s.nodes[key]; ok && wikiDeleteCaptureDigest(previous) != wikiDeleteCaptureDigest(node) {
		return ErrWikiMCPInputsChanged
	}
	if _, ok := s.nodes[key]; !ok && len(s.nodes) >= 64 {
		return &types.WikiMetadataReadBudgetError{}
	}
	s.nodes[key] = node
	return nil
}

func wikiDeleteCaptureDigest(node wikiDeleteSourceCapture) string {
	return wikiDigest([]any{node.tenant, node.kb, node.versions, node.hashes, node.epochs})
}

// The completed page proof is gone. Only ORIGINAL authority and source data
// are used after removal; no final check requires the intentionally deleted row.
func (s *wikiDeleteAdmission) finish(tx *gorm.DB) error {
	if s == nil {
		return nil
	}
	if err := tx.Statement.Context.Err(); err != nil {
		return err
	}
	if !s.authority.Matches(tx.Statement.Context) {
		return ErrWikiMCPInputsChanged
	}
	ctx, cancel := context.WithTimeout(tx.Statement.Context, 2*time.Second)
	defer cancel()
	work := tx.WithContext(ctx).Session(&gorm.Session{NewDB: true})
	if err := types.CheckLegacyReadScope(work); err != nil {
		return err
	}
	var rawBytes int64
	for _, node := range s.nodes {
		page := &types.WikiPage{TenantID: node.tenant, KnowledgeBaseID: node.kb}
		actual, err := wikiAssetMetadataEpochs(work, page, node.versions)
		if err != nil {
			return err
		}
		if wikiDigest(actual) != wikiDigest(node.epochs) {
			return ErrWikiMCPInputsChanged
		}
		if err := types.CheckPrivateKBRead(work, "", node.kb); err != nil {
			return err
		}
		selected := make(map[string]bool, len(node.versions))
		for id := range node.versions {
			if err := types.CheckLegacySourceRead(work, id, node.kb); err != nil {
				return err
			}
			if err := types.CheckAssetDocumentRead(work, id, node.kb); err != nil {
				return err
			}
			selected[id] = true
		}
		if err := wikiDeleteReserveFinalSourceBytes(work, page, selected, &rawBytes); err != nil {
			return err
		}
		source := work
		if types.LocalSourceContentRead(ctx) {
			source = work.WithContext(context.WithValue(ctx, wikiLocalPublishedReadKey{}, true))
		}
		proof, err := wikiDependenciesSelected(source, node.kb, nil, selected)
		if err != nil {
			return err
		}
		if wikiDigest(proof.Sources) != wikiDigest(node.hashes) {
			return ErrWikiMCPInputsChanged
		}
	}
	if !s.authority.Matches(work.Statement.Context) {
		return ErrWikiMCPInputsChanged
	}
	return ctx.Err()
}

// Same fixed fields as reserveWikiMetadataSourceInputs, with a local final
// allocation cap: the expired pre-mutation snapshot is never resurrected.
func wikiDeleteReserveFinalSourceBytes(db *gorm.DB, page *types.WikiPage, selected map[string]bool, used *int64) error {
	parts := func(columns string) string {
		terms := []string{}
		for _, column := range strings.Split(columns, ",") {
			terms = append(terms, `COALESCE(length(CAST("`+column+`" AS BLOB)),0)`)
		}
		return strings.Join(terms, "+")
	}
	ids := wikiSelectionIDs(selected)
	for _, query := range []struct {
		sql  string
		args []any
	}{
		{`SELECT COALESCE(sum(` + parts(wikiIdentityColumns+",id,parse_status,enable_status,channel,metadata,file_hash") + `),0) FROM knowledges WHERE id IN ? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL`, []any{ids, page.TenantID, page.KnowledgeBaseID}},
		{`SELECT COALESCE(sum(` + parts(wikiInputColumns) + `),0) FROM chunks WHERE knowledge_id IN ? AND tenant_id=? AND knowledge_base_id=? AND chunk_type IN ('','text','parent_text','image_ocr','image_caption')`, []any{ids, page.TenantID, page.KnowledgeBaseID}},
		{`SELECT COALESCE(sum(` + parts("id,tenant_id,knowledge_base_id,type,status,legacy_access_state,config") + `),0) FROM data_sources WHERE tenant_id=? AND knowledge_base_id=? AND type IN ('gitlab','confluence') AND id IN (SELECT CASE WHEN json_valid(metadata) THEN json_extract(metadata,'$.datasource_id') ELSE NULL END FROM knowledges WHERE id IN ? AND tenant_id=? AND knowledge_base_id=? AND channel IN ('gitlab','confluence'))`, []any{page.TenantID, page.KnowledgeBaseID, ids, page.TenantID, page.KnowledgeBaseID}},
	} {
		var size int64
		if err := db.Raw(query.sql, query.args...).Scan(&size).Error; err != nil {
			return err
		}
		if size < 0 || size > (16<<20)-*used {
			return &types.WikiMetadataReadBudgetError{}
		}
		*used += size
	}
	return db.Statement.Context.Err()
}
