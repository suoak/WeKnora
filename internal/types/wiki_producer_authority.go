package types

import (
	"context"
	"reflect"

	"gorm.io/gorm"
)

// Producer identity is restrictive bookkeeping, never a read/write grant.
// Function-bearing task capabilities stay in their original immutable context
// and are re-executed by CheckWikiProducerTaskSource. Never compare function
// addresses or copy policy objects/mutexes to manufacture equality.
type WikiProducerAuthoritySnapshot struct {
	original context.Context
	identity WikiReadAuthoritySnapshot
}

type wikiProducerIdentityContext struct{ context.Context }

func (ctx wikiProducerIdentityContext) Value(key any) any {
	switch key.(type) {
	case exactDocumentScopeKey, ordinaryTaskReadKey:
		return nil // identity only; original capability checks remain mandatory
	default:
		return ctx.Context.Value(key)
	}
}

func CaptureWikiProducerAuthority(ctx context.Context, reader WikiReadGrantIdentityReader) (WikiProducerAuthoritySnapshot, error) {
	if ctx == nil || !reflect.ValueOf(ctx).Comparable() {
		return WikiProducerAuthoritySnapshot{}, ErrAssetNotVisible
	}
	identity, err := CaptureWikiReadAuthority(wikiProducerIdentityContext{ctx}, reader)
	if err != nil {
		return WikiProducerAuthoritySnapshot{}, err
	}
	return WikiProducerAuthoritySnapshot{original: ctx, identity: identity}, nil
}

func (s WikiProducerAuthoritySnapshot) MatchesOriginal(ctx context.Context) bool {
	return s.original != nil && ctx != nil && reflect.ValueOf(ctx).Comparable() && reflect.TypeOf(ctx) == reflect.TypeOf(s.original) &&
		ctx == s.original && s.identity.Matches(wikiProducerIdentityContext{ctx})
}

// Install a MORE restrictive page-only phase in one step. Exact document
// capabilities are checked on the original context before/after this phase;
// leaving them here would let their earlier source-guard priority authorize a
// raw document before the page guard could reject it. There is no standalone
// capability-stripping context API and raw-source denial cannot be overridden
// by the supplied server guard. This function is not a proof issuer.
func WithWikiProducerRestrictedPageReadGuard(ctx context.Context, kb, page string, guard WikiVerifiedReadGuard) context.Context {
	if ctx == nil || kb == "" || page == "" || guard == nil {
		return ctx // no partial restriction/scope installation on malformed server composition
	}
	return WithWikiVerifiedPageReadGuard(wikiProducerIdentityContext{ctx}, kb, []string{page},
		func(db *gorm.DB, knowledge, target string, row *WikiPage) error {
			if knowledge != "" || target != kb || page == "" || row != nil && row.ID != page || guard == nil {
				return ErrLegacySourceRestricted
			}
			return guard(db, knowledge, target, row)
		})
}

// Check the ORIGINAL source task capabilities, before installing a temporary
// page-only producer phase. It grants no whole-KB or sibling source permission.
func CheckWikiProducerTaskSource(db *gorm.DB, tenant uint64, id, kb string) error {
	if db == nil || db.Statement == nil || db.Statement.Context == nil || tenant == 0 || id == "" || kb == "" {
		return ErrAssetNotVisible
	}
	ctx := db.Statement.Context
	if err := ctx.Err(); err != nil {
		return err
	}
	if ctx.Value(exactDocumentScopeKey{}) != nil {
		scope, ok := ctx.Value(exactDocumentScopeKey{}).(ExactDocumentScope)
		if !ok || scope.TenantID != tenant {
			return ErrExactDocumentScope
		}
		if scoped, err := CheckExactDocumentRead(ctx, id, kb); !scoped || err != nil {
			if err != nil {
				return err
			}
			return ErrExactDocumentScope
		}
	}
	if ctx.Value(ordinaryTaskReadKey{}) != nil {
		scope, ok := ctx.Value(ordinaryTaskReadKey{}).(ordinaryTaskRead)
		if !ok || scope.tenant != tenant {
			return ErrLegacySourceRestricted
		}
		if scoped, err := checkOrdinaryTaskDocumentRead(db, id, kb); !scoped || err != nil {
			if err != nil {
				return err
			}
			return ErrLegacySourceRestricted
		}
	}
	return nil
}
