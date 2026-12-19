package types

import (
	"context"
	"sync"

	"gorm.io/gorm"
)

const legacyReadScopeContextKey ContextKey = "feishu_legacy_read_scope"

type (
	legacyReadScope struct {
		mu                         sync.Mutex
		nativeConflicts            map[nativeDefaultLegacyBindingKey]nativeDefaultLegacyConflict
		nativeObserver             *nativeNMarker
		nativeBindings             map[nativeDefaultLegacyBindingKey]NativeWikiNamespaceNBinding
		nativeVersion, nativeEpoch uint64
		nativeTracked              bool
		nativeReservation          *NativeDefaultLegacyObservationBinding
		kb                         map[string]bool
		metadata                   map[string]bool
		handoffs                   map[string]string
		documents                  map[string]string
		assetVersions              map[string]assetReadVersion
		wikiMetadata               map[string]wikiMetadataObservation
		assetConflict              bool
		excluded                   bool
	}
)

func RecordLegacyReadExclusion(ctx context.Context) {
	started, binding, _ := beginNativeNObservation(ctx, NativeWikiNamespaceNExclusionRecord, NativeWikiNamespaceNBinding{})
	if started {
		defer finishNativeNObservation(ctx, NativeWikiNamespaceNExclusionRecord, binding)
	}
	if scope, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope); ok && scope != nil {
		scope.mu.Lock()
		if !scope.excluded {
			scope.nativeMutationLocked()
		}
		scope.excluded = true
		scope.nativeFailureLocked()
		scope.mu.Unlock()
	}
}

func LegacyReadPartial(ctx context.Context) bool {
	if scope, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope); ok {
		scope.mu.Lock()
		defer scope.mu.Unlock()
		return scope.excluded
	}
	return false
}

// DiscardLegacyReadAttempt is used only after a read-only MCP attempt's entire
// response has been discarded, before restarting authorization from scratch.
// Keep the shared scope object so the final HTTP writer validates the new
// attempt's reads; retain the partial warning. It confers no read authority.
func DiscardLegacyReadAttempt(ctx context.Context) {
	if scope, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope); ok {
		scope.mu.Lock()
		if scope.nativeReservation != nil || scope.nativeObserver != nil {
			scope.excluded = true
			scope.assetConflict = true
			scope.nativeFailureLocked()
			scope.mu.Unlock()
			return
		}
		scope.nativeMutationLocked()
		scope.nativeFailureLocked()
		scope.kb = map[string]bool{}
		scope.metadata = map[string]bool{}
		scope.handoffs = map[string]string{}
		scope.documents = map[string]string{}
		scope.assetVersions = map[string]assetReadVersion{}
		scope.wikiMetadata = map[string]wikiMetadataObservation{}
		scope.nativeBindings = map[nativeDefaultLegacyBindingKey]NativeWikiNamespaceNBinding{}
		scope.assetConflict = false
		scope.excluded = true
		scope.mu.Unlock()
	}
}

// Per-request provenance only, not another permission store or grant. IDs are
// recorded by actual server-side resource reads, never by identity headers.
func WithLegacyReadScope(ctx context.Context) context.Context {
	s := &legacyReadScope{kb: map[string]bool{}}
	ctx = context.WithValue(ctx, legacyReadScopeContextKey, s)
	if m, _ := ctx.Value(nativeNContextKey{}).(*nativeNMarker); m != nil && m.d1Released != nil {
		copy := *m
		copy.legacy = s
		ctx = context.WithValue(ctx, nativeNContextKey{}, &copy)
	}
	return ctx
}

func recordLegacyRead(ctx context.Context, kb string) {
	started, binding, recordErr := beginNativeNObservation(ctx, NativeWikiNamespaceNKBRecord, NativeWikiNamespaceNBinding{KB: kb})
	if recordErr != nil {
		return
	}
	if started {
		defer finishNativeNObservation(ctx, NativeWikiNamespaceNKBRecord, binding)
	}

	if scope, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope); ok && kb != "" {
		scope.mu.Lock()
		if !scope.kb[kb] {
			scope.nativeMutationLocked()
		}
		scope.kb[kb] = true
		scope.mu.Unlock()
	}
}

// Workspace metadata availability cannot authorize a document after its source
// or resource is revoked before the response is written.
func recordLegacyDocumentRead(ctx context.Context, id, kb string) {
	started, binding, recordErr := beginNativeNObservation(ctx, NativeWikiNamespaceNDocumentRecord, NativeWikiNamespaceNBinding{ID: id, KB: kb})
	if recordErr != nil {
		return
	}
	if started {
		defer finishNativeNObservation(ctx, NativeWikiNamespaceNDocumentRecord, binding)
	}

	if scope, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope); ok && id != "" {
		scope.mu.Lock()
		defer scope.mu.Unlock()
		if scope.documents == nil {
			scope.documents = map[string]string{}
		}
		if old, exists := scope.documents[id]; exists && old != kb && (scope.nativeTracked || scope.nativeReservation != nil) {
			scope.nativeStringConflictLocked(NativeWikiNamespaceNDocumentRecord, id, old, kb)
			return
		}
		if _, exists := scope.documents[id]; !exists {
			scope.nativeMutationLocked()
		}
		scope.documents[id] = kb
	}
}

func recordSourceHandoffRead(ctx context.Context, id, kb string) {
	started, binding, recordErr := beginNativeNObservation(ctx, NativeWikiNamespaceNHandoffRecord, NativeWikiNamespaceNBinding{ID: id, KB: kb})
	if recordErr != nil {
		return
	}
	if started {
		defer finishNativeNObservation(ctx, NativeWikiNamespaceNHandoffRecord, binding)
	}

	if scope, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope); ok {
		scope.mu.Lock()
		defer scope.mu.Unlock()
		if scope.handoffs == nil {
			scope.handoffs = map[string]string{}
		}
		if old, exists := scope.handoffs[id]; exists && old != kb && (scope.nativeTracked || scope.nativeReservation != nil) {
			scope.nativeStringConflictLocked(NativeWikiNamespaceNHandoffRecord, id, old, kb)
			return
		}
		if _, exists := scope.handoffs[id]; !exists {
			scope.nativeMutationLocked()
		}
		scope.handoffs[id] = kb
	}
}

// Metadata still needs a final private-owner check, but carries no source body.
func recordPrivateMetadataRead(ctx context.Context, kb string) {
	started, binding, recordErr := beginNativeNObservation(ctx, NativeWikiNamespaceNPrivateRecord, NativeWikiNamespaceNBinding{KB: kb})
	if recordErr != nil {
		return
	}
	if started {
		defer finishNativeNObservation(ctx, NativeWikiNamespaceNPrivateRecord, binding)
	}

	if scope, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope); ok && kb != "" {
		scope.mu.Lock()
		defer scope.mu.Unlock()
		if scope.metadata == nil {
			scope.metadata = map[string]bool{}
		}
		if !scope.metadata[kb] {
			scope.nativeMutationLocked()
		}
		scope.metadata[kb] = true
	}
}

// MergeLegacyReadScope retains only a successful catalog lookup's provenance.
// A rejected lookup's contents are discarded before a metadata-only retry.
func MergeLegacyReadScope(dst, src context.Context) {
	from, ok := src.Value(legacyReadScopeContextKey).(*legacyReadScope)
	to, target := dst.Value(legacyReadScopeContextKey).(*legacyReadScope)
	if !ok || !target || from == nil || to == nil || from == to {
		return
	}
	from.mu.Lock()
	snapshot := from.nativeDefaultDataLocked()
	conflict, excluded := from.assetConflict, from.excluded
	from.mu.Unlock()
	// Snapshot source first: no two Legacy mutexes, and never Legacy -> Web.
	to.mu.Lock()
	defer to.mu.Unlock()
	if to.kb == nil {
		to.kb = map[string]bool{}
	}
	if to.metadata == nil {
		to.metadata = map[string]bool{}
	}
	if to.documents == nil {
		to.documents = map[string]string{}
	}
	if to.handoffs == nil {
		to.handoffs = map[string]string{}
	}
	if to.assetVersions == nil {
		to.assetVersions = map[string]assetReadVersion{}
	}
	if to.wikiMetadata == nil {
		to.wikiMetadata = map[string]wikiMetadataObservation{}
	}
	for key, value := range snapshot.kb {
		if !to.kb[key] {
			to.nativeMutationLocked()
		}
		to.kb[key] = value
	}
	for key, value := range snapshot.metadata {
		if !to.metadata[key] {
			to.nativeMutationLocked()
		}
		to.metadata[key] = value
	}
	for key, value := range snapshot.documents {
		old, exists := to.documents[key]
		if exists && old != value && (to.nativeTracked || to.nativeReservation != nil) {
			to.nativeStringConflictLocked(NativeWikiNamespaceNDocumentRecord, key, old, value)
			continue
		}
		if !exists || old != value {
			to.nativeMutationLocked()
		}
		to.documents[key] = value
	}
	for key, value := range snapshot.handoffs {
		old, exists := to.handoffs[key]
		if exists && old != value && (to.nativeTracked || to.nativeReservation != nil) {
			to.nativeStringConflictLocked(NativeWikiNamespaceNHandoffRecord, key, old, value)
			continue
		}
		if !exists || old != value {
			to.nativeMutationLocked()
		}
		to.handoffs[key] = value
	}
	for key, value := range snapshot.assets {
		old, exists := to.assetVersions[key]
		if exists && old != value {
			to.assetConflict = true
			to.nativeFailureLocked()
			continue
		}
		if !exists {
			to.nativeMutationLocked()
		}
		to.assetVersions[key] = value
	}
	for key, value := range snapshot.wiki {
		old, exists := to.wikiMetadata[key]
		if exists && old != value {
			to.assetConflict = true
			to.nativeFailureLocked()
			continue
		}
		if !exists {
			to.nativeMutationLocked()
		}
		to.wikiMetadata[key] = value
	}
	if to.nativeBindings == nil {
		to.nativeBindings = map[nativeDefaultLegacyBindingKey]NativeWikiNamespaceNBinding{}
	}
	for key, value := range snapshot.bindings {
		old, exists := to.nativeBindings[key]
		if exists && old != value {
			to.assetConflict = true
			to.nativeFailureLocked()
			continue
		}
		if !exists {
			to.nativeMutationLocked()
		}
		to.nativeBindings[key] = value
	}
	if conflict {
		to.assetConflict = true
		to.nativeFailureLocked()
	}
	if excluded {
		if !to.excluded {
			to.nativeMutationLocked()
		}
		to.excluded = true
		to.nativeFailureLocked()
	}
}

// RecordLegacyCandidateRead records provenance of an already-authorized real
// candidate. It confers no permission and accepts no client identity fields.
func RecordLegacyCandidateRead(ctx context.Context, kb string) { recordLegacyRead(ctx, kb) }

func legacyReadKBs(ctx context.Context) []string {
	scope, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope)
	if !ok {
		return nil
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	ids := make([]string, 0, len(scope.kb))
	for id := range scope.kb {
		ids = append(ids, id)
	}
	return ids
}

// Recheck every source KB actually used by this request, including public KBs
// owned by another tenant. This never widens the original read authorization.
func CheckLegacyReadScope(db *gorm.DB) error {
	if err := CheckAssetObservedVersions(db); err != nil {
		println("PROBE scope assets err", err.Error())
		return err
	}
	if err := checkWikiMetadataObserved(db); err != nil {
		println("PROBE scope wikimeta err", err.Error())
		return err
	}
	if !LegacyReadGuardsEnabled(db) && !PrivateKBGuardsEnabled(db) && !AssetLifecycleGuardsEnabled(db) {
		return nil
	}
	if scope, ok := db.Statement.Context.Value(legacyReadScopeContextKey).(*legacyReadScope); ok {
		scope.mu.Lock()
		documents := make(map[string]string, len(scope.documents))
		for id, kb := range scope.documents {
			documents[id] = kb
		}
		handoffs := make(map[string]string, len(scope.handoffs))
		for id, kb := range scope.handoffs {
			handoffs[id] = kb
		}
		metadata := make([]string, 0, len(scope.metadata))
		for kb := range scope.metadata {
			metadata = append(metadata, kb)
		}
		scope.mu.Unlock()
		println("PROBE scope docs", len(documents), "handoffs", len(handoffs), "metadata", len(metadata))
		for id, kb := range documents {
			var check *gorm.DB
			if tok, issued, released := releasedIssuedView(db); released {
				if tok == nil || !issued || tok.scratch == nil || db.Statement.Context.Value(legacyReadScopeContextKey) != tok.scratch {
					return ErrNativeWikiNamespaceD1
				}
				cloned, cloneErr := openNativeReleasedGuardView(db, 0, releasedSlotDocumentLoop)
				if cloneErr != nil {
					return cloneErr
				}
				check = cloned
			} else {
				checkCtx := WithLegacyReadScope(db.Statement.Context)
				if WikiVerifiedReadActive(db.Statement.Context) {
					// A page capability cannot authorize a raw document read. Recheck
					// its observed contributors using the original caller's independent
					// private/source/lifecycle authority, retaining the asset ledger and
					// every other context value. This internal check issues no grant;
					// the original page/provenance guard still runs below before output.
					checkCtx = context.WithValue(db.Statement.Context, wikiVerifiedReadKey{}, wikiVerifiedRead{})
				}
				check = db.WithContext(checkCtx)
			}
			if err := CheckLegacySourceRead(check, id, kb); err != nil {
				println("PROBE scope doc source err", id, kb, err.Error())
				return err
			}
		}
		for id, kb := range handoffs {
			valid, err := VerifiedSourceHandoff(db, id, kb)
			if err != nil {
				return err
			}
			if !valid {
				return ErrLegacySourceRestricted
			}
			if err := CheckLegacySourceRead(db, id, kb); err != nil {
				return err
			}
		}
		for _, kb := range metadata {
			// Final checking must not register metadata as a body read.
			var check *gorm.DB
			if tok, issued, released := releasedIssuedView(db); released {
				if tok == nil || !issued || tok.scratch == nil || db.Statement.Context.Value(legacyReadScopeContextKey) != tok.scratch {
					return ErrNativeWikiNamespaceD1
				}
				cloned, cloneErr := openNativeReleasedGuardView(db, 0, releasedSlotMetadataLoop)
				if cloneErr != nil {
					return cloneErr
				}
				check = cloned
			} else {
				check = db.WithContext(WithLegacyReadScope(db.Statement.Context))
			}
			if err := CheckPrivateKBRead(check, "", kb); err != nil {
				println("PROBE scope meta private err", kb, err.Error())
				return err
			}
			alive, err := checkNativeLegacyReleasedAlive(check, kb)
			if err != nil {
				println("PROBE scope meta alive err", kb, err.Error())
				return err
			}
			if !alive {
				return ErrPrivateKnowledgeBase
			}
		}
	}
	ids := legacyReadKBs(db.Statement.Context)
	for _, kb := range ids {
		if err := CheckPrivateKBRead(db, "", kb); err != nil {
			println("PROBE scope ids private err", kb, err.Error())
			return err
		}
	}
	if !LegacyReadGuardsEnabled(db) {
		return nil
	}
	if len(ids) == 0 {
		return nil
	}
	// Only this feature's source KBs participate. Ordinary non-Feishu write
	// responses must retain their existing semantics (e.g. successful delete).
	invalid, err := checkNativeLegacyReleasedInvalid(db, ids)
	if err != nil {
		return err
	}
	if invalid {
		return ErrLegacySourceRestricted
	}
	if LocalSourceContentRead(db.Statement.Context) {
		return nil
	}
	// Apply the workspace/source distinction again before browser output;
	// retain the batched strict check for API/MCP requests.
	if WorkspaceWebReadTenant(db.Statement.Context) != 0 {
		for _, kb := range ids {
			if err := CheckLegacySourceRead(db, "", kb); err != nil {
				return err
			}
		}
		return nil
	}
	denied, err := checkNativeLegacyReleasedDenied(db, ids)
	if err != nil {
		return err
	}
	if denied {
		return ErrLegacySourceRestricted
	}
	return nil
}

func checkNativeLegacyReleasedAlive(db *gorm.DB, kb string) (alive bool, err error) {

	if db != nil && db.Statement != nil && db.Statement.Context != nil {
		if replaced, released, relErr := nativeReleasedWalkDB(db, releasedSlotAlive, NativeWikiNamespaceD1ReleasedAlive); released {
			if relErr != nil {
				return false, relErr
			}
			db = replaced
			owned, rootErr := beginNativeD1Released(db, NativeWikiNamespaceD1ReleasedAlive, "", kb)
			if rootErr != nil {
				return false, rootErr
			}
			if owned {
				defer finishNativeD1Released(db, NativeWikiNamespaceD1ReleasedAlive, &err)
			}
		} else if m, _ := db.Statement.Context.Value(nativeNContextKey{}).(*nativeNMarker); m != nil && m.d1Released != nil {
			db = db.Session(&gorm.Session{NewDB: true, Context: db.Statement.Context})
			owned, rootErr := beginNativeD1Released(db, NativeWikiNamespaceD1ReleasedAlive, "", kb)
			if rootErr != nil {
				return false, rootErr
			}
			if owned {
				defer finishNativeD1Released(db, NativeWikiNamespaceD1ReleasedAlive, &err)
			}
		}
	}
	err = db.Raw("SELECT EXISTS(SELECT 1 FROM knowledge_bases WHERE id=? AND deleted_at IS NULL)", kb).Scan(&alive).Error
	return alive, err
}

func checkNativeLegacyReleasedInvalid(db *gorm.DB, ids []string) (invalid bool, err error) {

	if db != nil && db.Statement != nil && db.Statement.Context != nil {
		if replaced, released, relErr := nativeReleasedWalkDB(db, releasedSlotInvalid, NativeWikiNamespaceD1ReleasedInvalid); released {
			if relErr != nil {
				return false, relErr
			}
			db = replaced
			owned, rootErr := beginNativeD1Released(db, NativeWikiNamespaceD1ReleasedInvalid, "", "")
			if rootErr != nil {
				return false, rootErr
			}
			if owned {
				defer finishNativeD1Released(db, NativeWikiNamespaceD1ReleasedInvalid, &err)
			}
		} else if m, _ := db.Statement.Context.Value(nativeNContextKey{}).(*nativeNMarker); m != nil && m.d1Released != nil {
			db = db.Session(&gorm.Session{NewDB: true, Context: db.Statement.Context})
			owned, rootErr := beginNativeD1Released(db, NativeWikiNamespaceD1ReleasedInvalid, "", "")
			if rootErr != nil {
				return false, rootErr
			}
			if owned {
				defer finishNativeD1Released(db, NativeWikiNamespaceD1ReleasedInvalid, &err)
			}
		}
	}
	err = db.Raw(`SELECT EXISTS(SELECT 1 FROM (
 SELECT knowledge_base_id FROM feishu_legacy_resources
 UNION SELECT knowledge_base_id FROM data_sources WHERE type IN ('feishu','feishu_drive','lark','lark_drive') OR legacy_access_state<>'unmanaged'
 ) s LEFT JOIN knowledge_bases k ON k.id=s.knowledge_base_id LEFT JOIN tenants t ON t.id=k.tenant_id
 WHERE s.knowledge_base_id IN ? AND (k.id IS NULL OR k.deleted_at IS NOT NULL OR t.id IS NULL OR t.status<>'active' OR t.deleted_at IS NOT NULL))`, ids).Scan(&invalid).Error
	return invalid, err
}

func checkNativeLegacyReleasedDenied(db *gorm.DB, ids []string) (denied bool, err error) {

	if db != nil && db.Statement != nil && db.Statement.Context != nil {
		if replaced, released, relErr := nativeReleasedWalkDB(db, releasedSlotDenied, NativeWikiNamespaceD1ReleasedDenied); released {
			if relErr != nil {
				return false, relErr
			}
			db = replaced
			owned, rootErr := beginNativeD1Released(db, NativeWikiNamespaceD1ReleasedDenied, "", "")
			if rootErr != nil {
				return false, rootErr
			}
			if owned {
				defer finishNativeD1Released(db, NativeWikiNamespaceD1ReleasedDenied, &err)
			}
		} else if m, _ := db.Statement.Context.Value(nativeNContextKey{}).(*nativeNMarker); m != nil && m.d1Released != nil {
			db = db.Session(&gorm.Session{NewDB: true, Context: db.Statement.Context})
			owned, rootErr := beginNativeD1Released(db, NativeWikiNamespaceD1ReleasedDenied, "", "")
			if rootErr != nil {
				return false, rootErr
			}
			if owned {
				defer finishNativeD1Released(db, NativeWikiNamespaceD1ReleasedDenied, &err)
			}
		}
	}
	err = db.Raw(`SELECT EXISTS(SELECT 1 FROM feishu_legacy_resources WHERE knowledge_base_id IN ? AND state IN ('hold','revoked')) OR EXISTS(SELECT 1 FROM data_sources WHERE knowledge_base_id IN ? AND legacy_access_state IN ('hold','revoked'))`, ids, ids).Scan(&denied).Error
	return denied, err
}
