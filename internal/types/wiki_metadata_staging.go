package types

import (
	"context"
	"reflect"
	"sync/atomic"

	"gorm.io/gorm"
)

type wikiMetadataStagingKey struct{}

// This phase-local observation is NOT a selected-set or SQL capability. It
// lets the ordinary full source/seal verifier recheck the exact candidate
// without recursively needing the final pre-count set it is helping prove.
// No public predicate reads this key; COUNT still denies affected rows.
type wikiMetadataStaging struct {
	owner  *wikiMetadataSnapshot
	ctx    context.Context
	proof  *wikiSQLiteMetadataProof
	active atomic.Bool
}

func wikiMetadataSameAuthority(a, b context.Context) bool {
	if CallerFromContext(a) != CallerFromContext(b) {
		return false
	}
	for _, key := range []ContextKey{
		TenantIDContextKey, UserIDContextKey, PrincipalContextKey,
		WebWorkspaceAccessContextKey, WebKnowledgeAccessContextKey, KBGrantsContextKey,
		SharedAgentGrantContextKey, legacyReadScopeContextKey,
	} {
		x, y := a.Value(key), b.Value(key)
		if x == nil || y == nil {
			if x != nil || y != nil {
				return false
			}
			continue
		}
		t := reflect.TypeOf(x)
		if t != reflect.TypeOf(y) || !t.Comparable() || x != y {
			return false
		}
	}
	ka, oka := TenantAPIKeyScopeFromContext(a)
	kb, okb := TenantAPIKeyScopeFromContext(b)
	// These are normalized value-only API-key records; no mutex/policy cache
	// is copied or inspected. Opaque Web policy objects above use identity.
	return oka == okb && reflect.DeepEqual(ka, kb)
}

func withWikiMetadataStaging(db *gorm.DB, page *WikiPage, proof *wikiSQLiteMetadataProof,
	verify func(*gorm.DB) error,
) error {
	if db == nil || db.Statement == nil || db.Statement.Context == nil || page == nil || proof == nil ||
		proof.receipt == nil || verify == nil {
		return ErrAssetNotVisible
	}
	ctx := db.Statement.Context
	owner, ok := ctx.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
	if !ok || !owner.owns(db) || ctx.Value(wikiMetadataStagingKey{}) != nil {
		return ErrAssetNotVisible
	}
	staging := &wikiMetadataStaging{owner: owner, ctx: ctx, proof: proof}
	staging.active.Store(true)
	defer staging.active.Store(false)
	scoped := context.WithValue(ctx, wikiMetadataStagingKey{}, staging)
	work := db.WithContext(scoped).Session(&gorm.Session{NewDB: true})
	if err := checkWikiMetadataStaging(work, page); err != nil {
		return err
	}
	if err := verify(work); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return checkWikiMetadataStaging(work, page)
}

func checkWikiMetadataStaging(db *gorm.DB, page *WikiPage) error {
	if db == nil || db.Statement == nil || db.Statement.Context == nil || page == nil {
		return ErrAssetNotVisible
	}
	ctx := db.Statement.Context
	if err := ctx.Err(); err != nil {
		return err
	}
	s, ok := ctx.Value(wikiMetadataStagingKey{}).(*wikiMetadataStaging)
	if !ok || s == nil || !s.active.Load() || !s.owner.owns(db) || !wikiMetadataSameAuthority(s.ctx, ctx) {
		return ErrAssetNotVisible
	}
	r := s.proof.receipt
	goHash, err := WikiAssetMetadataGoDigest(page)
	if err != nil {
		return err
	}
	if r.Page != page.ID || r.KB != page.KnowledgeBaseID || r.Version != page.Version || goHash != r.GoSHA256 {
		return ErrAssetNotVisible
	}
	physical, err := WikiAssetMetadataPhysicalDigest(db, "page", page.ID, page.TenantID, page.KnowledgeBaseID)
	if err != nil {
		return err
	}
	if physical != r.RowSHA256 {
		return ErrAssetNotVisible
	}
	// Reuse no source boolean: recheck the exact private receipt/epoch/nav
	// proof at both edges of this bounded phase. Ordinary source CONTENT and
	// HMAC verification is the callback's mandatory independent obligation.
	current, err := wikiSQLiteVerifyMetadataWork(db, page, &s.owner.budget, false)
	if err != nil {
		return err
	}
	if current.key != s.proof.key {
		return ErrAssetNotVisible
	}
	return nil
}
