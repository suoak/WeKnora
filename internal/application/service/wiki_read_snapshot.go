package service

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
)

// WithWikiInteractiveSnapshot is an optional INTERNAL read-operation adapter,
// not a new CRUD method or caller capability. Every dependency is preserved;
// only the explicitly scoped Wiki repository uses the read transaction. The
// callback must buffer values and emit no HTTP/MCP output before completion.
func (s *wikiPageService) WithWikiInteractiveSnapshot(ctx context.Context,
	read func(context.Context, interfaces.WikiPageService) error,
) error {
	return repository.WithWikiInteractiveSnapshot(ctx, s.repo,
		func(scoped context.Context, repo interfaces.WikiPageRepository, db *gorm.DB) error {
			if db.Name() != "sqlite" || !repository.WikiInteractiveReadActive(scoped) {
				return read(scoped, s)
			}
			work := &wikiPageService{
				repo: repo, chunkRepo: s.chunkRepo, kbService: s.kbService,
				kbShareService: s.kbShareService, taskPendingRepo: s.taskPendingRepo, redisClient: s.redisClient,
			}
			return read(scoped, work)
		})
}

// Override the embedded base adapter explicitly: returning its native clone
// would silently lose the shared-document authority wrapper. This constructs
// the exact wrapper and personal store over the SAME scoped transaction.
func (s *agentSharedWikiReader) WithWikiInteractiveSnapshot(ctx context.Context,
	read func(context.Context, interfaces.WikiPageService) error,
) error {
	return repository.WithWikiInteractiveSnapshot(ctx, s.service.repo,
		func(scoped context.Context, repo interfaces.WikiPageRepository, db *gorm.DB) error {
			if db.Name() != "sqlite" || !repository.WikiInteractiveReadActive(scoped) {
				return read(scoped, s)
			}
			base := &wikiPageService{
				repo: repo, chunkRepo: s.service.chunkRepo, kbService: s.service.kbService,
				kbShareService: s.service.kbShareService, taskPendingRepo: s.service.taskPendingRepo,
				redisClient: s.service.redisClient,
			}
			// A custom policy store cannot be silently replaced by a native
			// store. Only the known production composition can be cloned here.
			store, ok := s.store.(*repository.PersonalWikiStore)
			if !ok {
				return repository.ErrWikiMCPUnverified
			}
			// Re-enter through the actual store so the owner verifies its
			// original DB pool. Never silently replace a foreign policy store.
			return store.WithWikiInteractiveSnapshot(scoped, func(current context.Context, selected *repository.PersonalWikiStore) error {
				work := &agentSharedWikiReader{
					WikiPageService: base, service: base, store: selected,
				}
				return read(current, work)
			})
		})
}
