package types

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrAssetTaskSuperseded stops tasks admitted before a lifecycle transition.
var ErrAssetTaskSuperseded = errors.New("knowledge lifecycle task version is superseded")

// AssetTaskContext travels independently of tracing and caller audit identity.
// A legacy payload has version zero and cannot publish a restored asset.
type AssetTaskContext struct {
	LifecycleVersion int64                        `json:"lifecycle_version,omitempty"`
	Resources        map[string]AssetTaskResource `json:"asset_resources,omitempty"`
	DispatchKey      string                       `json:"asset_dispatch_key,omitempty"`
}

// AssetTaskResource is a trusted enqueue snapshot, not a request capability.
// Move continuation retains the original source and generation throughout retries.
type AssetTaskResource struct {
	TenantID   uint64   `json:"tenant_id"`
	KBID       string   `json:"kb_id"`
	Version    int64    `json:"version"`
	ChunkIDs   []string `json:"chunk_ids,omitempty"`
	TaskID     string   `json:"task_id,omitempty"`
	TargetKBID string   `json:"target_kb_id,omitempty"`
	Mode       string   `json:"mode,omitempty"`
}

type assetTaskResourcesKey struct{}

// BindAssetMoveTask checks the persisted operation binding before admission.
// Legacy tasks retain generation zero; this never reads a replacement version.
func BindAssetMoveTask(snapshot AssetTaskContext, tenant uint64, source, target, taskID, mode string,
	ids []string,
) (AssetTaskContext, []string) {
	bound := AssetTaskContext{LifecycleVersion: snapshot.LifecycleVersion, Resources: map[string]AssetTaskResource{}}
	var selected []string
	for _, id := range ids {
		proof, exists := snapshot.Resources[id]
		if len(snapshot.Resources) == 0 {
			proof = AssetTaskResource{
				TenantID: tenant, KBID: source, Version: snapshot.LifecycleVersion,
				TaskID: taskID, TargetKBID: target, Mode: mode,
			}
			exists = true
		}
		if !exists || proof.TenantID != tenant || proof.KBID != source || proof.TargetKBID != target ||
			proof.TaskID != taskID || proof.Mode != mode {
			continue
		}
		bound.Resources[id] = proof
		selected = append(selected, id)
	}
	return bound, selected
}

// AssetTaskResources returns a copy of the admitted server-side snapshot.
func AssetTaskResources(ctx context.Context) (map[string]AssetTaskResource, bool) {
	resources, ok := ctx.Value(assetTaskResourcesKey{}).(map[string]AssetTaskResource)
	return cloneAssetTaskResources(resources), ok
}

func cloneAssetTaskResources(resources map[string]AssetTaskResource) map[string]AssetTaskResource {
	copyOf := make(map[string]AssetTaskResource, len(resources))
	for id, resource := range resources {
		resource.ChunkIDs = slices.Clone(resource.ChunkIDs)
		copyOf[id] = resource
	}
	return copyOf
}

type assetTaskParent struct {
	ID              string
	TenantID        uint64
	KnowledgeBaseID string
	Metadata        JSON
}

func assetTaskMoveMatches(row assetTaskParent, id string, proof AssetTaskResource) bool {
	if proof.TaskID == "" || proof.TargetKBID == "" {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(row.Metadata, &fields) != nil {
		return false
	}
	var state struct {
		TaskID    string `json:"task_id"`
		Operation string `json:"operation"`
		SourceKB  string `json:"source_kb"`
		TargetKB  string `json:"target_kb"`
		SourceID  string `json:"source_id"`
		Mode      string `json:"mode"`
		Phase     string `json:"phase"`
	}
	if json.Unmarshal(fields[KnowledgeTransferMetadataKey], &state) != nil {
		return false
	}
	return state.TaskID == proof.TaskID && state.Operation == "move" && state.SourceKB == proof.KBID &&
		state.TargetKB == proof.TargetKBID && state.SourceID == id && state.Mode == proof.Mode &&
		(state.Phase == "moving" || state.Phase == "done" || state.Phase == "reparse_pending")
}

func checkAssetTaskResource(ctx context.Context, db *gorm.DB, row assetTaskParent, proof AssetTaskResource) error {
	if proof.TenantID == 0 || row.TenantID != proof.TenantID || row.ID == "" || proof.KBID == "" {
		return ErrAssetTaskSuperseded
	}
	if row.KnowledgeBaseID != proof.KBID &&
		(row.KnowledgeBaseID != proof.TargetKBID || !assetTaskMoveMatches(row, row.ID, proof)) {
		return ErrAssetTaskSuperseded
	}
	fenced := WithAssetTaskFence(ctx, row.ID, proof.Version)
	return CheckAssetDocumentRead(db.WithContext(fenced), row.ID, row.KnowledgeBaseID)
}

// CaptureAssetTaskResources is called at initial trusted enqueue, before rows
// are removed. It never upgrades an existing task fence to the latest version.
func CaptureAssetTaskResources(ctx context.Context, db *gorm.DB, tenant uint64, kb string,
	ids, chunks []string,
) (AssetTaskContext, error) {
	proof := AssetTaskContext{Resources: map[string]AssetTaskResource{}}
	if !AssetLifecycleGuardsEnabled(db) {
		return proof, nil
	}
	if tenant == 0 || kb == "" {
		return proof, ErrAssetTaskSuperseded
	}
	admitted, taskBatch := AssetTaskResources(ctx)
	owners := map[string][]string{}
	for _, id := range ids {
		owners[id] = nil
	}
	if len(chunks) != 0 {
		var rows []struct{ ID, KnowledgeID string }
		if err := db.WithContext(ctx).Raw(`SELECT id,knowledge_id FROM chunks
WHERE tenant_id=? AND knowledge_base_id=? AND id IN ? AND deleted_at IS NULL`, tenant, kb, chunks).
			Scan(&rows).Error; err != nil {
			return proof, err
		}
		if len(rows) != len(chunks) {
			return proof, ErrAssetTaskSuperseded
		}
		for _, row := range rows {
			owners[row.KnowledgeID] = append(owners[row.KnowledgeID], row.ID)
		}
	}
	for id, chunkIDs := range owners {
		var row struct {
			TenantID        uint64
			KnowledgeBaseID string
			Version         int64
		}
		if err := db.WithContext(ctx).Raw(`SELECT k.tenant_id,k.knowledge_base_id,COALESCE(a.version,0) AS version
FROM knowledges k LEFT JOIN knowledge_asset_lifecycles a ON a.tenant_id=k.tenant_id AND a.knowledge_id=k.id
WHERE k.id=? AND k.deleted_at IS NULL`, id).Scan(&row).Error; err != nil {
			return proof, err
		}
		if row.TenantID != tenant || row.KnowledgeBaseID != kb {
			return proof, ErrAssetTaskSuperseded
		}
		if taskBatch {
			original, exists := admitted[id]
			if !exists || original.TenantID != tenant || original.KBID != kb || original.Version != row.Version {
				return proof, ErrAssetTaskSuperseded
			}
		}
		fenced := WithAssetTaskFence(ctx, id, row.Version)
		if taskID, expected, exists := AssetTaskFence(ctx); exists && (taskID != id || expected != row.Version) {
			return proof, ErrAssetTaskSuperseded
		}
		if err := CheckAssetDocumentRead(db.WithContext(fenced), id, kb); err != nil {
			return proof, err
		}
		proof.Resources[id] = AssetTaskResource{TenantID: tenant, KBID: kb, Version: row.Version, ChunkIDs: chunkIDs}
	}
	return proof, nil
}

// AdmitAssetTaskResources validates each persisted entry independently. A legacy
// batch may retain version-zero compatibility only for an explicit original KB.
func AdmitAssetTaskResources(ctx context.Context, db *gorm.DB, tenant uint64, kb string,
	ids, chunks []string, snapshot AssetTaskContext,
) (context.Context, []string, []string, error) {
	if !AssetLifecycleGuardsEnabled(db) {
		return ctx, ids, chunks, nil
	}
	if len(ids) == 0 && len(chunks) == 0 {
		return ctx, nil, nil, ErrAssetTaskSuperseded
	}
	proofs := cloneAssetTaskResources(snapshot.Resources)
	if len(proofs) == 0 {
		// A chunk-only legacy payload names no original document. Current index
		// ownership cannot reconstruct its missing enqueue-time generation.
		if len(chunks) != 0 || kb == "" {
			return ctx, nil, nil, ErrAssetTaskSuperseded
		}
		for _, id := range ids {
			proofs[id] = AssetTaskResource{TenantID: tenant, KBID: kb, Version: snapshot.LifecycleVersion}
		}
	}
	admitted := map[string]AssetTaskResource{}
	var allowedIDs, allowedChunks []string
	for id, proof := range proofs {
		if proof.TenantID != tenant {
			continue
		}
		if kb != "" && proof.KBID != kb && proof.TargetKBID != kb {
			continue
		}
		if len(ids) != 0 && !slices.Contains(ids, id) {
			continue
		}
		var row assetTaskParent
		if err := db.WithContext(ctx).Raw(`SELECT id,tenant_id,knowledge_base_id,metadata
FROM knowledges WHERE id=? AND deleted_at IS NULL`, id).Scan(&row).Error; err != nil {
			return ctx, nil, nil, err
		}
		if err := checkAssetTaskResource(ctx, db, row, proof); err != nil {
			if errors.Is(err, ErrAssetNotVisible) || errors.Is(err, ErrAssetTaskSuperseded) {
				continue
			}
			return ctx, nil, nil, err
		}
		admitted[id] = proof
		allowedIDs = append(allowedIDs, id)
		for _, chunk := range proof.ChunkIDs {
			if slices.Contains(chunks, chunk) {
				allowedChunks = append(allowedChunks, chunk)
			}
		}
	}
	slices.Sort(allowedIDs)
	slices.Sort(allowedChunks)
	return context.WithValue(ctx, assetTaskResourcesKey{}, admitted), allowedIDs, allowedChunks, nil
}

// AssetTaskResourceContext narrows an admitted batch to the exact item.
func AssetTaskResourceContext(ctx context.Context, id string) context.Context {
	if resources, ok := AssetTaskResources(ctx); ok {
		if proof, exists := resources[id]; exists {
			ctx = context.WithValue(ctx, assetTaskResourcesKey{}, map[string]AssetTaskResource{id: proof})
			return WithAssetTaskFence(ctx, id, proof.Version)
		}
		ctx = context.WithValue(ctx, assetTaskResourcesKey{}, map[string]AssetTaskResource{})
		return WithAssetTaskFence(ctx, id, -1)
	}
	return ctx
}

// WithAssetTaskRows serializes actual PG mutations with lifecycle admission.
// KB locks precede sorted parent locks, including absent version-zero journals.
// The callback must constrain its write to the returned exact row IDs.
// With lifecycle guards enabled, chunk/embedding callbacks receive disjoint
// batches in one transaction; callers returning row lists must aggregate them.
func WithAssetTaskRows(ctx context.Context, db *gorm.DB, table, column string, ids []string,
	write func(*gorm.DB, []string) error,
) error {
	if (table != "chunks" && table != "embeddings" && table != "knowledges") ||
		(column != "id" && column != "chunk_id" && column != "source_id" && column != "knowledge_id") {
		return ErrAssetTaskSuperseded
	}
	if len(ids) == 0 {
		return nil
	}
	if !AssetLifecycleGuardsEnabled(db) {
		if column == "id" {
			return write(db.WithContext(ctx), ids)
		}
		var primaryKeys []string
		if err := db.WithContext(ctx).Table(table).Where(column+" IN ?", ids).
			Pluck("id", &primaryKeys).Error; err != nil {
			return err
		}
		return write(db.WithContext(ctx), primaryKeys)
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var rows []assetTaskWriteRow
		tenantColumn := "r.tenant_id"
		chunkColumn := "r.id"
		if table == "embeddings" {
			tenantColumn, chunkColumn = "k.tenant_id", "r.chunk_id"
		}
		query := "SELECT r.id,r.knowledge_id,r.knowledge_base_id," +
			"k.knowledge_base_id AS parent_kb_id," + chunkColumn + " AS chunk_id," + tenantColumn +
			" AS tenant_id FROM " + table + " r JOIN knowledges k ON k.id=r.knowledge_id WHERE r." + column + " IN ?"
		if table == "knowledges" && column == "id" {
			query = "SELECT id,id AS knowledge_id,knowledge_base_id,tenant_id FROM knowledges WHERE id IN ?"
		}
		if err := tx.Raw(query, ids).Scan(&rows).Error; err != nil {
			return err
		}
		kbIDs, docIDs := []string{}, []string{}
		for _, row := range rows {
			kbIDs = append(kbIDs, row.KnowledgeBaseID)
			if row.ParentKBID != "" {
				kbIDs = append(kbIDs, row.ParentKBID)
			}
			docIDs = append(docIDs, row.KnowledgeID)
		}
		proofs, strict := AssetTaskResources(ctx)
		for _, proof := range proofs {
			kbIDs = append(kbIDs, proof.KBID)
			if proof.TargetKBID != "" {
				kbIDs = append(kbIDs, proof.TargetKBID)
			}
		}
		slices.Sort(kbIDs)
		kbIDs = slices.Compact(kbIDs)
		slices.Sort(docIDs)
		docIDs = slices.Compact(docIDs)
		parentsHeld := len(rows) != 0
		type parentIdentity struct {
			tenant        uint64
			kb, knowledge string
		}
		checkedParents := map[parentIdentity]bool{}
		checkParent := func(tenant uint64, kb, knowledge string) error {
			if kb == "" {
				return nil
			}
			key := parentIdentity{tenant, kb, knowledge}
			held, checked := checkedParents[key]
			if !checked {
				var err error
				held, err = CheckAssetWriteParentsHeld(tx, tenant, kb, knowledge)
				if err != nil {
					return err
				}
				checkedParents[key] = held
			}
			parentsHeld = parentsHeld && held
			return nil
		}
		for _, row := range rows {
			for _, kb := range []string{row.KnowledgeBaseID, row.ParentKBID} {
				if err := checkParent(row.TenantID, kb, row.KnowledgeID); err != nil {
					return err
				}
			}
		}
		for id, proof := range proofs {
			for _, kb := range []string{proof.KBID, proof.TargetKBID} {
				if err := checkParent(proof.TenantID, kb, id); err != nil {
					return err
				}
			}
		}
		suffix := ""
		if tx.Name() == "postgres" && !parentsHeld {
			suffix = " FOR UPDATE"
		}
		var locked []struct{ ID string }
		if len(kbIDs) != 0 && !parentsHeld {
			if err := tx.Raw("SELECT id FROM knowledge_bases WHERE id IN ? ORDER BY id"+suffix, kbIDs).
				Scan(&locked).Error; err != nil {
				return err
			}
		}
		var parents []assetTaskParent
		if err := tx.Raw(`SELECT id,tenant_id,knowledge_base_id,metadata FROM knowledges
WHERE id IN ? AND deleted_at IS NULL ORDER BY id`+suffix, docIDs).Scan(&parents).Error; err != nil {
			return err
		}
		current := map[string]assetTaskParent{}
		for _, parent := range parents {
			if err := CheckReparseCleanupWrite(tx, parent.TenantID, parent.KnowledgeBaseID, parent.ID); err != nil {
				return err
			}
			current[parent.ID] = parent
		}
		allowed := []string{}
		var admittedRows []assetTaskWriteRow
		for _, row := range rows {
			parent, exists := current[row.KnowledgeID]
			if !exists {
				continue
			}
			proof, hasProof := proofs[row.KnowledgeID]
			if strict && !hasProof {
				continue
			}
			if !strict {
				proof = AssetTaskResource{TenantID: row.TenantID, KBID: row.KnowledgeBaseID}
				if tenant, ok := TenantIDFromContext(ctx); ok && tenant != row.TenantID {
					continue
				}
				if taskID, version, fenced := AssetTaskFence(ctx); fenced {
					if taskID != row.KnowledgeID {
						continue
					}
					proof.Version = version
				} else {
					var version int64
					if err := tx.Raw(`SELECT COALESCE((SELECT version FROM knowledge_asset_lifecycles
WHERE tenant_id=? AND knowledge_id=?),0)`, row.TenantID, row.KnowledgeID).Scan(&version).Error; err != nil {
						return err
					}
					proof.Version = version
				}
			}
			if row.TenantID != proof.TenantID {
				continue
			}
			if row.KnowledgeBaseID != proof.KBID &&
				(row.KnowledgeBaseID != proof.TargetKBID || !assetTaskMoveMatches(parent, row.KnowledgeID, proof)) {
				continue
			}
			if strict && table != "knowledges" && len(proof.ChunkIDs) != 0 &&
				!slices.Contains(proof.ChunkIDs, row.ChunkID) {
				continue
			}
			if err := checkAssetTaskResource(ctx, tx, parent, proof); err != nil {
				if errors.Is(err, ErrAssetNotVisible) || errors.Is(err, ErrAssetTaskSuperseded) {
					continue
				}
				return err
			}
			allowed = append(allowed, row.ID)
			row.ParentKBID = parent.KnowledgeBaseID
			admittedRows = append(admittedRows, row)
		}
		if len(rows) != 0 && len(allowed) == 0 {
			if strict {
				return nil
			}
			return ErrAssetTaskSuperseded
		}
		// Document creation/upsert consumes the full admitted document set once.
		// Existing-row mutations may expand one document into many physical rows;
		// bound each owner predicate while keeping all writes in this transaction.
		const mutationBatchSize = 1000
		if table == "knowledges" || len(allowed) == 0 {
			writeCtx := context.WithValue(ctx, assetTaskWriteRowsKey{table}, admittedRows)
			return write(tx.WithContext(writeCtx), allowed)
		}
		for start := 0; start < len(allowed); start += mutationBatchSize {
			if err := ctx.Err(); err != nil {
				return err
			}
			end := min(start+mutationBatchSize, len(allowed))
			writeCtx := context.WithValue(ctx, assetTaskWriteRowsKey{table}, admittedRows[start:end])
			if err := write(tx.WithContext(writeCtx), allowed[start:end]); err != nil {
				return err
			}
		}
		return nil
	})
}

type assetTaskWriteRowsKey struct{ table string }

type assetTaskWriteRow struct {
	ID, KnowledgeID, KnowledgeBaseID, ChunkID, ParentKBID string
	TenantID                                              uint64
}

// AssetTaskRowPredicate binds a mutation to admitted primary keys and their
// persisted owners. Selector values such as chunk_id are never write authority.
func AssetTaskRowPredicate(db *gorm.DB, table string, ids []string) clause.Expression {
	if table != "chunks" && table != "embeddings" {
		return clause.Expr{SQL: "FALSE"}
	}
	var values any = ids
	numericIDs := make(map[string]int64, len(ids))
	if table == "embeddings" {
		keys := make([]int64, 0, len(ids))
		for _, id := range ids {
			key, err := strconv.ParseInt(id, 10, 64)
			if err != nil || key <= 0 {
				return clause.Expr{SQL: "FALSE"}
			}
			numericIDs[id] = key
			keys = append(keys, key)
		}
		values = keys
	}
	primaryKeys := clause.Expr{SQL: table + ".id IN ?", Vars: []any{values}}
	if !AssetLifecycleGuardsEnabled(db) {
		return primaryKeys
	}
	rows, ok := db.Statement.Context.Value(assetTaskWriteRowsKey{table}).([]assetTaskWriteRow)
	if !ok {
		return clause.Expr{SQL: "FALSE"}
	}
	var owners []clause.Expression
	for _, row := range rows {
		if !slices.Contains(ids, row.ID) {
			continue
		}
		switch table {
		case "embeddings":
			owners = append(owners, clause.Expr{
				SQL: `embeddings.id=? AND embeddings.knowledge_id=?
AND embeddings.knowledge_base_id=? AND COALESCE(embeddings.chunk_id,'')=? AND EXISTS(
SELECT 1 FROM knowledges asset_task_parent WHERE asset_task_parent.id=embeddings.knowledge_id
AND asset_task_parent.tenant_id=? AND asset_task_parent.knowledge_base_id=?)`,
				Vars: []any{
					numericIDs[row.ID], row.KnowledgeID, row.KnowledgeBaseID,
					row.ChunkID, row.TenantID, row.ParentKBID,
				},
			})
		case "chunks":
			owners = append(owners, clause.Expr{
				SQL: `chunks.id=? AND chunks.tenant_id=?
AND chunks.knowledge_id=? AND chunks.knowledge_base_id=?`,
				Vars: []any{row.ID, row.TenantID, row.KnowledgeID, row.KnowledgeBaseID},
			})
		}
	}
	if len(owners) == 0 {
		return clause.Expr{SQL: "FALSE"}
	}
	return clause.And(primaryKeys, clause.Or(owners...))
}

// SetAssetTaskVersion stamps a server-derived lifecycle version.
func (p *AssetTaskContext) SetAssetTaskVersion(version int64) { p.LifecycleVersion = version }

type (
	assetTaskFenceKey struct{}
	assetTaskFence    struct {
		id      string
		version int64
	}
)

// WithAssetTaskFence is used only by validated task/recovery adapters. HTTP
// requests cannot create its private context key by supplying a version field.
func WithAssetTaskFence(ctx context.Context, id string, version int64) context.Context {
	return context.WithValue(ctx, assetTaskFenceKey{}, assetTaskFence{id, version})
}

// AssetTaskFence returns the exact worker snapshot, not a cleanup capability.
func AssetTaskFence(ctx context.Context) (string, int64, bool) {
	f, ok := ctx.Value(assetTaskFenceKey{}).(assetTaskFence)
	return f.id, f.version, ok
}

// StampAssetTask propagates the observed version before serializing a payload.
// Tasks without a knowledge identity are unaffected. Reflection reads only the
// identity field; lifecycle stamping never depends on telemetry being enabled.
func StampAssetTask(ctx context.Context, payload any) {
	carrier, ok := payload.(interface{ SetAssetTaskVersion(int64) })
	if !ok {
		return
	}
	v := reflect.ValueOf(payload)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return
	}
	v = v.Elem()
	if v.Kind() != reflect.Struct {
		return
	}
	if resources, admitted := AssetTaskResources(ctx); admitted {
		owner := v.FieldByName("KnowledgeID")
		hasIdentity := false
		if owner.IsValid() && owner.Kind() == reflect.String && owner.String() != "" {
			hasIdentity = true
			selected := map[string]AssetTaskResource{}
			if proof, exists := resources[owner.String()]; exists {
				selected[owner.String()] = proof
			}
			resources = selected
		}
		for _, name := range []string{"KnowledgeIDs", "ChunkIDs"} {
			field := v.FieldByName(name)
			if field.IsValid() && field.Kind() == reflect.Slice && field.Len() != 0 {
				hasIdentity = true
			}
		}
		field := v.FieldByName("Resources")
		if hasIdentity && field.IsValid() && field.CanSet() &&
			field.Type() == reflect.TypeOf(resources) && field.IsNil() {
			field.Set(reflect.ValueOf(resources))
		}
	}
	id := v.FieldByName("KnowledgeID")
	if !id.IsValid() || id.Kind() != reflect.String || id.String() == "" {
		return
	}
	if taskID, version, fenced := AssetTaskFence(ctx); fenced && taskID == id.String() {
		carrier.SetAssetTaskVersion(version)
		return
	}
	if scope, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope); ok {
		scope.mu.Lock()
		version := scope.assetVersions[id.String()]
		scope.mu.Unlock()
		carrier.SetAssetTaskVersion(version.Version)
	}
}
