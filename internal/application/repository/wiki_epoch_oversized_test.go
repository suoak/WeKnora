package repository

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWikiEpochOversizedGroupCountsGuardOnce(t *testing.T) {
	f := newEnterpriseFixture(t)
	for _, id := range []string{"other", "revoked"} {
		require.NoError(t, f.db.Exec(`INSERT INTO knowledges
(id,tenant_id,knowledge_base_id,type,parse_status,enable_status,channel,updated_at)
SELECT ?,tenant_id,knowledge_base_id,type,parse_status,enable_status,channel,updated_at
FROM knowledges WHERE id='doc'`, id).Error)
	}
	require.NoError(t, f.db.Exec(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE `+
		`x<16385)
INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content,content_revision,is_enabled,`+
		`chunk_type,chunk_index)
SELECT 'big-'||x,99,'public-kb','doc','body',1,true,'text',x FROM n`).Error)
	reads := 0
	require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register(
		"oversized_epoch_count", func(tx *gorm.DB) {
			if tx.Statement.Table == "chunks" {
				reads++
			}
		},
	))
	ids := []string{"doc", "other", "revoked"}
	original := newWikiEpochVersions(f.db, "public-kb", 99, ids)
	wantFirst, _, err := original.single("doc")
	require.NoError(t, err)
	wantSecond, _, err := original.single("other")
	require.NoError(t, err)
	singleReads := reads
	reads = 0
	proof := newWikiEpochVersions(f.db, "public-kb", 99, ids)
	first, _, err := proof.get("doc")
	require.NoError(t, err)
	second, _, err := proof.get("other")
	require.NoError(t, err)
	require.Equal(t, wantFirst, first)
	require.Equal(t, wantSecond, second)
	require.Equal(t, singleReads+1, reads, "one shared count guard, with the original complete single scans")
	require.NoError(t, f.db.Exec("UPDATE knowledges SET tenant_id=8 WHERE id='revoked'").Error)
	_, _, err = proof.get("revoked")
	require.ErrorIs(t, err, ErrWikiMCPInputsChanged)
	fresh := newWikiEpochVersions(f.db, "public-kb", 99, ids)
	reads = 0
	_, _, err = fresh.get("other")
	require.NoError(t, err)
	require.Greater(t, reads, 0, "a fresh proof does not reuse the prior negative decision")
}
