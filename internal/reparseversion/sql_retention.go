package reparseversion

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

var ErrRetention = errors.New("explicit retained-version read is not permitted")

// SetRetention is trusted system policy DML, not a request-supplied read permit.
// Only previously published versions qualify. A past deadline revokes retention.
// No retention policy changes the active pointer or current authorization.
func (s *SQLStore) SetRetention(ctx context.Context, scope Scope, version string, until time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, principal, err := s.transaction(ctx, scope, AdminPermission)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if principal != s.opts.ReconcilerID {
		return ErrReconciler
	}
	if _, err = s.document(ctx, tx, scope, AdminPermission, principal); err != nil {
		return err
	}
	if !validIdentifier(version) || until.UnixMilli() < 0 || until.After(time.Now().Add(30*24*time.Hour)) {
		return ErrRetention
	}
	var published int
	err = s.row(ctx, tx, `SELECT published FROM rv_versions WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3 AND version_id=$4`, sqlArgs(scope, version)...).Scan(&published)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRetention
	}
	if err != nil {
		return ErrStorage
	}
	if published != 1 {
		return ErrRetention
	}
	_, err = s.exec(ctx, tx, `INSERT INTO rv_retention (tenant_id,kb_id,knowledge_id,version_id,expires_at) VALUES ($1,$2,$3,$4,$5)
 ON CONFLICT (tenant_id,kb_id,knowledge_id,version_id) DO UPDATE SET expires_at=excluded.expires_at`, sqlArgs(scope, version, until.UnixMilli())...)
	if err != nil {
		return ErrStorage
	}
	if err = tx.Commit(); err != nil {
		return ErrUnknown
	}
	return nil
}

// These APIs are explicit history reads. Active reads never invoke them as a
// fallback. The stored, bounded deadline and current authorization are mandatory.
func (s *SQLStore) ReadRetained(ctx context.Context, scope Scope, version string) (ExactSnapshot, error) {
	return s.read(ctx, scope, version, false, IndexTarget{}, true)
}
func (s *SQLStore) ReadRetainedIndexed(ctx context.Context, scope Scope, version string, target IndexTarget) (ExactSnapshot, error) {
	return s.read(ctx, scope, version, true, target, true)
}
