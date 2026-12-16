package types

import (
	"context"
	"sync"
	"time"

	"gorm.io/gorm"
)

const (
	wikiMetadataCandidateLimit = 4096
	wikiMetadataRawLimit       = 16 << 20
	wikiMetadataEncodedLimit   = 32 << 20
	wikiMetadataProofDuration  = 2 * time.Second
	wikiMetadataBatchSize      = 64
)

// Private, operation-owned accounting. No mutable global clock/cache or public
// approval constructor. The transaction-bound caller owns the complete result;
// exhausting any bound discards that entire result, including count/cursor.
type wikiMetadataProofBudget struct {
	mu           sync.Mutex
	candidates   int
	raw, encoded int64
	work         time.Duration
}

// ReserveWikiMetadataSourceBytes is internal accounting, never a read grant.
// The fixed repository verifier sizes its exact source rows before hydration.
func ReserveWikiMetadataSourceBytes(db *gorm.DB, raw int64) error {
	if db == nil || db.Statement == nil || db.Statement.Context == nil {
		return ErrAssetNotVisible
	}
	owner, ok := db.Statement.Context.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
	if !ok || !owner.owns(db) {
		return ErrAssetNotVisible
	}
	return owner.budget.consume(db.Statement.Context, 0, raw, 0, 0)
}

func (b *wikiMetadataProofBudget) consume(ctx context.Context, candidates int, raw, encoded int64, work time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if candidates < 0 || raw < 0 || encoded < 0 || work < 0 ||
		candidates > wikiMetadataCandidateLimit-b.candidates || raw > wikiMetadataRawLimit-b.raw ||
		encoded > wikiMetadataEncodedLimit-b.encoded || work > wikiMetadataProofDuration-b.work {
		return &WikiMetadataReadBudgetError{}
	}
	b.candidates += candidates
	b.raw += raw
	b.encoded += encoded
	b.work += work
	return ctx.Err()
}

// Size the private hex transport BEFORE allocating it. The raw cell hash alone
// never replaces exact SQLite typeof/BLOB byte comparison in the final query.
func wikiMetadataHexTransportBytes(raw int64) (int64, error) {
	if raw < 0 || raw > wikiMetadataRawLimit {
		return 0, &WikiMetadataReadBudgetError{}
	}
	encoded := raw * 2
	if encoded > wikiMetadataEncodedLimit {
		return 0, &WikiMetadataReadBudgetError{}
	}
	return encoded, nil
}
