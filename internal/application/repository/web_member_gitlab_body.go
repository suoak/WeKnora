package repository

import (
	"context"
	"encoding/hex"
	"encoding/json"

	"github.com/Tencent/WeKnora/internal/application/access"
	gitlab "github.com/Tencent/WeKnora/internal/infrastructure/gitlabauth"
	"github.com/Tencent/WeKnora/internal/types"
)

type webPendingBodySource struct {
	ID       string
	Channel  string
	Metadata types.JSON
	FileHash string
}

func (r *EnterpriseAccessRepository) webGitLabPendingBodyFence(ctx context.Context,
	target *access.WebTextTarget, row *webPendingBodySource,
	reload func() (*webPendingBodySource, error),
) (string, error) {
	loadSource := func(doc *webPendingBodySource) (*types.DataSourceConfig, gitlab.ReadTarget, string, error) {
		return r.loadWebGitLabBodySource(ctx, target, doc)
	}
	config, binding, before, err := loadSource(row)
	if err != nil {
		return "", err
	}
	if cached, present := ctx.Value(webBodyBatchAuthorizationKey{}).(*webBodyBatchAuthorization); present {
		if cached == nil || cached.store != r || cached.target != target || cached.entries[row.ID] != before {
			return "", access.ErrForbidden
		}
	} else if err := gitlab.VerifyReadAccess(ctx, config, []gitlab.ReadTarget{binding}); err != nil {
		return "", access.ErrForbidden
	}
	fresh, err := reload()
	if err != nil || fresh.Channel != "gitlab" {
		return "", access.ErrForbidden
	}
	_, _, after, err := loadSource(fresh)
	if err != nil || before != after {
		return "", access.ErrForbidden
	}
	if err := target.Revalidate(access.WithoutPortalSnapshotReads(ctx)); err != nil {
		return "", err
	}
	return after, nil
}

func (r *EnterpriseAccessRepository) loadWebGitLabBodySource(ctx context.Context,
	target *access.WebTextTarget, doc *webPendingBodySource,
) (*types.DataSourceConfig, gitlab.ReadTarget, string, error) {
	d := target.Descriptor()
	var metadata map[string]string
	if json.Unmarshal(doc.Metadata, &metadata) != nil || metadata["datasource_id"] == "" {
		return nil, gitlab.ReadTarget{}, "", access.ErrForbidden
	}
	digest, err := hex.DecodeString(metadata["gitlab_content_sha256"])
	if err != nil || len(digest) != 32 {
		return nil, gitlab.ReadTarget{}, "", access.ErrForbidden
	}
	var source struct {
		ID                string
		Config            types.JSON
		Status            string
		LegacyAccessState string
	}
	err = r.db.WithContext(ctx).Table("data_sources").
		Select("id,config,status,legacy_access_state").
		Where("id=? AND tenant_id=? AND knowledge_base_id=? AND type='gitlab' AND status IN ('active','error') "+
			"AND legacy_access_state IN ('active','unmanaged') AND deleted_at IS NULL",
			metadata["datasource_id"], d.TenantID, d.ID).Take(&source).Error
	if err != nil {
		return nil, gitlab.ReadTarget{}, "", access.ErrForbidden
	}
	var receiptRow struct{ Payload types.JSON }
	err = r.db.WithContext(ctx).Table("task_pending_ops").Select("payload").
		Where("tenant_id=? AND scope='ordinary_sink' AND scope_id=? AND dedup_key=? "+
			"AND task_type='source_accept' AND op IN ('accepted','completed')",
			d.TenantID, source.ID, ordinaryDeleteKey(&types.DataSource{
				TenantID: d.TenantID, KnowledgeBaseID: d.ID, ID: source.ID,
			}, metadata["sink_external_id"])).Take(&receiptRow).Error
	var receipt types.OrdinarySinkReceipt
	if err != nil || json.Unmarshal(receiptRow.Payload, &receipt) != nil ||
		receipt != (types.OrdinarySinkReceipt{
			TenantID: d.TenantID, KnowledgeBaseID: d.ID,
			DataSourceID: source.ID, ExternalID: metadata["sink_external_id"],
			KnowledgeID: doc.ID, PreviousID: metadata["sink_previous_id"],
		}) {
		return nil, gitlab.ReadTarget{}, "", access.ErrForbidden
	}
	ds := types.DataSource{Config: source.Config}
	config, err := ds.ParseConfig()
	if err != nil || config == nil {
		return nil, gitlab.ReadTarget{}, "", access.ErrForbidden
	}
	binding := gitlab.ReadTarget{
		ProjectID: metadata["gitlab_project_id"], Ref: metadata["gitlab_ref"],
		Path: metadata["gitlab_path"], FileHash: doc.FileHash, ContentSHA256: metadata["gitlab_content_sha256"],
	}
	return config, binding, wikiDigest([]any{doc.Metadata, doc.FileHash, source}), nil
}
