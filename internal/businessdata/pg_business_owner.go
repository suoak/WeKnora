package businessdata

import (
	"context"
	"database/sql"
)

// businessOwnerState is read only from the authoritative PG users row. It is
// never copied from JWT claims, the Personal identity provider, or a tenant role.
type businessOwnerState struct {
	active      bool
	systemAdmin bool
	deletedAt   sql.NullTime
}

func (u businessOwnerState) allowed() bool {
	return u.active && u.systemAdmin && !u.deletedAt.Valid
}

// lockBusinessOwner preserves the normative owner-first lock order. The only
// lock modes are chosen by trusted callers; role checks never use a cache.
func lockBusinessOwner(ctx context.Context, tx *sql.Tx, userID string, exclusive bool) (businessOwnerState, error) {
	query := `SELECT is_active, is_system_admin, deleted_at FROM users WHERE id = $1 FOR SHARE`
	if exclusive {
		query = `SELECT is_active, is_system_admin, deleted_at FROM users WHERE id = $1 FOR UPDATE`
	}
	var owner businessOwnerState
	err := tx.QueryRowContext(ctx, query, userID).Scan(&owner.active, &owner.systemAdmin, &owner.deletedAt)
	return owner, err
}
