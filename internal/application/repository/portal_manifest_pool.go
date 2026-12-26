package repository

import "database/sql"

// PortalManifestSQLPool identifies the root pool used for manifest reads.
// Identity only; the pool is never serialized or used as an authorization cache.
func (r *PortalPublishedManifestRepository) PortalManifestSQLPool() *sql.DB {
	if r == nil || r.db == nil {
		return nil
	}
	pool, _ := r.db.ConnPool.(*sql.DB)
	return pool
}
