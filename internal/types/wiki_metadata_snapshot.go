package types

import (
	"context"
	"reflect"
	"sync"
	"sync/atomic"

	"gorm.io/gorm"
)

type wikiMetadataSnapshotKey struct{}

type wikiMetadataCandidate struct {
	tenant  uint64
	kb, id  string
	version int
}

func wikiMetadataCandidateFor(p *WikiPage) wikiMetadataCandidate {
	return wikiMetadataCandidate{tenant: p.TenantID, kb: p.KnowledgeBaseID, id: p.ID, version: p.Version}
}

type wikiMetadataSnapshot struct {
	pool       gorm.ConnPool
	active     atomic.Bool
	budget     wikiMetadataProofBudget
	authority  WikiReadAuthoritySnapshot
	finish     []func(*gorm.DB) error
	finishMu   sync.Mutex
	closing    bool
	candidates map[wikiMetadataCandidate]struct{}
	finished   map[wikiMetadataCandidate]string
}

func (s *wikiMetadataSnapshot) reserveCandidate(ctx context.Context, key wikiMetadataCandidate) error {
	s.finishMu.Lock()
	defer s.finishMu.Unlock()
	if !s.active.Load() {
		return ErrAssetNotVisible
	}
	if _, seen := s.candidates[key]; seen {
		return ctx.Err()
	}
	if s.closing {
		return ErrAssetNotVisible
	}
	if err := s.budget.consume(ctx, 1, 0, 0, 0); err != nil {
		return err
	}
	if s.candidates == nil {
		s.candidates = map[wikiMetadataCandidate]struct{}{}
	}
	s.candidates[key] = struct{}{}
	return nil
}

func (s *wikiMetadataSnapshot) addFinish(key wikiMetadataCandidate, digest string, finish func(*gorm.DB) error) error {
	s.finishMu.Lock()
	defer s.finishMu.Unlock()
	if s.closing || !s.active.Load() {
		return ErrAssetNotVisible
	}
	if previous, seen := s.finished[key]; seen {
		if previous != digest {
			return ErrAssetNotVisible
		}
		return nil
	}
	if s.finished == nil {
		s.finished = map[wikiMetadataCandidate]string{}
	}
	s.finished[key] = digest
	s.finish = append(s.finish, finish)
	return nil
}

func (s *wikiMetadataSnapshot) owns(db *gorm.DB) bool {
	if s == nil || !s.active.Load() || db == nil || db.Config == nil || db.Dialector == nil || db.Statement == nil || db.Statement.Context == nil ||
		db.Name() != "sqlite" || s.pool == nil || db.Statement.ConnPool == nil || !s.authority.Matches(db.Statement.Context) {
		return false
	}
	t := reflect.TypeOf(s.pool)
	return t == reflect.TypeOf(db.Statement.ConnPool) && t.Comparable() && s.pool == db.Statement.ConnPool
}

// WithWikiAssetMetadataSnapshot binds private proof accounting to an EXISTING
// server-owned SQLite operation transaction. It neither starts/completes that
// transaction nor selects any approved row. All caller/source/private guards
// remain independently necessary. No header, request field or mutable global
// creates this state; the public operation adapter is its sole production caller.
func WithWikiAssetMetadataSnapshot(ctx context.Context, tx *gorm.DB, read func(context.Context) error, readers ...WikiReadGrantIdentityReader) error {
	if ctx == nil || tx == nil || tx.Config == nil || tx.Dialector == nil || tx.Statement == nil || read == nil {
		return ErrAssetNotVisible
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if tx.Name() != "sqlite" || !AssetLifecycleGuardsEnabled(tx) {
		return read(ctx)
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return ErrAssetNotVisible
	}
	if previous, ok := ctx.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot); ok {
		if len(readers) != 0 || !previous.owns(tx.WithContext(ctx)) {
			return ErrAssetNotVisible
		}
		return read(ctx)
	}
	if len(readers) > 1 {
		return ErrAssetNotVisible
	}
	var reader WikiReadGrantIdentityReader
	if len(readers) == 1 {
		reader = readers[0]
	}
	authority, err := CaptureWikiReadAuthority(ctx, reader)
	if err != nil {
		return err
	}
	owner := &wikiMetadataSnapshot{pool: tx.Statement.ConnPool, authority: authority}
	owner.active.Store(true)
	defer owner.active.Store(false)
	scoped := context.WithValue(ctx, wikiMetadataSnapshotKey{}, owner)
	if err := read(scoped); err != nil {
		return err
	}
	owner.finishMu.Lock()
	owner.closing = true
	finishes := append([]func(*gorm.DB) error(nil), owner.finish...)
	owner.finishMu.Unlock()
	for _, finish := range finishes {
		if err := scoped.Err(); err != nil {
			return err
		}
		if err := finish(tx.WithContext(scoped)); err != nil {
			return err
		}
	}
	// Even a known-empty selection must not survive an in-place caller-policy
	// change. No per-row finish callback exists in that case.
	if err := scoped.Err(); err != nil {
		return err // cancellation is operational, not an authority mismatch
	}
	if !owner.owns(tx.WithContext(scoped)) {
		return ErrAssetNotVisible
	}
	return scoped.Err()
}
