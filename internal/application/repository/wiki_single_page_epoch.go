package repository

import (
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Page plans cross process time zones. Preserve the complete canonical metadata
// fence, but encode instants in UTC. This does not change enterprise versions,
// source content proofs, permissions or historical page seals.
func singlePageRefreshEpoch(db *gorm.DB, tenant uint64, kb, source string) (string, error) {
	if err := checkDocumentEpochCoverage(db); err != nil {
		return "", err
	}
	var row struct {
		TenantID  uint64
		KBID      string
		UpdatedAt time.Time
	}
	if err := db.Table("knowledges").Select("tenant_id,knowledge_base_id AS kb_id,updated_at").
		Where("id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL", source, tenant, kb).
		Take(&row).Error; err != nil {
		return "", err
	}
	var epoch struct {
		Generation  int64
		Incarnation string
	}
	if err := db.Table("document_access_epochs").Select("generation,incarnation").
		Where("knowledge_id=?", source).Take(&epoch).Error; err != nil {
		return "", err
	}
	if row.UpdatedAt.IsZero() || epoch.Generation <= 0 || len(epoch.Incarnation) != 32 {
		return "", ErrWikiMCPUnverified
	}
	var chunks []map[string]interface{}
	if err := db.Table("chunks").Select("id,content_revision,updated_at,is_enabled,deleted_at").
		Where("knowledge_id=?", source).Order("id").Limit(wikiEpochVersionBatchChunks + 1).
		Find(&chunks).Error; err != nil {
		return "", err
	}
	if len(chunks) > wikiEpochVersionBatchChunks {
		return "", errDocumentVersionBatchTooLarge
	}
	row.UpdatedAt = row.UpdatedAt.UTC()
	for _, chunk := range chunks {
		for _, field := range []string{"updated_at", "deleted_at"} {
			if instant, ok := chunk[field].(time.Time); ok {
				chunk[field] = instant.UTC()
			}
		}
	}
	return wikiDigest(struct {
		Target   types.EnterprisePolicyTarget
		Row      interface{}
		Children interface{}
		Epoch    interface{}
	}{types.EnterprisePolicyTarget{Kind: "knowledge", ID: source}, row, chunks, epoch}), nil
}

func singlePageRefreshEpochMatches(db *gorm.DB, proof *wikiGenerationProof, source, expected string) error {
	current, err := singlePageRefreshEpoch(db, proof.Tenant, proof.KB, source)
	if err != nil {
		return err
	}
	// Earlier plans used the process-local representation. Keep its exact
	// current match as well as the same complete metadata expressed in UTC.
	if current == expected {
		return nil
	}
	legacy, tenant, err := newWikiEpochVersions(db, proof.KB, proof.Tenant, []string{source}).get(source)
	if err != nil {
		return err
	}
	if tenant != proof.Tenant || legacy != expected {
		return ErrWikiMCPInputsChanged
	}
	return nil
}
