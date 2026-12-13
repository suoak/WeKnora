package repository

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
)

// historicalPeople reads tenant-local, server-captured evidence, not a directory
// lookup across tenants. Historical relationships never enter the initiator map.
func (r *knowledgeRepository) historicalPeople(
	ctx context.Context, tenant uint64, rows []*types.Knowledge,
	supplements map[string]*types.KnowledgeHistoricalAttribution,
) (map[string]*types.KnowledgeSubmitter, error) {
	people := map[string]*types.KnowledgeSubmitter{}
	allowed := map[string]*types.Knowledge{}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		allowed[row.ID] = row
		ids = append(ids, row.ID)
	}
	var evidence []types.KnowledgeHistoricalPersonEvidence
	if err := r.db.WithContext(ctx).Where("tenant_id=? AND knowledge_id IN ?", tenant, ids).
		Find(&evidence).Error; err != nil {
		return nil, err
	}
	valid := map[string]*types.KnowledgeHistoricalPersonEvidence{}
	userIDs := []string{}
	for i := range evidence {
		e := &evidence[i]
		if row := allowed[e.KnowledgeID]; row != nil && e.ValidFor(supplements[row.ID], row.CreatedAt) {
			valid[row.ID] = e
			userIDs = append(userIDs, e.UserID)
		}
	}
	if len(userIDs) == 0 {
		return people, nil
	}
	// Honor deletion without exposing another workspace's current profile/name.
	var users []types.User
	if err := r.db.WithContext(ctx).Select("id").Where("id IN ?", userIDs).Find(&users).Error; err != nil {
		return nil, err
	}
	existing := map[string]bool{}
	for _, user := range users {
		existing[user.ID] = true
	}
	for id, e := range valid {
		if existing[e.UserID] {
			people[id] = &types.KnowledgeSubmitter{Kind: e.IdentityKind, UserID: e.UserID, Name: e.NameSnapshot}
		}
	}
	return people, nil
}
