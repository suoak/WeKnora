package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"gorm.io/gorm"
)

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
	if result.BoundedAudit != nil {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err == nil {
			var original sourcePreview
			if json.Unmarshal(raw, &original) != nil || original.Snapshot != result.Snapshot || digest(original.Plan) != digest(result.Plan) {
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
