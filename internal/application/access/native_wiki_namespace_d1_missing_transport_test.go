package access_test

import (
	"errors"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestD1ActualModelFilteredAbsenceKeepsOriginalMapping(t *testing.T) {
	for _, name := range []string{"document_missing", "document_deleted", "document_private", "document_asset", "kb_deleted", "kb_private", "kb_evaluation"} {
		t.Run(name, func(t *testing.T) {
			f := n1Real(t, true)
			id := "public-doc"
			kbRead := false
			switch name {
			case "document_missing":
				id = "d1-real-missing-doc"
			case "document_deleted":
				require.NoError(t, f.db.Exec("UPDATE knowledges SET deleted_at=CURRENT_TIMESTAMP WHERE id='public-doc'").Error)
			case "document_private", "kb_private":
				require.NoError(t, f.db.Exec("INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES('public-kb','A')").Error)
			case "document_asset":
				require.NoError(t, f.db.Exec("INSERT INTO knowledge_asset_lifecycles(tenant_id,knowledge_id,state,version,updated_at) VALUES(99,'public-doc','trashed',1,CURRENT_TIMESTAMP)").Error)
			case "kb_deleted":
				require.NoError(t, f.db.Exec("UPDATE knowledge_bases SET deleted_at=CURRENT_TIMESTAMP WHERE id='public-kb'").Error)
			case "kb_evaluation":
				require.NoError(t, f.db.Exec("UPDATE knowledge_bases SET type='evaluation' WHERE id='public-kb'").Error)
			}
			kbRead = name == "kb_deleted" || name == "kb_private" || name == "kb_evaluation"
			pool, err := f.db.DB()
			require.NoError(t, err)
			pool.SetMaxOpenConns(1)
			h, err := access.NewNativeD1SourcesPrefixForTest(f.db, f.ctx, []string{id})
			require.NoError(t, err)
			defer func() { _ = h.Abort(err) }()
			kind := types.NativeWikiNamespaceD1Document
			if kbRead {
				row, e := h.KB("public-kb")
				require.Nil(t, row)
				err = e
				kind = types.NativeWikiNamespaceD1KnowledgeBase
				require.ErrorIs(t, err, repository.ErrKnowledgeBaseNotFound)
			} else {
				row, e := h.Document(id)
				require.Nil(t, row)
				err = e
				require.ErrorIs(t, err, repository.ErrKnowledgeNotFound)
			}
			require.NotErrorIs(t, err, types.ErrNativeWikiNamespaceD1, "successful empty First is original absence, not drift")
			require.NotErrorIs(t, err, access.ErrNativeWikiNamespaceUnsupportedTerminal)
			r := h.Snapshot()
			require.False(t, r.Current)
			require.False(t, r.Busy)
			require.False(t, r.Tx)
			require.Zero(t, h.OriginalObservedCount())
			require.Error(t, h.Abort(err))
			waitN1Signal(t, h.Done())
			require.Zero(t, pool.Stats().InUse)
			_ = kind
		})
	}
}

func TestD1EmptyFirstCannotHideDriverOrCloseCause(t *testing.T) {
	for _, name := range []string{"header_sql", "material_sql", "material_close"} {
		t.Run(name, func(t *testing.T) {
			h, b, pool := d1AdmissionFixtureWithSources(t, false, []string{"d1-real-missing-doc"})
			b.unblock()
			cause := errors.New("D1 real delegated driver " + name)
			if name == "header_sql" {
				b.failQueryPrefix = "SELECT COUNT(*) AS n_count"
				b.queryCause = cause
			}
			if name == "material_sql" {
				b.failQueryPrefix = "SELECT knowledges.id AS id"
				b.queryCause = cause
			}
			if name == "material_close" {
				b.failClosePrefix = "SELECT knowledges.id AS id"
				b.closeCause = cause
			}
			row, err := h.Document("d1-real-missing-doc")
			require.Nil(t, row)
			require.ErrorIs(t, err, cause)
			require.NotErrorIs(t, err, repository.ErrKnowledgeNotFound, "operational failure cannot be mapped to expected absence")
			require.Zero(t, h.OriginalObservedCount())
			s := h.Snapshot()
			require.False(t, s.Current)
			require.False(t, s.Tx)
			require.False(t, s.Busy)
			before := b.queries.Load()
			row, err = h.Document("d1-real-missing-doc")
			require.Nil(t, row)
			require.ErrorIs(t, err, cause)
			require.Equal(t, before, b.queries.Load())
			require.ErrorIs(t, h.Abort(err), cause)
			waitN1Signal(t, h.Done())
			require.Zero(t, pool.Stats().InUse)
		})
	}
}
