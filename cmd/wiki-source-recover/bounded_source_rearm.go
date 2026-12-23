package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

func previewBoundedSourceRearm(tx *gorm.DB, tenant uint64, kb, source string,
	attempt, budget int, manifest, taskID string,
) (*sourcePreview, error) {
	id := strings.TrimPrefix(taskID, "wiki-source-recovery-")
	if len(id) < 64 {
		return nil, errors.New("exact source archive task ID required")
	}
	id = id[:64]
	if raw, err := hex.DecodeString(id); err != nil || len(raw) != 32 {
		return nil, errors.New("invalid archived source plan ID")
	}
	var row types.TaskPendingOp
	query := tx.Where("tenant_id=? AND scope='wiki_source_recovery_plan' AND scope_id=? AND "+
		"task_type='wiki:source_recovery' AND dedup_key=? AND op='planned'", tenant, kb, id)
	if err := query.Take(&row).Error; err != nil {
		return nil, err
	}
	var plan repository.WikiSourceRecoveryPlan
	if json.Unmarshal(row.Payload, &plan) != nil || plan.PlanID != id || plan.BoundedSource == nil ||
		plan.KnowledgeID != source || plan.Attempt != attempt || plan.MaxModelCalls != budget ||
		sourceRecoveryTaskID(&sourcePreview{Plan: plan}) != taskID {
		return nil, errors.New("archive scope or original budget mismatch")
	}
	current, err := previewBoundedSource(tx, tenant, kb, source, attempt, budget, manifest)
	if err != nil {
		return nil, err
	}
	old, now := plan.BoundedSource, current.BoundedAudit
	if plan.OperationID != current.Operation.ID || plan.OperationDigest != current.Plan.OperationDigest ||
		old.SourceVersion != now.SourceVersion || old.SourceEpoch != now.SourceEpoch ||
		old.BlockRowID != now.BlockRowID || old.BlockDigest != now.BlockDigest || old.ManifestDigest != manifest ||
		digest(
			old.SourceVersions,
		) != digest(
			now.SourceVersions,
		) || digest(old.SourceEpochs) != digest(now.SourceEpochs) ||
		digest(old.SourceAttempts) != digest(now.SourceAttempts) ||
		digest(old.SourceSpanFence) != digest(now.SourceSpanFence) {
		return nil, errors.New("original source authority changed before archive rearm")
	}
	current.Plan, current.PriorPlan = plan, &row
	if err := tx.Where(
		"tenant_id=? AND scope=? AND scope_id=? AND task_type='wiki:finalize'",
		tenant,
		repository.WikiBoundedSourceFinalizeScope,
		id,
	).Order("id").Limit(2001).Find(&current.FinalizeRows).Error; err != nil {
		return nil, err
	}
	if len(current.FinalizeRows) > 2000 {
		return nil, errors.New("source finalize backup bound exceeded")
	}
	rows, err := tx.Raw(`SELECT to_jsonb(c) FROM physical_model_calls c
 WHERE tenant_id=? AND metadata->>'recovery_plan_id'=? ORDER BY physical_call_id LIMIT 17`, tenant, id).Rows()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var raw json.RawMessage
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		current.PhysicalCallEvidence = append(current.PhysicalCallEvidence, raw)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(current.PhysicalCallEvidence) > budget {
		return nil, errors.New("original model budget exceeded")
	}
	current.Snapshot = ""
	current.Snapshot = digest(current)
	return current, nil
}
