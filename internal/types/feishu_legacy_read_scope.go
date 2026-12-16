package types

import (
	"context"
	"sync"

	"gorm.io/gorm"
)

const legacyReadScopeContextKey ContextKey = "feishu_legacy_read_scope"

type (
	legacyReadScope struct {
		mu            sync.Mutex
		kb            map[string]bool
		metadata      map[string]bool
		handoffs      map[string]string
		documents     map[string]string
		assetVersions map[string]assetReadVersion
		wikiMetadata  map[string]wikiMetadataObservation
		assetConflict bool
		excluded      bool
	}
)

func RecordLegacyReadExclusion(ctx context.Context) {
	if scope, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope); ok {
		scope.mu.Lock()
		scope.excluded = true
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
		scope.kb = map[string]bool{}
		scope.metadata = map[string]bool{}
		scope.handoffs = map[string]string{}
		scope.documents = map[string]string{}
		scope.assetVersions = map[string]assetReadVersion{}
		scope.wikiMetadata = map[string]wikiMetadataObservation{}
		scope.assetConflict = false
		scope.excluded = true
		scope.mu.Unlock()
	}
}

// Per-request provenance only, not another permission store or grant. IDs are
// recorded by actual server-side resource reads, never by identity headers.
func WithLegacyReadScope(ctx context.Context) context.Context {
	return context.WithValue(ctx, legacyReadScopeContextKey, &legacyReadScope{kb: map[string]bool{}})
}

func recordLegacyRead(ctx context.Context, kb string) {
	if scope, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope); ok && kb != "" {
		scope.mu.Lock()
		scope.kb[kb] = true
		scope.mu.Unlock()
	}
}

// Workspace metadata availability cannot authorize a document after its source
// or resource is revoked before the response is written.
func recordLegacyDocumentRead(ctx context.Context, id, kb string) {
	if scope, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope); ok && id != "" {
		scope.mu.Lock()
		defer scope.mu.Unlock()
		if scope.documents == nil {
			scope.documents = map[string]string{}
		}
		scope.documents[id] = kb
	}
}

func recordSourceHandoffRead(ctx context.Context, id, kb string) {
	if scope, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope); ok {
		scope.mu.Lock()
		defer scope.mu.Unlock()
		if scope.handoffs == nil {
			scope.handoffs = map[string]string{}
		}
		scope.handoffs[id] = kb
	}
}

// Metadata still needs a final private-owner check, but carries no source body.
func recordPrivateMetadataRead(ctx context.Context, kb string) {
	if scope, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope); ok && kb != "" {
		scope.mu.Lock()
		defer scope.mu.Unlock()
		if scope.metadata == nil {
			scope.metadata = map[string]bool{}
		}
		scope.metadata[kb] = true
	}
}

// MergeLegacyReadScope retains only a successful catalog lookup's provenance.
// A rejected lookup's contents are discarded before a metadata-only retry.
func MergeLegacyReadScope(dst, src context.Context) {
	from, ok := src.Value(legacyReadScopeContextKey).(*legacyReadScope)
	to, target := dst.Value(legacyReadScopeContextKey).(*legacyReadScope)
	if !ok || !target || from == to {
		return
	}
	from.mu.Lock()
	defer from.mu.Unlock()
	to.mu.Lock()
	defer to.mu.Unlock()
	for kb := range from.kb {
		to.kb[kb] = true
	}
	if to.metadata == nil {
		to.metadata = map[string]bool{}
	}
	for kb := range from.metadata {
		to.metadata[kb] = true
	}
	if to.handoffs == nil {
		to.handoffs = map[string]string{}
	}
	for id, kb := range from.handoffs {
		to.handoffs[id] = kb
	}
	if to.documents == nil {
		to.documents = map[string]string{}
	}
	for id, kb := range from.documents {
		to.documents[id] = kb
	}
	if to.assetVersions == nil {
		to.assetVersions = map[string]assetReadVersion{}
	}
	for id, version := range from.assetVersions {
		if previous, exists := to.assetVersions[id]; exists && previous != version {
			// A merged response used two versions of one asset. Keeping either
			// version alone could make stale content appear currently authorized.
			to.assetConflict = true
		} else {
			to.assetVersions[id] = version
		}
	}
	to.assetConflict = to.assetConflict || from.assetConflict
	if to.wikiMetadata == nil {
		to.wikiMetadata = map[string]wikiMetadataObservation{}
	}
	for key, observed := range from.wikiMetadata {
		if previous, exists := to.wikiMetadata[key]; exists && previous != observed {
			to.assetConflict = true
		} else {
			to.wikiMetadata[key] = observed
		}
	}
	to.excluded = to.excluded || from.excluded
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
		return err
	}
	if err := checkWikiMetadataObserved(db); err != nil {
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
		for id, kb := range documents {
			checkCtx := WithLegacyReadScope(db.Statement.Context)
			if WikiVerifiedReadActive(db.Statement.Context) {
				// A page capability cannot authorize a raw document read. Recheck
				// its observed contributors using the original caller's independent
				// private/source/lifecycle authority, retaining the asset ledger and
				// every other context value. This internal check issues no grant;
				// the original page/provenance guard still runs below before output.
				checkCtx = context.WithValue(db.Statement.Context, wikiVerifiedReadKey{}, wikiVerifiedRead{})
			}
			check := db.WithContext(checkCtx)
			if err := CheckLegacySourceRead(check, id, kb); err != nil {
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
			check := db.WithContext(WithLegacyReadScope(db.Statement.Context))
			if err := CheckPrivateKBRead(check, "", kb); err != nil {
				return err
			}
			var alive bool
			err := check.Raw("SELECT EXISTS(SELECT 1 FROM knowledge_bases WHERE id=? AND deleted_at IS NULL)", kb).
				Scan(&alive).Error
			if err != nil {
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
	var invalid bool
	if err := db.Raw(`SELECT EXISTS(SELECT 1 FROM (
 SELECT knowledge_base_id FROM feishu_legacy_resources
 UNION SELECT knowledge_base_id FROM data_sources WHERE type IN ('feishu','feishu_drive','lark','lark_drive') OR legacy_access_state<>'unmanaged'
 ) s LEFT JOIN knowledge_bases k ON k.id=s.knowledge_base_id LEFT JOIN tenants t ON t.id=k.tenant_id
 WHERE s.knowledge_base_id IN ? AND (k.id IS NULL OR k.deleted_at IS NOT NULL OR t.id IS NULL OR t.status<>'active' OR t.deleted_at IS NOT NULL))`, ids).Scan(&invalid).Error; err != nil {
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
	var denied bool
	err := db.Raw(`SELECT EXISTS(SELECT 1 FROM feishu_legacy_resources WHERE knowledge_base_id IN ? AND state IN ('hold','revoked')) OR EXISTS(SELECT 1 FROM data_sources WHERE knowledge_base_id IN ? AND legacy_access_state IN ('hold','revoked'))`, ids, ids).Scan(&denied).Error
	if err != nil {
		return err
	}
	if denied {
		return ErrLegacySourceRestricted
	}
	return nil
}
