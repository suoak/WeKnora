package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
	"gorm.io/gorm"
)

// Both errors are successful Redis absence checks; connection/authentication
// failures still deny SQL plan admission. Fresh Redis has no queue registry yet.
func sourceTriggerMissing(err error) bool {
	return errors.Is(err, asynq.ErrTaskNotFound) || errors.Is(err, asynq.ErrQueueNotFound)
}

func completedSourceApply(
	ctx context.Context,
	db *gorm.DB,
	tenant uint64,
	kb, source string,
	attempt int,
	manifest, snapshot, dir string,
) (bool, error) {
	var rows []types.TaskPendingOp
	if err := db.WithContext(ctx).
		Where("tenant_id=? AND scope='wiki_source_recovery_plan' AND scope_id=? AND "+
			"task_type='wiki:source_recovery' AND op='ingest_applied' AND "+
			"payload->>'knowledge_id'=? AND payload->>'reviewed_snapshot'=?",
			tenant, kb, source, snapshot).
		Limit(2).
		Find(&rows).
		Error; err != nil {
		return false, err
	}
	if len(rows) == 0 {
		return false, nil
	}
	if len(rows) != 1 {
		return false, errors.New("completed source receipt is not unique")
	}
	var plan repository.WikiSourceRecoveryPlan
	if json.Unmarshal(rows[0].Payload, &plan) != nil || plan.Attempt != attempt || plan.BoundedSource == nil ||
		plan.BoundedSource.ManifestDigest != manifest {
		return false, errors.New("completed source plan scope changed")
	}
	done, err := repository.WikiBoundedSourceRecoveryCompleted(
		ctx,
		repository.NewWikiPageRepository(db),
		tenant,
		kb,
		source,
		plan.PlanID,
	)
	if err != nil || !done {
		return false, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, plan.PlanID+"-"+snapshot+"-receipt.json"))
	if err != nil {
		return false, err
	}
	var receipt map[string]any
	if json.Unmarshal(raw, &receipt) != nil || receipt["snapshot"] != snapshot ||
		receipt["task_id"] != sourceRecoveryTaskID(&sourcePreview{Plan: plan}) {
		return false, errors.New("private completed receipt mismatch")
	}
	receipt["already_completed"] = true
	return true, json.NewEncoder(os.Stdout).Encode(receipt)
}

// The manifest is an operator-reviewed fixed inventory, not an eligibility
// proof. Every live source/dependency/claim/block check is repeated by SQL.
func reviewSourceManifest(path string, tenant uint64, kb, source string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("absolute source manifest path required")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.Size() > 4<<20 {
		return "", errors.New("source manifest bound exceeded")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var inventory struct {
		Tenant uint64 `json:"tenant"`
		KB     string `json:"kb"`
		Count  int    `json:"count"`
		Docs   []struct {
			ID string `json:"id"`
		} `json:"docs"`
	}
	if json.Unmarshal(raw, &inventory) != nil || inventory.Tenant != tenant || inventory.KB != kb ||
		inventory.Count != len(inventory.Docs) || inventory.Count < 1 || inventory.Count > 256 {
		return "", errors.New("source manifest scope or count mismatch")
	}
	seen := map[string]bool{}
	for _, doc := range inventory.Docs {
		if doc.ID == "" || seen[doc.ID] {
			return "", errors.New("source manifest IDs must be unique")
		}
		seen[doc.ID] = true
	}
	if !seen[source] {
		return "", errors.New("source is not in the reviewed manifest")
	}
	return digest(json.RawMessage(raw)), nil
}

func previewBoundedSource(tx *gorm.DB, tenant uint64, kb, source string,
	attempt, budget int, manifest string,
) (*sourcePreview, error) {
	audit, err := repository.AuditWikiBoundedSourceRecovery(tx.Statement.Context, tx, tenant, kb, source)
	if err != nil {
		return nil, err
	}
	audit.ManifestDigest = manifest
	audit.Snapshot = ""
	audit.Snapshot = digest(audit)
	return previewSource(tx, tenant, kb, audit.SourceVersion, true, source, attempt, budget, audit)
}

func writeSourceBackup(dir, name string, result *sourcePreview) error {
	if !filepath.IsAbs(dir) {
		return errors.New("absolute private output directory required")
	}
	if result.BoundedAudit != nil {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err == nil {
			directory, statErr := os.Lstat(dir)
			if statErr != nil {
				return statErr
			}
			file, statErr := os.Lstat(filepath.Join(dir, name))
			if statErr != nil {
				return statErr
			}
			if !directory.IsDir() || directory.Mode()&os.ModeSymlink != 0 || !file.Mode().IsRegular() ||
				runtime.GOOS != "windows" && (directory.Mode().Perm()&0o077 != 0 || file.Mode().Perm()&0o077 != 0) {
				return errors.New("existing source backup must remain private and not a symlink")
			}
			var original sourcePreview
			if json.Unmarshal(raw, &original) != nil || original.Snapshot != result.Snapshot ||
				digest(original.Plan) != digest(result.Plan) {
				return errors.New("existing private source backup differs from reviewed plan")
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return writePrivate(dir, name, result)
}
