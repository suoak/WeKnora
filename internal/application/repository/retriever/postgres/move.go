// Package postgres implements retrieval against its configured vector backend.
package postgres

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

func (g *pgRepository) MoveKnowledgeIndices(
	ctx context.Context,
	sourceKB, targetKB, knowledgeID string,
	_ []string,
	_ int,
	_ string,
) error {
	if resources, strict := types.AssetTaskResources(ctx); strict {
		proof, ok := resources[knowledgeID]
		if !ok || proof.KBID != sourceKB || proof.TargetKBID != targetKB {
			return types.ErrAssetTaskSuperseded
		}
	}
	return types.WithAssetTaskRows(ctx, g.db, "embeddings", "knowledge_id", []string{knowledgeID},
		func(tx *gorm.DB, ids []string) error {
			return tx.Model(&pgVector{}).Where(types.AssetTaskRowPredicate(tx, "embeddings", ids)).
				Where("knowledge_base_id=? AND knowledge_id=?", sourceKB, knowledgeID).
				Updates(map[string]any{"knowledge_base_id": targetKB, "tag_id": ""}).Error
		})
}
