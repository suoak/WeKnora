package repository

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Test-only facade over the actual private selected-capture implementation.
// The proof must come from a real production producer context; this creates no
// seal, synthetic digest, metadata receipt or public authority capability.
func VerifySelectedWikiCaptureForTest(original, producer context.Context, db *gorm.DB,
	page *types.WikiPage, allowed map[string]bool, after func(*gorm.DB) error,
) error {
	proof, _ := producer.Value(wikiGenerationProofKey{}).(*wikiGenerationProof)
	if proof == nil {
		return ErrWikiMCPUnverified
	}
	original = types.WithLegacyKBAdminMetadata(original, proof.KB)
	return db.WithContext(original).Transaction(func(tx *gorm.DB) error {
		var anchor struct{ ID string }
		if err := tx.Table("knowledge_bases").Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id=? AND tenant_id=? AND deleted_at IS NULL", proof.KB, proof.Tenant).Take(&anchor).Error; err != nil {
			return err
		}
		capture, err := newWikiSelectedCapture(tx, proof)
		if err != nil {
			return err
		}
		if err := capture.verify(page, allowed); err != nil {
			return err
		}
		if after != nil {
			if err := after(tx); err != nil {
				return err
			}
		}
		return capture.finish()
	})
}

// Runs the same private navigation admission before the final selected capture
// check. Caller proof must still come from a real production generation entry.
func VerifySelectedWikiNavigationForTest(original, producer context.Context, db *gorm.DB,
	page *types.WikiPage, sources []string, after func(*gorm.DB) error,
) error {
	proof, _ := producer.Value(wikiGenerationProofKey{}).(*wikiGenerationProof)
	if proof == nil {
		return ErrWikiMCPUnverified
	}
	original = types.WithLegacyKBAdminMetadata(original, proof.KB)
	return db.WithContext(original).Transaction(func(tx *gorm.DB) error {
		var anchor struct{ ID string }
		if err := tx.Table("knowledge_bases").Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id=? AND tenant_id=? AND deleted_at IS NULL", proof.KB, proof.Tenant).Take(&anchor).Error; err != nil {
			return err
		}
		capture, err := newWikiSelectedCapture(tx, proof)
		if err != nil {
			return err
		}
		if _, err := assetWikiRepairNavigationSelected(tx, page, sources, capture); err != nil {
			return err
		}
		if after != nil {
			if err := after(tx); err != nil {
				return err
			}
		}
		return capture.finish()
	})
}
