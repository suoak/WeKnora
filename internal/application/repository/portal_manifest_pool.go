package repository

import "database/sql"

// Identity only; the pool is never serialized or used as an authorization cache.
func (r *PortalPublishedManifestRepository) PortalManifestSQLPool() *sql.DB {
	if r == nil || r.db == nil {
		return nil
	}
	pool, _ := r.db.ConnPool.(*sql.DB)
	return pool
}
