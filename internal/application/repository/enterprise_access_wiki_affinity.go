package repository

import (
	"github.com/Tencent/WeKnora/internal/application/access"
	"gorm.io/gorm"
)

// VerifyWikiPolicyStoreDB proves only exact root-pool composition. It executes
// no SQL, grants no read and exposes no DB/configuration. Same DSN/path/IDs are
// insufficient; caller-owned transactions are not original roots.
func (r *EnterpriseAccessRepository) VerifyWikiPolicyStoreDB(db *gorm.DB) error {
	if r == nil || r.db == nil || r.db.Statement == nil || r.db.Statement.Context == nil ||
		db == nil || db.Statement == nil || db.Statement.Context == nil {
		return access.ErrForbidden
	}
	for _, current := range []*gorm.DB{r.db, db} {
		if err := current.Statement.Context.Err(); err != nil {
			return err
		}
		if current.Error != nil {
			return current.Error
		}
		if _, parent := current.Statement.ConnPool.(gorm.TxCommitter); parent {
			return access.ErrForbidden
		}
	}
	if err := access.CheckWikiPolicyStoreReceiver(db.Statement.Context, r); err != nil {
		return err
	}
	if !wikiSamePool(r.db.Statement.ConnPool, db.Statement.ConnPool) {
		return access.ErrForbidden
	}
	return nil
}
