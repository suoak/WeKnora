//go:build anydoc && personal_exact_live

package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// Uses the existing actual parser/index/publisher fixture; successful receipt,
// manifest, resource bindings and output fingerprints are never manufactured.
func TestWebPortalParsedPersonalPublicationNative(t *testing.T) {
	exerciseNativeResumeWithFormat(t, false, false, nil, nativeResumeFormatOptions{
		Format: "docx", ReturnAfterPublication: true,
		AssertPublished: func(f *personalRecoveryFixture, proof *personalExactDocument,
			receipt types.PersonalExactReceipt,
		) {
			require.NoError(t, f.db.Exec("INSERT INTO tenants(id,status) VALUES(2,'active')").Error)
			require.NoError(t, f.db.Exec("DELETE FROM tenant_members WHERE user_id='B'").Error)
			require.NoError(
				t,
				f.db.Exec(
					"INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES('B',2,'viewer','active')",
				).Error,
			)
			viewer := types.WithPrincipal(context.Background(), types.Principal{Type: types.PrincipalWebUser, ID: "B"})
			viewer = types.WithCaller(viewer, types.Caller{UserID: "B", TenantID: 2, Role: types.TenantRoleViewer})
			viewer = types.WithExecutionTenant(viewer, 2)
			_, err := f.p.exactPublishedReadContext(viewer, proof.knowledge)
			require.Error(t, err, "ordinary admission cannot mint Portal-only authority")
			read, policy := webPortalExactTestBinding(t, viewer, proof.tenant, proof.kb, proof.knowledge)
			read, err = f.p.exactPublishedReadContext(read, proof.knowledge)
			require.NoError(t, err)
			require.Nil(t, read.Value(exactPublishedFileKey{}))
			var chunks []*types.Chunk
			err = types.ReadExactPublishedPage(read, proof.knowledge, func(page context.Context) error {
				var e error
				chunks, e = f.ks.chunkRepo.ListAllChunksByKnowledgeID(page, proof.tenant, proof.knowledge)
				return e
			})
			require.NoError(t, err)
			require.NotEmpty(t, chunks)
			file, _, err := f.ks.GetKnowledgeFile(read, proof.knowledge)
			require.ErrorIs(t, err, types.ErrExactDocumentScope)
			require.Nil(t, file)
			_, err = access.ResolveKB(
				read,
				access.KBRequest{Caller: types.CallerFromContext(viewer)},
				&types.KnowledgeBase{ID: proof.kb, TenantID: proof.tenant},
				types.OrgRoleViewer,
				nil,
				nil,
			)
			require.Error(t, err, "parsed authority never becomes a KB grant")
			err = types.ReadExactPublishedPage(read, proof.knowledge, func(context.Context) error {
				policy.active = false
				return nil
			})
			require.Error(t, err, "revoke after selecting text cancels output")
			policy.active = true
			for _, mutation := range []string{
				"UPDATE task_pending_ops SET op='staging' WHERE scope='personal_exact_receipt_v1'",
				"UPDATE chunks SET content='changed'",
				"DELETE FROM resource_bindings",
			} {
				t.Run(mutation, func(t *testing.T) {
					tx := f.db.Begin()
					defer tx.Rollback()
					require.NoError(t, tx.Exec("SET LOCAL session_replication_role=replica").Error)
					require.NoError(t, tx.Exec(mutation).Error)
					personal, recovery := *f.s, *f.p
					personal.db = tx
					recovery.service = &personal
					_, err := recovery.exactPublishedReadContext(read, proof.knowledge)
					require.Error(t, err)
				})
			}
		},
	})
}
