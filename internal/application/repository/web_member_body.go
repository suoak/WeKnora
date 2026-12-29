package repository

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository/webbody"
)

// CheckWebMemberPendingWikiBody proves readiness without changing parse/Wiki
// state. It cannot admit a shared/public target or a non-native index backend.
func (r *EnterpriseAccessRepository) CheckWebMemberPendingWikiBody(ctx context.Context,
	target *access.WebTextTarget, id string,
) error {
	_, err := r.WebMemberPendingWikiBodyFence(ctx, target, id)
	return err
}

// WebMemberPendingWikiBodyFence binds output validation to the same source
// metadata/configuration that passed live source authorization. It never caches
// rights across requests and returns only an opaque digest, never credentials.
func (r *EnterpriseAccessRepository) WebMemberPendingWikiBodyFence(ctx context.Context,
	target *access.WebTextTarget, id string,
) (string, error) {
	if r == nil || r.db == nil || r.db.Name() != "postgres" || target == nil {
		return "", access.ErrForbidden
	}
	read, err := target.Context(access.WithoutPortalSnapshotReads(ctx))
	if err != nil || !access.WebMemberTextRead(read) {
		return "", access.ErrForbidden
	}
	if err := target.CheckDocumentID(read, id); err != nil {
		return "", err
	}
	d := target.Descriptor()
	load := func() (*webPendingBodySource, error) {
		var row webPendingBodySource
		err := r.db.WithContext(read).Raw(`SELECT k.id,k.channel,k.metadata,k.file_hash FROM knowledges k
 WHERE k.id=? AND k.tenant_id=? AND k.knowledge_base_id=? AND (`+
			webbody.PendingWikiPredicate("k")+` OR `+webbody.PendingGitLabWikiPredicate("k")+`)`,
			id, d.TenantID, d.ID).Scan(&row).Error
		if err != nil || row.Channel == "" {
			return nil, access.ErrForbidden
		}
		return &row, nil
	}
	row, err := load()
	if err != nil {
		return "", err
	}
	if row.Channel != "gitlab" {
		return wikiDigest([]any{row.Channel, row.Metadata, row.FileHash}), nil
	}
	return r.webGitLabPendingBodyFence(read, target, row, load)
}
