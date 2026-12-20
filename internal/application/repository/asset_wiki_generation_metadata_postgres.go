package repository

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// PG-only one-use bookkeeping. The transport counter covers newly added page,
// seal and proof-map transport, not all allocations of existing dependencies.
type wikiPGGenerationOwnerState struct {
	capture                     *wikiSelectedCapture
	proof                       *wikiGenerationProof
	original, entry             context.Context
	pool, configPool            gorm.ConnPool
	tenant                      uint64
	kb, id, digest, proofDigest string
	version                     int
	start                       wikiMCPEpoch
	step                        int
	budget                      *pgBrowserCandidateBudget
	path                        map[string]bool
	bindErr                     error
}

func newNativeWikiGenerationMetadataOwner(c *wikiSelectedCapture, page *types.WikiPage) *nativeWikiGenerationMetadataOwner {
	o := &nativeWikiGenerationMetadataOwner{capture: c, root: page}
	o.self = o
	if c == nil || c.db == nil || c.db.Config == nil || c.db.Dialector == nil || c.db.Name() != "postgres" {
		return o
	}
	s := &wikiPGGenerationOwnerState{capture: c, proof: c.proof, budget: &pgBrowserCandidateBudget{remaining: pgBrowserCandidateRawLimit}, path: map[string]bool{}}
	o.pg = s
	if c.db.Statement == nil || c.db.Statement.Context == nil || c.proof == nil || page == nil {
		s.bindErr = types.ErrAssetNotVisible
		return o
	}
	s.original = c.db.Statement.Context
	s.entry = s.original
	s.pool = c.db.Statement.ConnPool
	s.configPool = c.db.Config.ConnPool
	s.tenant = page.TenantID
	s.kb = page.KnowledgeBaseID
	s.id = page.ID
	s.version = page.Version
	s.start = c.start
	s.digest, s.bindErr = types.WikiAssetMetadataGoDigest(page)
	s.proofDigest = wikiDigest(c.proof)
	return o
}

func (o *nativeWikiGenerationMetadataOwner) pgIdentity(db *gorm.DB, page *types.WikiPage) error {
	if o == nil || o.self != o || o.pg == nil || o.capture == nil || o.root == nil || db == nil || db.Config == nil ||
		db.Dialector == nil || db.Name() != "postgres" || db.Statement == nil || db.Statement.Context == nil || page == nil {
		return types.ErrAssetNotVisible
	}
	s := o.pg
	c := o.capture
	if s.bindErr != nil {
		return s.bindErr
	}
	if c != s.capture || c.proof != s.proof || c.db == nil || c.db.Config == nil || c.db.Statement == nil ||
		c.db.Statement.Context != s.original || s.original == nil || s.entry == nil ||
		!wikiSamePool(s.pool, db.Statement.ConnPool) || !wikiSamePool(s.configPool, db.Config.ConnPool) ||
		!wikiSamePool(s.pool, c.db.Statement.ConnPool) || !wikiSamePool(s.configPool, c.db.Config.ConnPool) ||
		page.ID != s.id || page.TenantID != s.tenant || page.KnowledgeBaseID != s.kb || page.Version != s.version ||
		page.ID == "" || len(page.ID) > 36 || page.KnowledgeBaseID == "" || len(page.KnowledgeBaseID) > 36 || page.DeletedAt.Valid ||
		page.LastEditSource != types.WikiEditSourcePipeline || page.LastEditorID != "" ||
		page.TenantID != c.proof.Tenant || page.KnowledgeBaseID != c.proof.KB || c.start != s.start ||
		wikiDigest(c.proof) != s.proofDigest || s.budget == nil || s.path == nil {
		return types.ErrAssetNotVisible
	}
	if err := s.original.Err(); err != nil {
		return err
	}
	if err := db.Statement.Context.Err(); err != nil {
		return err
	}
	if _, ok := db.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return types.ErrAssetNotVisible
	}
	digest, err := types.WikiAssetMetadataGoDigest(page)
	if err != nil {
		return err
	}
	rootDigest, err := types.WikiAssetMetadataGoDigest(o.root)
	if err != nil {
		return err
	}
	if digest != s.digest || rootDigest != s.digest {
		return types.ErrAssetNotVisible
	}
	if len(page.SourceRefs) == 0 && page.PageType != types.WikiPageTypeIndex {
		return ErrWikiMCPUnverified
	}
	if c.initialized && !c.authority.MatchesOriginal(s.original) {
		return types.ErrAssetNotVisible
	}
	return nil
}

func checkPGSettledGeneratedWikiMetadata(tx *gorm.DB, page *types.WikiPage, o *nativeWikiGenerationMetadataOwner) error {
	if err := o.pgIdentity(tx, page); err != nil {
		return err
	}
	if tx.Error != nil {
		return tx.Error
	}
	if tx.Statement.Context != o.pg.entry {
		return types.ErrAssetNotVisible
	}
	if !o.started.CompareAndSwap(false, true) {
		return types.ErrAssetNotVisible
	}
	o.active.Store(true)
	defer func() {
		o.active.Store(false)
		o.pg.original = nil
		o.pg.entry = nil
		o.pg.capture = nil
		o.pg.proof = nil
		o.pg.pool = nil
		o.pg.configPool = nil
		o.capture = nil
		o.root = nil
	}()
	if err := o.capture.enter(); err != nil {
		return err
	}
	return types.VerifyWikiGenerationMetadata(tx, tx, page, o)
}

func (o *nativeWikiGenerationMetadataOwner) revalidatePGGenerationMetadata(db *gorm.DB, page *types.WikiPage, versions map[string]string) (result error) {
	if err := o.pgIdentity(db, page); err != nil {
		return err
	}
	if !o.started.Load() || !o.active.Load() {
		return types.ErrAssetNotVisible
	}
	s := o.pg
	if s.step > 3 {
		return types.ErrAssetNotVisible
	}
	step := s.step
	if step == 0 {
		if db.Statement.Context != s.entry || versions != nil {
			return types.ErrAssetNotVisible
		}
		s.step++
		return nil // deny-only binding before the compositor performs any SQL
	}
	if _, ok := db.Statement.Context.Deadline(); !ok {
		return types.ErrAssetNotVisible
	}
	s.step++
	workCtx := db.Statement.Context
	defer func() {
		if err := workCtx.Err(); err != nil {
			if result == nil || wikiGenerationMetadataCancellationOnly(result) {
				result = err
			} else if !errors.Is(result, err) {
				result = errors.Join(result, err)
			}
		}
	}()
	source, cleanup, err := o.pgSource(db)
	if err != nil {
		return err
	}
	defer cleanup()
	fresh, seal, err := o.pgCurrentProof(source, page, versions)
	if err != nil {
		return err
	}
	if step == 2 {
		if len(s.path) >= 64 || s.path[page.ID] {
			return types.ErrAssetNotVisible
		}
		s.path[page.ID] = true
		defer delete(s.path, page.ID)
		if err := verifyWikiProofWithSealReader(db, page, fresh, false, nil, o.readPGGenerationSeal); err != nil {
			return err
		}
		if page.ParentSlug != "" {
			parent, err := loadPGBrowserCandidatePage(source, s.tenant, s.kb, "slug", page.ParentSlug, 0, s.budget)
			if err != nil {
				return err
			}
			if parent.ID == page.ID || s.path[parent.ID] {
				return types.ErrAssetNotVisible
			}
			// Each actual persisted parent gets a NEW fixed owner and complete proof.
			// Only the known ORIGINAL-authority derivative supplies its earlier deadline.
			child := newNativeWikiGenerationMetadataOwner(o.capture, parent)
			child.pg.entry = source.Statement.Context
			child.pg.budget = s.budget
			child.pg.path = s.path
			if err := checkPGSettledGeneratedWikiMetadata(source, parent, child); err != nil {
				return err
			}
		}
		// Re-run actual source content/epoch/row/seal after all independent parents.
		_, after, err := o.pgCurrentProof(source, page, versions)
		if err != nil {
			return err
		}
		if *after != *seal {
			return ErrWikiMCPInputsChanged
		}
	}
	return workCtx.Err()
}

// Source values always derive from the real capture, never from a page phase.
func (o *nativeWikiGenerationMetadataOwner) pgSource(work *gorm.DB) (*gorm.DB, func(), error) {
	deadline, ok := work.Statement.Context.Deadline()
	if !ok {
		return nil, nil, types.ErrAssetNotVisible
	}
	ctx, cancel := context.WithDeadline(o.pg.original, deadline)
	stop := context.AfterFunc(work.Statement.Context, cancel)
	cleanup := func() { stop(); cancel() }
	source := o.capture.db.Session(&gorm.Session{NewDB: true, Context: ctx, Initialized: true}).Session(&gorm.Session{})
	return source, cleanup, nil
}

func (o *nativeWikiGenerationMetadataOwner) pgReserve(bytes int64) error {
	if bytes < 0 || bytes > o.pg.budget.remaining {
		return &types.WikiMetadataReadBudgetError{}
	}
	o.pg.budget.remaining -= bytes
	return nil
}

// Header reservation and exact-length hydration bind every fresh read; no
// source_versions growth between the header and Take can exceed its charge.
func (o *nativeWikiGenerationMetadataOwner) readPGGenerationSeal(db *gorm.DB, page *types.WikiPage) (*WikiMCPProvenance, error) {
	if err := o.pgReserve(1024); err != nil {
		return nil, err
	}
	var headers []struct{ Bytes int64 }
	if err := db.Raw(`SELECT octet_length(source_versions) AS bytes FROM wiki_mcp_provenance
 WHERE page_id=? AND tenant_id=? AND knowledge_base_id=? AND octet_length(source_versions) BETWEEN 1 AND 262144
 AND octet_length(page_sha256)=64 AND octet_length(dependency_sha256)=64 LIMIT 2`, page.ID, page.TenantID, page.KnowledgeBaseID).Scan(&headers).Error; err != nil {
		return nil, err
	}
	if len(headers) != 1 {
		return nil, ErrWikiMCPUnverified
	}
	if err := o.pgReserve(headers[0].Bytes*8 + 1024); err != nil {
		return nil, err
	}
	var seal WikiMCPProvenance
	err := db.Where(`page_id=? AND tenant_id=? AND knowledge_base_id=? AND octet_length(source_versions)=?
 AND octet_length(page_sha256)=64 AND octet_length(dependency_sha256)=64`, page.ID, page.TenantID, page.KnowledgeBaseID, headers[0].Bytes).Take(&seal).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrWikiMCPUnverified
	}
	if err != nil {
		return nil, err
	}
	if _, err := wikiMetadataSealVersions(seal.SourceVersions); err != nil {
		return nil, err
	}
	return &seal, nil
}

func (o *nativeWikiGenerationMetadataOwner) pgCurrentProof(source *gorm.DB, page *types.WikiPage, versions map[string]string) (*wikiGenerationProof, *WikiMCPProvenance, error) {
	c := o.capture
	s := o.pg
	current, err := loadPGBrowserCandidatePage(source, s.tenant, s.kb, "id", s.id, s.version, s.budget)
	if err != nil {
		return nil, nil, err
	}
	digest, err := types.WikiAssetMetadataGoDigest(current)
	if err != nil {
		return nil, nil, err
	}
	if digest != s.digest {
		return nil, nil, ErrWikiMCPInputsChanged
	}
	seal, err := o.readPGGenerationSeal(source, page)
	if err != nil {
		return nil, nil, err
	}
	if isWikiManualSeal(seal) {
		return nil, nil, types.ErrAssetNotVisible
	}
	actual, err := wikiMetadataSealVersions(seal.SourceVersions)
	if err != nil {
		return nil, nil, err
	}
	if versions != nil {
		if len(versions) != len(actual) {
			return nil, nil, types.ErrAssetNotVisible
		}
		for id, v := range actual {
			if versions[id] != v {
				return nil, nil, types.ErrAssetNotVisible
			}
		}
	}
	ids, err := wikiSelectedSealSources(seal.SourceVersions)
	if err != nil {
		return nil, nil, err
	}
	if err := o.pgReserve(wikiGenerationMetadataProofBytes(c.proof)); err != nil {
		return nil, nil, err
	}
	authority, err := types.CaptureWikiProducerAuthority(source.Statement.Context, access.WikiReadIdentity)
	if err != nil {
		return nil, nil, err
	}
	bounded := &wikiSelectedCapture{db: source, proof: c.proof, authority: authority, initialized: true, start: c.start}
	fresh, err := bounded.currentSources(page, ids)
	if err != nil {
		return nil, nil, err
	}
	if len(fresh.Sources) != len(actual) {
		return nil, nil, ErrWikiMCPInputsChanged
	}
	for id, v := range actual {
		if fresh.Sources[id] != v {
			return nil, nil, ErrWikiMCPInputsChanged
		}
	}
	if err := verifyWikiSeal(page, fresh, seal, ids, true); err != nil {
		return nil, nil, err
	}
	if err := types.CheckAssetObservedVersions(source); err != nil {
		return nil, nil, err
	}
	epoch, err := readWikiMCPEpoch(source, c.proof.KB)
	if err != nil {
		return nil, nil, err
	}
	if epoch != s.start || !c.authority.MatchesOriginal(s.original) || wikiDigest(c.proof) != s.proofDigest {
		return nil, nil, ErrWikiMCPInputsChanged
	}
	return fresh, seal, source.Statement.Context.Err()
}
