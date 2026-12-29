package postgres

import (
	"fmt"

	"github.com/Tencent/WeKnora/internal/application/access"
	"gorm.io/gorm"
)

// webRankKeywordSQL retains the complete canonical/source/subject relation in
// proof. The lateral OFFSET is a planner fence: an empty lexical relation must
// not scan or repeatedly evaluate proofs for every unrelated embedding. It is
// not a candidate limit. All matching rows pass the original proof before MAX
// groups chunks by document and the sole result limit is applied.
//
// This follows the existing ordered keyword body-reader shape. It emits only
// rank hints, not body authority; all later live document/output checks remain.
func webRankKeywordSQL(proof *gorm.DB, d access.PortalKBDescriptor,
	p access.WebDocumentRankParams,
) (string, []any) {
	var rows []access.WebDocumentRankCandidate
	statement := proof.Session(&gorm.Session{DryRun: true}).
		Select("embeddings.knowledge_base_id,embeddings.knowledge_id").
		Where("embeddings.id=web_lexical.id").Find(&rows).Statement
	vars := append([]any(nil), statement.Vars...)
	vars = append(vars, d.ID, p.Query, int64(d.TenantID), p.Limit+1)
	count := len(vars)
	sql := fmt.Sprintf(
		"WITH web_lexical AS MATERIALIZED (SELECT id,paradedb.score(id) AS rank_score "+
			"FROM embeddings WHERE knowledge_base_id=$%d AND content ||| $%d) "+
			"SELECT CAST($%d AS bigint) AS tenant_id,knowledge_base_id AS kb_id,"+
			"knowledge_id AS document_id,MAX(web_lexical.rank_score) AS score "+
			"FROM web_lexical JOIN LATERAL (%s OFFSET 0) embeddings ON true "+
			"GROUP BY knowledge_base_id,knowledge_id "+
			"ORDER BY score DESC,knowledge_id ASC LIMIT $%d",
		count-3, count-2, count-1, statement.SQL.String(), count,
	)
	return sql, vars
}
