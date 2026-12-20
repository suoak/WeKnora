package repository

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
)

// Optional INTERNAL composition for the complete personal/shared read: the
// caller must buffer all values until this callback and owner finish. This is
// not wired to public routes here and grants no approved rows by itself.
func (s *PersonalWikiStore) WithWikiInteractiveSnapshot(ctx context.Context,
	read func(context.Context, *PersonalWikiStore) error,
) error {
	if s == nil || s.DB == nil || read == nil {
		return ErrWikiMCPUnverified
	}
	return WithWikiInteractiveSnapshot(ctx, NewWikiPageRepository(s.DB),
		func(scoped context.Context, _ interfaces.WikiPageRepository, db *gorm.DB) error {
			return read(scoped, &PersonalWikiStore{DB: db}) // DB is the complete current struct's only dependency
		})
}
