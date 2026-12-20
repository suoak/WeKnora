package repository

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Same version wire representation as resourceVersion, fetched in a bounded
// number of SQL statements rather than per-document queries. No content read.
// Missing epochs/trigger coverage deny; never approximate with updated_at.
func populateDocumentVersions(tx *gorm.DB, docs []types.EnterpriseDocumentState) error {
	return populateDocumentVersionsCached(tx, docs, nil)
}

func populateDocumentVersionsCached(
	tx *gorm.DB, docs []types.EnterpriseDocumentState, cache *documentVersionCache,
) error {
	return populateCanonicalDocumentVersions(tx, docs, cache, true, 0)
}

var errDocumentVersionBatchTooLarge = errors.New("document version batch exceeds chunk metadata limit")

// Wiki provenance needs the same canonical epoch/version representation but
// never turns a policy row into authority. Keep its batch primitive independent
// of policy storage; the existing Wiki source and publication fences still run.
func populateCanonicalDocumentVersions(
	tx *gorm.DB,
	docs []types.EnterpriseDocumentState,
	cache *documentVersionCache,
	includePolicies bool,
	chunkLimit int,
) error {
	return populateDocumentSnapshotVersions(tx, docs, cache, includePolicies, chunkLimit, false)
}

func populateDocumentSnapshotVersions(
	tx *gorm.DB, docs []types.EnterpriseDocumentState, cache *documentVersionCache,
	includePolicies bool, chunkLimit int, published bool,
) error {
	if err := checkDocumentEpochCoverage(tx); err != nil {
		return err
	}
	if len(docs) == 0 {
		return nil
	}
	if len(docs) > 2048 {
		return errors.New("document snapshot resource budget exceeded: HOLD")
	}
	ids := make([]string, 0, len(docs))
	for _, d := range docs {
		ids = append(ids, d.ID)
	}
	type policyRow struct {
		KnowledgeID string
		types.EnterprisePolicy
	}
	var policies []policyRow
	if includePolicies {
		policyQuery, policyMaterial, err := prepareNativeEnabledMaterial(tx.Table("knowledge_access_policies").
			Where("knowledge_id IN ?", ids), types.NativeEnabledSnapshotPolicies)
		if err != nil {
			return err
		}
		if err := policyMaterial.finish(policyQuery.Find(&policies)); err != nil {
			return err
		}
	}
	pm := map[string]types.EnterprisePolicy{}
	for _, p := range policies {
		pm[p.KnowledgeID] = p.EnterprisePolicy
	}
	type versionRow struct {
		TenantID  uint64
		KBID      string
		UpdatedAt time.Time
	}
	type documentRow struct {
		ID        string
		TenantID  uint64
		KBID      string
		UpdatedAt time.Time
	}
	var rows []documentRow
	rowQuery, rowMaterial, err := prepareNativeEnabledMaterial(tx.Table("knowledges").Select("id,tenant_id,knowledge_base_id AS kb_id,updated_at").Where("id IN ? AND deleted_at IS NULL", ids), types.NativeEnabledSnapshotDocumentRows)
	if err != nil {
		return err
	}
	if err := rowMaterial.finish(rowQuery.Find(&rows)); err != nil {
		return err
	}
	rm := map[string]versionRow{}
	for _, r := range rows {
		rm[r.ID] = versionRow{r.TenantID, r.KBID, r.UpdatedAt}
	}
	type epochRow struct {
		KnowledgeID string
		Generation  int64
		Incarnation string
	}
	var epochs []epochRow
	epochQuery, epochMaterial, err := prepareNativeEnabledMaterial(tx.Table("document_access_epochs").Where("knowledge_id IN ?", ids), types.NativeEnabledSnapshotEpochs)
	if err != nil {
		return err
	}
	if err := epochMaterial.finish(epochQuery.Find(&epochs)); err != nil {
		return err
	}
	em := map[string]epochRow{}
	for _, e := range epochs {
		em[e.KnowledgeID] = e
	}
	// The epoch is read afresh, not cached. A change made by any covered writer
	// invalidates the calculation even if updated_at/content_revision is kept.
	missing := make([]string, 0, len(docs))
	stamps := make(map[string]documentVersionStamp, len(docs))
	resolved := make(map[string]bool, len(docs))
	for i := range docs {
		d := &docs[i]
		r, ok := rm[d.ID]
		e := em[d.ID]
		if !ok || r.TenantID == 0 || r.UpdatedAt.IsZero() || e.Generation <= 0 || len(e.Incarnation) != 32 {
			return errors.New("document version unavailable: HOLD")
		}
		stamp := documentVersionStamp{
			ID: d.ID, TenantID: r.TenantID, KBID: r.KBID, UpdatedAt: r.UpdatedAt,
			Generation: e.Generation, Incarnation: e.Incarnation,
		}
		stamps[d.ID] = stamp
		d.EnterprisePolicy = pm[d.ID]
		if published {
			// This namespace cannot satisfy a canonical approval hash. Trigger
			// coverage and every epoch are verified in this same transaction;
			// raw/bulk writes and delete/recreate change this live fence too.
			encoded, err := json.Marshal(stamp)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(encoded)
			d.CurrentVersion = "published-epoch-v1:" + hex.EncodeToString(sum[:])
			continue
		}
		if version, hit := cache.get(stamp); hit {
			d.CurrentVersion = version
			resolved[d.ID] = true
		} else {
			missing = append(missing, d.ID)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	var chunks []map[string]interface{}
	chunkQuery := tx.Table("chunks").
		Select("knowledge_id,id,content_revision,updated_at,is_enabled,deleted_at").
		Where("knowledge_id IN ?", missing).Order("knowledge_id,id")
	if chunkLimit > 0 {
		chunkQuery = chunkQuery.Limit(chunkLimit + 1)
	}
	chunkQuery, chunkMaterial, err := prepareNativeEnabledMaterial(chunkQuery, types.NativeEnabledCanonicalChunks)
	if err != nil {
		return err
	}
	if err := chunkMaterial.finish(chunkQuery.Find(&chunks)); err != nil {
		return err
	}
	if chunkLimit > 0 && len(chunks) > chunkLimit {
		return errDocumentVersionBatchTooLarge
	}
	cm := map[string][]map[string]interface{}{}
	for _, c := range chunks {
		id, ok := c["knowledge_id"].(string)
		if !ok {
			return errors.New("invalid canonical chunk owner")
		}
		delete(c, "knowledge_id")
		cm[id] = append(cm[id], c)
	}
	for i := range docs {
		d := &docs[i]
		if resolved[d.ID] {
			continue
		}
		r, ok := rm[d.ID]
		e := em[d.ID]
		if !ok || r.TenantID == 0 || r.UpdatedAt.IsZero() || e.Generation <= 0 || len(e.Incarnation) != 32 {
			return errors.New("document version unavailable: HOLD")
		}
		// Exported field names/order deliberately match resourceVersion.
		row := struct {
			TenantID  uint64
			KBID      string
			UpdatedAt time.Time
		}{r.TenantID, r.KBID, r.UpdatedAt}
		epoch := struct {
			Generation  int64
			Incarnation string
		}{e.Generation, e.Incarnation}
		encoded, err := json.Marshal(struct {
			Target   types.EnterprisePolicyTarget
			Row      interface{}
			Children interface{}
			Epoch    interface{}
		}{types.EnterprisePolicyTarget{Kind: "knowledge", ID: d.ID}, row, cm[d.ID], epoch})
		if err != nil {
			return err
		}
		sum := sha256.Sum256(encoded)
		d.CurrentVersion = hex.EncodeToString(sum[:])
		d.EnterprisePolicy = pm[d.ID]
		cache.put(stamps[d.ID], d.CurrentVersion)
	}
	return nil
}
