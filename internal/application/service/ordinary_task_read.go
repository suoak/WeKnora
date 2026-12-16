package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
	"gorm.io/gorm"
)

type ordinaryTaskSource struct {
	ID, KnowledgeBaseID, Channel, Type, Source, FilePath string
	ParseStatus                                          string
	TenantID                                             uint64
	LatestAttempt                                        int
	ContentHash                                          string
	ContentIsString                                      bool
	ManualVersion                                        int
	Metadata                                             types.JSON
}

const ordinaryManualSpanRevision = "ordinary_manual_revision"

type ordinaryManualRevision struct {
	Version     int    `json:"version"`
	ContentHash string `json:"content_sha256"`
}

type ordinaryManualRevisionKey struct{}

type ordinaryManualRevisionBinding struct {
	TenantID                     uint64
	KnowledgeID, KnowledgeBaseID string
	Revision                     ordinaryManualRevision
}

func manualTaskVersion(metadata types.JSON) (int, error) {
	var saved struct {
		Version int `json:"version"`
	}
	if len(metadata) > 0 {
		if err := json.Unmarshal(metadata, &saved); err != nil {
			return 0, types.ErrLegacySourceRestricted
		}
	}
	// Match Knowledge.ManualMetadata, including historical missing/zero versions.
	return max(saved.Version, 1), nil
}

// ordinaryManualTask reports whether the server-loaded canonical row is an
// ordinary platform manual document eligible for the ordinary task scope.
func ordinaryManualTask(knowledge *types.Knowledge) bool {
	if knowledge == nil || knowledge.Type != types.KnowledgeTypeManual ||
		knowledge.Source != types.KnowledgeTypeManual || knowledge.FilePath != "" {
		return false
	}
	return ordinaryTaskSourceEligible(ordinaryTaskSource{
		ID: knowledge.ID, KnowledgeBaseID: knowledge.KnowledgeBaseID,
		TenantID: knowledge.TenantID, Channel: knowledge.Channel,
		Type: knowledge.Type, Source: knowledge.Source, FilePath: knowledge.FilePath,
		Metadata: knowledge.Metadata,
	})
}

// ordinaryManualRefreshProof binds a newly produced explicit refresh to the
// canonical manual revision without adding the document body to the payload.
func ordinaryManualRefreshProof(knowledge *types.Knowledge) (int, string, bool) {
	if !ordinaryManualTask(knowledge) {
		return 0, "", false
	}
	meta, err := knowledge.ManualMetadata()
	if err != nil || meta == nil || meta.Version <= 0 {
		return 0, "", false
	}
	return meta.Version, fmt.Sprintf("%x", sha256.Sum256([]byte(meta.Content))), true
}

func ordinaryTaskSourceEligible(row ordinaryTaskSource) bool {
	if row.Channel != types.ChannelWeb && row.Channel != types.ChannelAPI {
		return false
	}
	if !(row.Type == "file" && row.Source == "" && row.FilePath != "" ||
		row.Type == types.KnowledgeTypeManual && row.Source == types.KnowledgeTypeManual && row.FilePath == "") {
		return false
	}
	metadata, err := row.Metadata.Map()
	if err != nil {
		return false
	}
	for key := range metadata {
		if key == "datasource_id" || key == "data_source_id" || key == "external_id" ||
			key == "source_resource_id" || strings.HasPrefix(key, "feishu") || strings.HasPrefix(key, "lark") {
			return false
		}
	}
	return true
}

// This runs only inside the existing trusted task middleware, after canonical
// tenant/parent resolution. Ordinary uploads do not inherit a sibling's Feishu
// hold, while connector, private and exact-publication protocols stay separate.
func (s *FeishuPersonalService) ordinaryTaskReadContext(
	ctx context.Context, binding privateTaskBinding,
) (context.Context, error) {
	if binding.KnowledgeID == "" || !types.LegacyReadGuardsEnabled(s.db) {
		return ctx, nil
	}
	load := func(db *gorm.DB) (ordinaryTaskSource, error) {
		var row ordinaryTaskSource
		projection := "metadata"
		if db.Dialector.Name() == "postgres" {
			// Inspect source keys and a digest, never project the manual body before admission.
			projection = "(metadata::jsonb - 'content') AS metadata, " +
				"encode(sha256(convert_to(COALESCE(metadata::jsonb->>'content',''),'UTF8')),'hex') AS content_hash, " +
				"COALESCE(jsonb_typeof(metadata::jsonb->'content') = 'string', false) AS content_is_string"
		}
		err := db.Table("knowledges").Select(
			`id,tenant_id,knowledge_base_id,channel,type,source,file_path,parse_status,`+projection+`,
COALESCE((SELECT MAX(attempt) FROM knowledge_processing_spans s
WHERE s.knowledge_id=knowledges.id),0) AS latest_attempt`,
		).Where("id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL",
			binding.KnowledgeID, binding.TenantID, binding.KnowledgeBaseID).Scan(&row).Error
		if err == nil && db.Dialector.Name() != "postgres" {
			m, e := row.Metadata.Map()
			if e != nil {
				return row, e
			}
			content, ok := m["content"].(string)
			row.ContentIsString = ok
			row.ContentHash = fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
			delete(m, "content")
			encoded, e := json.Marshal(m)
			row.Metadata, err = types.JSON(encoded), e
		}
		if err == nil && row.Type == types.KnowledgeTypeManual {
			row.ManualVersion, err = manualTaskVersion(row.Metadata)
			if !row.ContentIsString {
				return row, types.ErrLegacySourceRestricted
			}
		}
		return row, err
	}
	initial, err := load(s.db.WithContext(ctx))
	if err != nil || !ordinaryTaskSourceEligible(initial) {
		return ctx, err
	}
	// FileHash also incorporates derived image annotations and may legitimately
	// change while sibling image tasks run. The immutable original locator and
	// current parse epoch distinguish replacement/reparse from that progress.
	// A first-create task can open attempt one after its initial metadata read.
	expectedAttempt := max(initial.LatestAttempt, 1)
	if binding.ManualTask {
		expectedAttempt = initial.LatestAttempt + 1
		if initial.Type != types.KnowledgeTypeManual || initial.ContentHash != binding.ManualContentHash {
			return ctx, errors.Join(asynq.SkipRetry, types.ErrLegacySourceRestricted)
		}
		if binding.ManualVersion > 0 && initial.ManualVersion != binding.ManualVersion {
			return ctx, errors.Join(asynq.SkipRetry, types.ErrLegacySourceRestricted)
		}
		// Identical text cannot prove that a legacy payload owns a later edit.
		if binding.ManualVersion <= 0 && initial.ManualVersion != 1 {
			return ctx, errors.Join(asynq.SkipRetry, types.ErrLegacySourceRestricted)
		}
		ctx = context.WithValue(ctx, ordinaryManualRevisionKey{}, ordinaryManualRevisionBinding{
			TenantID: binding.TenantID, KnowledgeID: binding.KnowledgeID,
			KnowledgeBaseID: binding.KnowledgeBaseID,
			Revision:        ordinaryManualRevision{Version: initial.ManualVersion, ContentHash: initial.ContentHash},
		})
	} else if initial.Type == types.KnowledgeTypeManual {
		if binding.ManualRefresh {
			// A newly produced explicit refresh proves its canonical revision
			// directly, so completed legacy manuals with unstamped or absent
			// roots remain refreshable. The exact epoch keeps a later parser
			// attempt from inheriting this scope.
			if initial.ParseStatus != types.ParseStatusCompleted ||
				binding.ManualVersion <= 0 || binding.ManualVersion != initial.ManualVersion ||
				binding.ManualContentSHA256 == "" || binding.ManualContentSHA256 != initial.ContentHash ||
				binding.Attempt != initial.LatestAttempt {
				return ctx, errors.Join(asynq.SkipRetry, types.ErrLegacySourceRestricted)
			}
			if binding.Attempt == 0 {
				var roots int64
				if err := s.db.WithContext(ctx).Table("knowledge_processing_spans").
					Where("knowledge_id=? AND kind=?", binding.KnowledgeID, types.SpanKindRoot).
					Count(&roots).Error; err != nil {
					return ctx, err
				}
				if roots > 0 {
					return ctx, errors.Join(asynq.SkipRetry, types.ErrLegacySourceRestricted)
				}
			}
			expectedAttempt = initial.LatestAttempt
		} else {
			// An edit can persist before its new parser opens an attempt. Bind a
			// descendant to its original root revision rather than today's document.
			if binding.Attempt <= 0 {
				return ctx, errors.Join(asynq.SkipRetry, types.ErrLegacySourceRestricted)
			}
			var roots []struct{ Metadata types.JSON }
			if err := s.db.WithContext(ctx).Table("knowledge_processing_spans").Select("metadata").
				Where("knowledge_id=? AND attempt=? AND kind=?", binding.KnowledgeID, binding.Attempt, types.SpanKindRoot).
				Limit(2).Find(&roots).Error; err != nil {
				return ctx, err
			}
			var metadata map[string]json.RawMessage
			var revision ordinaryManualRevision
			if len(roots) != 1 || json.Unmarshal(roots[0].Metadata, &metadata) != nil ||
				json.Unmarshal(metadata[ordinaryManualSpanRevision], &revision) != nil ||
				revision.Version != initial.ManualVersion || revision.ContentHash != initial.ContentHash {
				return ctx, errors.Join(asynq.SkipRetry, types.ErrLegacySourceRestricted)
			}
		}
	}
	if binding.Attempt > 0 && binding.Attempt != expectedAttempt {
		return ctx, errors.Join(asynq.SkipRetry, types.ErrLegacySourceRestricted)
	}
	manualRefresh := binding.ManualRefresh && initial.Type == types.KnowledgeTypeManual
	check := func(db *gorm.DB) error {
		row, err := load(db)
		if err != nil {
			return err
		}
		if !ordinaryTaskSourceEligible(row) || row.FilePath != initial.FilePath ||
			row.Type != initial.Type || row.Source != initial.Source || row.Channel != initial.Channel ||
			(initial.Type == types.KnowledgeTypeManual && (row.ManualVersion != initial.ManualVersion || row.ContentHash != initial.ContentHash)) ||
			(manualRefresh && row.ParseStatus != types.ParseStatusCompleted) ||
			row.LatestAttempt < initial.LatestAttempt || row.LatestAttempt > expectedAttempt {
			return types.ErrLegacySourceRestricted
		}
		var allowed bool
		err = db.Raw(`SELECT EXISTS(SELECT 1 FROM knowledge_bases k JOIN tenants t ON t.id=k.tenant_id
WHERE k.id=? AND k.tenant_id=? AND k.deleted_at IS NULL AND t.status='active' AND t.deleted_at IS NULL)
AND NOT EXISTS(SELECT 1 FROM feishu_private_kbs WHERE kb_id=?)
AND NOT EXISTS(SELECT 1 FROM feishu_legacy_resources WHERE knowledge_id=?)
AND NOT EXISTS(SELECT 1 FROM feishu_personal_resources WHERE logical_knowledge_id=?)
AND NOT EXISTS(SELECT 1 FROM task_pending_ops WHERE scope=? AND scope_id=?)`,
			binding.KnowledgeBaseID, binding.TenantID, binding.KnowledgeBaseID,
			binding.KnowledgeID, binding.KnowledgeID, types.PersonalExactReceiptScope, binding.KnowledgeID).
			Scan(&allowed).Error
		if err != nil {
			return err
		}
		if !allowed {
			return types.ErrLegacySourceRestricted
		}
		return nil
	}
	if err := check(s.db.WithContext(ctx)); err != nil {
		return ctx, err
	}
	return types.WithOrdinaryTaskDocumentRead(ctx, binding.TenantID, binding.KnowledgeID,
		binding.KnowledgeBaseID, check)
}
