//go:build portal_tx_final_probe && sqlite_fts5 && knowhub_tx_final_postgres

package service

import (
	"context"
	"crypto/md5" // Match the persisted legacy identity; SHA256 is also checked.
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	fileadapter "github.com/Tencent/WeKnora/internal/application/service/file"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// This is an explicit synthetic PERSISTED serving fixture, not a claim that
// import, parser, embedding inference or the atomic publisher ran. Every row,
// file and receipt digest is backed by actual synthetic data; no authority,
// source verifier, repository or file reader is replaced by a success stub.
func txFinalPublishedSourceFixture(
	t *testing.T, db *gorm.DB, probe *PortalTxFinalProbe,
) (context.Context, types.PersonalExactReceipt, string, []byte) {
	t.Helper()
	ctx := context.WithValue(fixture.Key("C", 99, 2, false), types.UserIDContextKey, "C")
	const doc, kb, name = "public-doc", "public-kb", "synthetic.txt"
	data := []byte("Entirely synthetic published source fixture. No enterprise content.\n")
	digest, md := sha256.Sum256(data), md5.Sum(data)
	sha, legacy := hex.EncodeToString(digest[:]), hex.EncodeToString(md[:])
	root := t.TempDir()
	file := filepath.Join(root, name)
	require.NoError(t, os.WriteFile(file, data, 0600))
	catalog := NewResourceCatalog(repository.NewResourceRepository(db))
	ref, err := catalog.Register(ctx, 99, "local://"+name, interfaces.ResourceRegistration{
		Kind: "file", OriginalName: name, Size: int64(len(data)), ContentHash: sha,
	})
	require.NoError(t, err)
	require.NoError(t, catalog.Bind(ctx, ref, types.ResourceOwnerKnowledge, doc, types.ResourceRelationSourceFile))
	resource, err := catalog.Resolve(ctx, ref)
	require.NoError(t, err)
	var binding types.ResourceBinding
	require.NoError(t, db.Where("resource_id=?", resource.ID).Take(&binding).Error)
	importID, attemptID, candidateID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	m := &types.FeishuPersonalImport{
		ID: importID, UserID: "C", AppID: "synthetic-app", OpenID: "synthetic-identity",
		KBID: kb, DocumentToken: "synthetic-document", ResourceType: "file",
		URL:         "https://example.invalid/unused",
		KnowledgeID: doc, AuthMode: types.FeishuUserOAuth, Status: "indexed",
	}
	require.NoError(t, db.Create(m).Error)
	require.NoError(t, db.Create(&types.FeishuPersonalResource{
		ImportID: importID, LogicalKnowledgeID: doc, ActiveVersionID: candidateID,
		CandidateVersionID: candidateID, CurrentAttemptID: attemptID, Generation: 1,
	}).Error)
	attempt := &types.FeishuPersonalAttempt{
		ID: attemptID, ImportID: importID, LogicalKnowledgeID: doc, CandidateVersionID: candidateID,
		Revision: "1", CallerTenantID: 99, AppConfigVersion: "synthetic-app-version",
		GrantEpoch: "synthetic-source-epoch", Status: "indexed", Fence: 1,
		ManifestKey: importID + "/" + attemptID + "/1", ManifestHash: sha,
		ManifestSize: int64(len(data)), ManifestName: name, AuthMode: types.FeishuUserOAuth,
	}
	require.NoError(t, db.Create(attempt).Error)
	store := probe.source.personalRecovery.store
	manifestDir, err := store.path(attempt.ManifestKey)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(manifestDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(manifestDir, "content"), data, 0600))
	manifest, err := json.Marshal(personalManifest{
		AttemptID: attemptID, CandidateID: candidateID, ImportID: importID, Revision: "1",
		Hash: sha, Size: int64(len(data)), Name: name,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(manifestDir, "manifest.json"), manifest, 0600))
	metadata, err := json.Marshal(map[string]string{
		"feishu_mvp_attempt": attemptID, "feishu_manifest_sha256": sha,
	})
	require.NoError(t, err)
	require.NoError(t, db.Table("knowledges").Where("id=?", doc).Updates(map[string]any{
		"channel": "feishu_personal", "file_path": ref, "file_name": name,
		"file_type": "txt", "file_size": len(data), "file_hash": legacy, "metadata": types.JSON(metadata),
	}).Error)
	require.NoError(t, db.Table("chunks").Where("knowledge_id=?", doc).Updates(map[string]any{
		"content": string(data), "start_at": 0, "end_at": len(data),
	}).Error)
	require.NoError(t, db.Create(&types.Model{
		ID: "synthetic-tx-model", TenantID: 99, Name: "synthetic-db-read-only",
		Type: types.ModelTypeEmbedding, Source: types.ModelSourceRemote, Status: types.ModelStatusActive,
	}).Error)
	// Controlled stored vector data; no model request or embedding service.
	require.NoError(t, db.Exec(`INSERT INTO embeddings
(source_id,source_type,chunk_id,knowledge_id,knowledge_base_id,content,dimension,embedding,is_enabled)
VALUES('public-doc-chunk',0,'public-doc-chunk',?,?,?,2,'[1,0]'::halfvec,true)`, doc, kb, string(data)).Error)
	r := types.PersonalExactReceipt{
		Version: 1, TenantID: 99, KnowledgeBaseID: kb, KnowledgeID: doc,
		ImportID: importID, AttemptID: attemptID, CandidateVersionID: candidateID,
		Generation: 1, GrantEpoch: attempt.GrantEpoch, AppConfigVersion: attempt.AppConfigVersion,
		ConnectionIdentity: m.AppID + ":" + m.OpenID, Revision: "1", ResourceID: resource.ID,
		ResourceHandle: resource.Handle, BindingID: binding.ID, FileSHA256: sha, ManifestSHA256: sha,
		FileMD5: legacy, TextChunks: 1, VectorRows: 1,
	}
	// Fixture provenance digests are hashes of the synthetic input/output. They
	// are not evidence of having run the parser/model/publication pipeline.
	r.ParserOutputSHA256 = sha
	require.NoError(t, db.Raw(`SELECT encode(sha256(convert_to(
(to_jsonb(k)-'created_at'-'updated_at')::text,'UTF8')),'hex') FROM knowledges k WHERE k.id=?`, doc).
		Scan(&r.KnowledgeDBSHA256).Error)
	require.NoError(t, db.Raw(`SELECT jsonb_object_agg(c.id,encode(sha256(convert_to(
(to_jsonb(c)-'created_at'-'updated_at'-'seq_id')::text,'UTF8')),'hex'))::text
FROM chunks c WHERE c.knowledge_id=?`, doc).Scan(&r.ChunksDBManifest).Error)
	require.NoError(t, db.Raw(`SELECT jsonb_object_agg(e.source_id,encode(sha256(convert_to(
(to_jsonb(e)-'created_at'-'updated_at'-'id')::text,'UTF8')),'hex'))::text
FROM embeddings e WHERE e.knowledge_id=?`, doc).Scan(&r.VectorsDBManifest).Error)
	chunksDigest := sha256.Sum256([]byte(r.ChunksDBManifest))
	vectorsDigest := sha256.Sum256([]byte(r.VectorsDBManifest))
	r.ChunksSHA256, r.EmbeddingsSHA256 = hex.EncodeToString(chunksDigest[:]), hex.EncodeToString(vectorsDigest[:])
	derived, err := exactDerivedDigest("", nil)
	require.NoError(t, err)
	r.DerivedSHA256 = hex.EncodeToString(derived[:])
	payload, err := json.Marshal(r)
	require.NoError(t, err)
	require.NoError(t, db.Create(&types.TaskPendingOp{
		TenantID: 99, TaskType: "synthetic_serving_fixture", Scope: types.PersonalExactReceiptScope,
		ScopeID: doc, Op: "published", DedupKey: "synthetic-only", Payload: payload,
	}).Error)
	ks := probe.source.personalRecovery.service.knowledge.(*knowledgeService)
	ks.fileSvc = fileadapter.NewResourceCatalogFileService(fileadapter.NewLocalFileService(root, ""), catalog)
	// Positive must pass the real DB predicate BEFORE resolver/final checks.
	valid, err := repository.VerifyPersonalExactPublishedDatabase(ctx, db, r)
	require.NoError(t, err)
	require.True(t, valid)
	return ctx, r, file, data
}

func TestPortalTxFinalPostgresCompletePublishedSourceProof(t *testing.T) {
	for _, mode := range []string{"fixed", "dynamic_all"} {
		t.Run(mode, func(t *testing.T) {
			db, probe, _ := txFinalPostgresFixture(t)
			ctx, receipt, file, data := txFinalPublishedSourceFixture(t, db, probe)
			if mode == "dynamic_all" {
				q := "UPDATE tenant_api_keys SET personal_scope_mode='dynamic_all' WHERE id=2"
				require.NoError(t, db.Exec(q).Error)
			}
			admitted := txFinalAdmitted(t, probe, ctx, receipt.KnowledgeBaseID)
			proof, err := probe.source.personalRecovery.prepareExactPublishedSnapshot(ctx, receipt)
			require.NoError(t, err)
			require.Equal(t, data, proof.file)
			read, err := probe.source.publishedDocumentContext(ctx, receipt.KnowledgeID)
			require.NoError(t, err)
			present, err := types.CheckExactPublishedDocumentRead(read)
			require.NoError(t, err)
			require.True(t, present, "missing/unsupported proof is never positive success")
			require.NoError(t, db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				graph, err := probe.bind(tx)
				require.NoError(t, err)
				owned, err := access.RebindPortalFinalProbe(
					admitted[0], probe.source.Resolver, graph.portal.Resolver,
				)
				require.NoError(t, err)
				boundRead, err := graph.portal.publishedDocumentContext(ctx, receipt.KnowledgeID)
				require.NoError(t, err)
				present, err := types.CheckExactPublishedDocumentRead(boundRead)
				require.NoError(t, err)
				require.True(t, present)
				ownedTargets := []*access.PortalKBTarget{owned}
				visible, personal, err := graph.portal.readablePortalDocumentIDs(ctx, ownedTargets)
				require.NoError(t, err)
				require.True(t, personal[receipt.KnowledgeID])
				require.Contains(t, visible[receipt.KnowledgeBaseID], receipt.KnowledgeID)
				model, err := graph.models.GetModelByID(ctx, "synthetic-tx-model")
				require.NoError(t, err)
				require.Equal(t, "synthetic-tx-model", model.ID)
				return nil
			}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}))
			require.NoError(t, probe.Verify(ctx, admitted), "original fresh late fence is mandatory")
			// Real external-file corruption cannot become a positive source proof.
			require.NoError(t, os.WriteFile(file, []byte("corrupt synthetic file"), 0600))
			_, err = probe.source.personalRecovery.prepareExactPublishedSnapshot(
				ctx, receipt,
			)
			require.Error(t, err)
			require.NoError(t, os.WriteFile(file, data, 0600))
			require.NoError(t, probe.Verify(ctx, admitted))
			// Database faults are committed synthetic mutations, not verifier
			// replacements. Restoration proves the actual proof becomes valid
			// again; old admitted targets are deliberately not reused afterwards.
			// These negatives invoke the original root graph, NOT the owned RR
			// graph; they do not qualify transaction-bound negative behavior.
			var stored types.TaskPendingOp
			require.NoError(t, db.Where("scope=? AND scope_id=?",
				types.PersonalExactReceiptScope, receipt.KnowledgeID).Take(&stored).Error)
			faults := []struct{ name, change, restore string }{
				{"receipt-staging", "UPDATE task_pending_ops SET op='staging' WHERE id=?",
					"UPDATE task_pending_ops SET op='published' WHERE id=?"},
				{"generation-mismatch",
					"UPDATE feishu_personal_resources SET generation=2 WHERE import_id=?",
					"UPDATE feishu_personal_resources SET generation=1 WHERE import_id=?"},
				{"vector-mismatch", "UPDATE embeddings SET is_enabled=false WHERE knowledge_id=?",
					"UPDATE embeddings SET is_enabled=true WHERE knowledge_id=?"},
				{"binding-mismatch",
					"UPDATE resource_bindings SET owner_id='synthetic-other' WHERE id=?",
					"UPDATE resource_bindings SET owner_id='public-doc' WHERE id=?"},
			}
			for _, fault := range faults {
				t.Run(fault.name, func(t *testing.T) {
					var key any = receipt.KnowledgeID
					switch fault.name {
					case "receipt-staging":
						key = stored.ID
					case "generation-mismatch":
						key = receipt.ImportID
					case "binding-mismatch":
						key = receipt.BindingID
					}
					require.NoError(t, db.Exec(fault.change, key).Error)
					_, err := probe.source.personalRecovery.prepareExactPublishedSnapshot(
						ctx, receipt,
					)
					require.Error(t, err)
					require.NoError(t, db.Exec(fault.restore, key).Error)
					_, err = probe.source.personalRecovery.prepareExactPublishedSnapshot(
						ctx, receipt,
					)
					require.NoError(t, err)
				})
			}
		})
	}
}
