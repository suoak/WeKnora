package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"sync/atomic"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Only beginWikiDocumentGeneration constructs this transaction-local capture.
// No public read, ordinary preserving generation or metadata issuer consumes it.
type wikiSelectedCapture struct {
	db          *gorm.DB
	proof       *wikiGenerationProof
	authority   types.WikiProducerAuthoritySnapshot
	admitted    map[string]*wikiSelectedAdmission
	folders     map[string]*wikiSelectedFolderAdmission
	start       wikiMCPEpoch
	initialized bool
}

type wikiSelectedAdmission struct {
	page                           *types.WikiPage
	physical, sealDigest, goDigest string
	ids                            map[string]bool
	fresh                          *wikiGenerationProof
}

func newWikiSelectedCapture(db *gorm.DB, proof *wikiGenerationProof) (*wikiSelectedCapture, error) {
	if db == nil || db.Statement == nil || db.Statement.Context == nil {
		return nil, ErrWikiMCPUnverified
	}
	ctx := db.Statement.Context
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if proof == nil || proof.Tenant == 0 || proof.KB == "" || proof.SelectedSources == nil {
		return nil, ErrWikiMCPUnverified
	}
	clean := db.Session(&gorm.Session{NewDB: true, Context: ctx, Initialized: true}).Session(&gorm.Session{})
	start, err := readWikiMCPEpoch(clean, proof.KB)
	if err != nil {
		return nil, err
	}
	return &wikiSelectedCapture{
		db: clean, proof: proof,
		admitted: map[string]*wikiSelectedAdmission{}, folders: map[string]*wikiSelectedFolderAdmission{}, start: start,
	}, nil
}

func (c *wikiSelectedCapture) enter() error {
	ctx := c.db.Statement.Context
	if c.initialized {
		if !c.authority.MatchesOriginal(ctx) {
			return types.ErrLegacySourceRestricted
		}
		return nil
	}
	if local, _ := ctx.Value(wikiLocalPublishedReadKey{}).(bool); local {
		return ErrWikiMCPUnverified
	}
	tenant, _ := types.TenantIDFromContext(ctx)
	caller := types.CallerFromContext(ctx)
	if tenant == 0 && caller.TenantID == 0 || tenant != 0 && tenant != c.proof.Tenant ||
		caller.TenantID != 0 && caller.TenantID != c.proof.Tenant {
		return types.ErrLegacySourceRestricted
	}
	authority, err := types.CaptureWikiProducerAuthority(ctx, access.WikiReadIdentity)
	if err != nil {
		return err
	}
	c.authority, c.initialized = authority, true
	return nil
}

func wikiSelectedSealSources(raw string) (map[string]bool, error) {
	if len(raw) == 0 || len(raw) > 256<<10 || !utf8.ValidString(raw) {
		return nil, ErrWikiMCPUnverified
	}
	decoder := json.NewDecoder(bytes.NewBufferString(raw))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return nil, ErrWikiMCPUnverified
	}
	ids := map[string]bool{}
	for decoder.More() {
		key, err := decoder.Token()
		id, ok := key.(string)
		if err != nil || !ok || id == "" || len(id) > 36 || ids[id] || len(ids) >= 2048 {
			return nil, ErrWikiMCPUnverified
		}
		var version string
		if decoder.Decode(&version) != nil || len(version) != 64 {
			return nil, ErrWikiMCPUnverified
		}
		for _, c := range version {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return nil, ErrWikiMCPUnverified
			}
		}
		ids[id] = true
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim('}') || len(ids) == 0 {
		return nil, ErrWikiMCPUnverified
	}
	var trailing any
	if !errors.Is(decoder.Decode(&trailing), io.EOF) {
		return nil, ErrWikiMCPUnverified
	}
	return ids, nil
}

func wikiSelectedSubsetEqual(captured, fresh *wikiGenerationProof, ids map[string]bool) bool {
	if captured == nil || fresh == nil || len(ids) == 0 || len(ids) > 2048 || captured.Tenant != fresh.Tenant || captured.KB != fresh.KB || len(fresh.Sources) != len(ids) {
		return false
	}
	for _, values := range []map[string]string{fresh.SourceAliases, fresh.Epochs, fresh.InputStamps} {
		for id := range values {
			if !ids[id] {
				return false
			}
		}
	}
	for id := range ids {
		if !captured.SelectedSources[id] || captured.Sources[id] == "" || captured.Sources[id] != fresh.Sources[id] ||
			captured.Epochs[id] == "" || captured.Epochs[id] != fresh.Epochs[id] ||
			captured.InputStamps[id] == "" || captured.InputStamps[id] != fresh.InputStamps[id] {
			return false
		}
		oldAlias, oldPresent := captured.SourceAliases[id]
		alias, present := fresh.SourceAliases[id]
		if oldPresent != present || oldAlias != alias {
			return false
		}
	}
	return true
}

func (c *wikiSelectedCapture) currentSources(page *types.WikiPage, ids map[string]bool) (*wikiGenerationProof, error) {
	ctx := c.db.Statement.Context
	if !c.authority.MatchesOriginal(ctx) || page.TenantID != c.proof.Tenant || page.KnowledgeBaseID != c.proof.KB {
		return nil, types.ErrLegacySourceRestricted
	}
	if local, _ := ctx.Value(wikiLocalPublishedReadKey{}).(bool); local {
		return nil, ErrWikiMCPUnverified
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := types.CheckPrivateKBRead(c.db, "", c.proof.KB); err != nil {
		return nil, err
	}
	for _, id := range wikiSelectionIDs(ids) {
		if !c.proof.SelectedSources[id] {
			return nil, types.ErrLegacySourceRestricted
		}
		var tenant uint64
		if err := c.db.Raw("SELECT tenant_id FROM knowledges WHERE id=? AND knowledge_base_id=? AND deleted_at IS NULL",
			id, c.proof.KB).Scan(&tenant).Error; err != nil {
			return nil, err
		}
		if tenant != c.proof.Tenant {
			return nil, types.ErrLegacySourceRestricted
		}
		if err := types.CheckPrivateKBRead(c.db, id, c.proof.KB); err != nil {
			return nil, err
		}
		if err := types.CheckWikiProducerTaskSource(c.db, tenant, id, c.proof.KB); err != nil {
			return nil, err
		}
		if err := types.CheckAssetDocumentRead(c.db, id, c.proof.KB); err != nil {
			return nil, err
		}
	}
	// Original context, parsed=nil, NO previous-proof cache and NO serving-mode
	// switch. This re-executes the existing selected producer publication proof.
	fresh, err := wikiDependenciesSelected(c.db, c.proof.KB, nil, ids)
	if err != nil {
		return nil, err
	}
	if !wikiSelectedSubsetEqual(c.proof, fresh, ids) {
		return nil, ErrWikiMCPInputsChanged
	}
	return fresh, nil
}

func (c *wikiSelectedCapture) verify(page *types.WikiPage, allowed map[string]bool) error {
	// Leave ordinary successes, manual proofs and unrelated error semantics on
	// their existing path. Only the private selected capture's source-fallback
	// denial is reconsidered through a stronger complete current proof.
	originalErr := verifyWikiProof(c.db, page, c.proof, false, allowed)
	if originalErr == nil || !errors.Is(originalErr, types.ErrAssetNotVisible) && !errors.Is(originalErr, types.ErrLegacySourceRestricted) {
		return originalErr
	}
	if page == nil || page.ID == "" || page.DeletedAt.Valid || page.TenantID != c.proof.Tenant || page.KnowledgeBaseID != c.proof.KB {
		return originalErr
	}
	if err := c.enter(); err != nil {
		return err
	}
	var seal WikiMCPProvenance
	if err := c.db.Where("page_id=? AND tenant_id=? AND knowledge_base_id=?", page.ID, c.proof.Tenant,
		c.proof.KB).Take(&seal).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return wikiVerificationError("missing_provenance")
		}
		return err
	}
	if isWikiManualSeal(&seal) {
		return originalErr
	}
	ids, err := wikiSelectedSealSources(seal.SourceVersions)
	if err != nil {
		return err
	}
	if err := verifyWikiSeal(page, c.proof, &seal, allowed, true); err != nil {
		return err
	}
	fresh, err := c.currentSources(page, ids)
	if err != nil {
		return err
	}
	// A settled affected generated row needs a NEW synchronous metadata proof
	// here too. The earlier repair decision returned no selected capability.
	// This substitutes only its otherwise-circular metadata/page-asset re-entry;
	// ordinary successes, unaffected/manual rows and unresolved holds keep their
	// existing admission behavior and the complete source verifier remains below.
	metadataAdmission := false
	if page.LastEditSource == types.WikiEditSourcePipeline && page.LastEditorID == "" {
		affected, err := types.WikiAssetMetadataAffected(c.db, page)
		if err != nil {
			return err
		}
		if affected {
			var unresolved int64
			if err := c.db.Raw("SELECT count(*) FROM knowledge_asset_wiki_holds WHERE tenant_id=? AND page_id=? AND resolved_at IS NULL", page.TenantID, page.ID).Scan(&unresolved).Error; err != nil {
				return err
			}
			if unresolved != 0 {
				return originalErr
			}
			owner := newNativeWikiGenerationMetadataOwner(c, page)
			if err := checkSettledGeneratedWikiMetadata(c.db, page, owner); err != nil {
				return err
			}
			metadataAdmission = true
		}
	}
	physical, err := types.WikiAssetMetadataPhysicalDigest(c.db, "page", page.ID, page.TenantID, page.KnowledgeBaseID)
	if err != nil {
		return err
	}
	epoch, err := readWikiMCPEpoch(c.db, c.proof.KB)
	if err != nil {
		return err
	}
	expected, err := types.WikiAssetMetadataGoDigest(page)
	if err != nil {
		return err
	}
	var current []*types.WikiPage
	if err := c.db.Raw("SELECT * FROM wiki_pages WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL LIMIT 2",
		page.ID, page.TenantID, page.KnowledgeBaseID).Scan(&current).Error; err != nil {
		return err
	}
	if len(current) != 1 {
		return ErrWikiMCPInputsChanged
	}
	currentDigest, err := types.WikiAssetMetadataGoDigest(current[0])
	if err != nil {
		return err
	}
	if currentDigest != expected {
		return ErrWikiMCPInputsChanged
	}
	var active atomic.Bool
	active.Store(true)
	var phased context.Context
	guard := func(db *gorm.DB, knowledge, kb string, row *types.WikiPage) error {
		if !active.Load() || db == nil || db.Statement == nil || db.Statement.Context != phased ||
			!wikiSamePool(db.Statement.ConnPool, c.db.Statement.ConnPool) || knowledge != "" || kb != c.proof.KB ||
			!c.authority.MatchesOriginal(c.db.Statement.Context) {
			return types.ErrLegacySourceRestricted
		}
		if err := db.Statement.Context.Err(); err != nil {
			return err
		}
		if row != nil {
			digest, err := types.WikiAssetMetadataGoDigest(row)
			if err != nil || row.ID != page.ID || digest != expected {
				return ErrWikiMCPInputsChanged
			}
		}
		return nil
	}
	phased = types.WithWikiProducerRestrictedPageReadGuard(c.db.Statement.Context, c.proof.KB, page.ID, guard)
	if metadataAdmission {
		active.Store(false)
		// Row/hold/private/lifecycle/metadata and independent parents were just
		// proved in the synchronous compositor. Retain the ordinary full source
		// verifier, including non-index nonempty refs, on ORIGINAL authority.
		if c.db.Name() == "postgres" {
			err = verifyWikiSourceProofWithSealReader(c.db, page, fresh, false, allowed, readPGBrowserCandidateSeal)
		} else {
			err = verifyWikiSourceProof(c.db, page, fresh, false, allowed)
		}
	} else {
		err = func() error {
			defer active.Store(false) // before ANY original-context revalidation, including panic
			return verifyWikiProof(c.db.WithContext(phased), page, fresh, false, allowed)
		}()
	}
	if err != nil {
		return err
	}
	admitted := &wikiSelectedAdmission{page: page, physical: physical, sealDigest: wikiDigest(seal), goDigest: expected, ids: ids, fresh: fresh}
	if err := c.recheck(admitted); err != nil {
		return err
	}
	after, err := readWikiMCPEpoch(c.db, c.proof.KB)
	if err != nil {
		return err
	}
	if after != epoch {
		return ErrWikiMCPInputsChanged
	}
	c.admitted[page.ID] = admitted
	return nil
}

func (c *wikiSelectedCapture) recheck(a *wikiSelectedAdmission) error {
	// ORIGINAL context: no phase survives into a source/current-row check.
	goDigest, err := types.WikiAssetMetadataGoDigest(a.page)
	if err != nil {
		return err
	}
	if goDigest != a.goDigest {
		return ErrWikiMCPInputsChanged
	}
	physical, err := types.WikiAssetMetadataPhysicalDigest(c.db, "page", a.page.ID, c.proof.Tenant, c.proof.KB)
	if err != nil {
		return err
	}
	if physical != a.physical {
		return ErrWikiMCPInputsChanged
	}
	var seal WikiMCPProvenance
	if err := c.db.Where("page_id=? AND tenant_id=? AND knowledge_base_id=?", a.page.ID,
		c.proof.Tenant, c.proof.KB).Take(&seal).Error; err != nil {
		return err
	}
	if wikiDigest(seal) != a.sealDigest {
		return ErrWikiMCPInputsChanged
	}
	if a.page.LastEditSource == types.WikiEditSourcePipeline && a.page.LastEditorID == "" {
		affected, err := types.WikiAssetMetadataAffected(c.db, a.page)
		if err != nil {
			return err
		}
		if affected {
			owner := newNativeWikiGenerationMetadataOwner(c, a.page)
			if err := checkSettledGeneratedWikiMetadata(c.db, a.page, owner); err != nil {
				return err
			}
		}
	}
	if err := types.CheckAssetObservedVersions(c.db); err != nil {
		return err
	}
	fresh, err := c.currentSources(a.page, a.ids)
	if err != nil {
		return err
	}
	if !wikiSelectedSubsetEqual(a.fresh, fresh, a.ids) {
		return ErrWikiMCPInputsChanged
	}
	return nil
}

func (c *wikiSelectedCapture) beforeIsolation() error {
	current, err := readWikiMCPEpoch(c.db, c.proof.KB)
	if err != nil {
		return err
	}
	if current != c.start {
		return ErrWikiMCPInputsChanged
	}
	return nil
}

func (c *wikiSelectedCapture) afterIsolation() error {
	current, err := readWikiMCPEpoch(c.db, c.proof.KB)
	if err != nil {
		return err
	}
	if current.Generation != c.start.Generation+1 || len(current.Incarnation) != 32 ||
		c.start.Incarnation != "" && current.Incarnation != c.start.Incarnation {
		return ErrWikiMCPInputsChanged
	}
	c.start = current // one explicitly owned physical isolation UPDATE, never external drift
	return nil
}

func (c *wikiSelectedCapture) finish() error {
	ids := make([]string, 0, len(c.admitted))
	for id := range c.admitted {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err := c.recheck(c.admitted[id]); err != nil {
			return err
		}
	}
	keys := make([]string, 0, len(c.folders))
	for key := range c.folders {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if err := c.recheckFolders(c.folders[key]); err != nil {
			return err
		}
	}
	current, err := readWikiMCPEpoch(c.db, c.proof.KB)
	if err != nil {
		return err
	}
	if current != c.start {
		return ErrWikiMCPInputsChanged
	}
	return nil
}
