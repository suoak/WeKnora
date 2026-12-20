package types

import (
	"context"
	"reflect"
	"sync/atomic"

	"gorm.io/gorm"
)

// NativePGBrowserCandidateOwner is implemented only by the exact private
// repository construction owner. There is no constructor, getter or callback
// authority; this interface returns only verification failure/success.
type NativePGBrowserCandidateOwner interface {
	VerifyNativePGBrowserCandidate(*gorm.DB, *WikiPage) error
}

type pgBrowserCandidateKey struct{}
type pgBrowserCandidatePhase struct {
	owner            NativePGBrowserCandidateOwner
	pool             gorm.ConnPool
	ctx              context.Context
	tenant           uint64
	kb, page, digest string
	version          int
	active           atomic.Bool
}

func nativePGBrowserCandidateOwnerValid(owner NativePGBrowserCandidateOwner) bool {
	if owner == nil {
		return false
	}
	t := reflect.TypeOf(owner)
	return t.Kind() == reflect.Pointer && t.Elem().PkgPath() == nativeBrowserOwnerPackage &&
		t.Elem().Name() == "nativePGBrowserCandidateOwner" && !reflect.ValueOf(owner).IsNil()
}

// VerifyNativePGBrowserCandidate runs one fixed native method, never an
// arbitrary verification callback. The repository's private run boundary owns
// one-use owner expiry; this compositor owns exact phase expiry on every exit.
// No scoped context, DB, receipt or page body is returned.
func VerifyNativePGBrowserCandidate(db *gorm.DB, page *WikiPage, owner NativePGBrowserCandidateOwner) error {
	if !nativePGBrowserCandidateOwnerValid(owner) || db == nil || db.Config == nil || db.Statement == nil ||
		db.Dialector == nil || db.Name() != "postgres" || db.Statement.Context == nil ||
		!AssetLifecycleGuardsEnabled(db) || page == nil || page.ID == "" || page.TenantID == 0 ||
		page.KnowledgeBaseID == "" || page.DeletedAt.Valid {
		return ErrAssetNotVisible
	}
	if db.Error != nil {
		return db.Error
	}
	if err := db.Statement.Context.Err(); err != nil {
		return err
	}
	if _, ok := db.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return ErrAssetNotVisible
	}
	if db.Statement.Context.Value(pgBrowserCandidateKey{}) != nil {
		return ErrAssetNotVisible
	}
	poolType := reflect.TypeOf(db.Statement.ConnPool)
	if poolType == nil || !poolType.Comparable() {
		return ErrAssetNotVisible
	}
	digest, err := WikiAssetMetadataGoDigest(page)
	if err != nil {
		return err
	}
	// The existing metadata proof duration is an upper bound, never an extension
	// of an earlier caller/parent deadline. Source work derives from ORIGINAL
	// authority and receives only this cancellation/deadline.
	bounded, cancel := context.WithTimeout(db.Statement.Context, wikiMetadataProofDuration)
	defer cancel()
	phase := &pgBrowserCandidatePhase{owner: owner, pool: db.Statement.ConnPool, tenant: page.TenantID,
		kb: page.KnowledgeBaseID, page: page.ID, version: page.Version, digest: digest}
	phase.ctx = context.WithValue(bounded, pgBrowserCandidateKey{}, phase)
	phase.active.Store(true)
	defer phase.active.Store(false)
	return owner.VerifyNativePGBrowserCandidate(db.WithContext(phase.ctx), page)
}

func (p *pgBrowserCandidatePhase) matches(db *gorm.DB, page *WikiPage) bool {
	if p == nil || !p.active.Load() || !nativePGBrowserCandidateOwnerValid(p.owner) || db == nil ||
		db.Config == nil || db.Dialector == nil || db.Statement == nil || db.Statement.Context != p.ctx || db.Name() != "postgres" ||
		db.Statement.Context.Err() != nil || page == nil || page.DeletedAt.Valid ||
		page.TenantID != p.tenant || page.KnowledgeBaseID != p.kb || page.ID != p.page || page.Version != p.version {
		return false
	}
	t := reflect.TypeOf(p.pool)
	if t == nil || !t.Comparable() || t != reflect.TypeOf(db.Statement.ConnPool) || p.pool != db.Statement.ConnPool {
		return false
	}
	digest, err := WikiAssetMetadataGoDigest(page)
	return err == nil && digest == p.digest
}
