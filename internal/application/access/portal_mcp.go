package access

import (
	"context"
	"errors"
	"reflect"
	"strings"

	"github.com/Tencent/WeKnora/internal/perftrace"
	"github.com/Tencent/WeKnora/internal/types"
)

// PortalKBDescriptor is server-loaded metadata, never a caller's authority.
type PortalKBDescriptor struct {
	TenantID                              uint64
	ID, Name, SpaceName, EmbeddingModelID string
	// Nil represents a legacy SQL NULL, whose established default enables
	// keyword and vector indexing. An explicit all-false strategy stays false.
	IndexingStrategy *types.IndexingStrategy
	Type             string
}

// SearchCapabilities describes the server-loaded chunk index configuration.
// Legacy SQL NULL uses the same defaults as IndexingStrategy.Scan.
func (d PortalKBDescriptor) SearchCapabilities() []string {
	strategy := types.DefaultIndexingStrategy()
	if d.IndexingStrategy != nil {
		strategy = *d.IndexingStrategy
	}
	keyword := strategy.KeywordEnabled && d.Type != types.KnowledgeBaseTypeFAQ
	vector := strategy.VectorEnabled
	caps := []string{}
	if keyword {
		caps = append(caps, "keyword")
	}
	if vector {
		caps = append(caps, "semantic")
	}
	if keyword && vector {
		caps = append(caps, "hybrid")
	}
	return caps
}

type PortalKBDirectory interface {
	ListPortalMCPCandidates(context.Context) ([]PortalKBDescriptor, error)
}

// PortalMCPCandidateFilter optionally narrows parameterless enumeration to a
// superset of candidates that may be authorized for the authenticated subject.
// It never grants access: every returned candidate still requires the existing
// live snapshot and policy authorization. Explicit selector resolution keeps
// using the unfiltered directory so unknown and unauthorized selectors remain
// indistinguishable.
type PortalMCPCandidateFilter interface {
	ListPortalMCPCandidatesForSubject(context.Context, string, types.TenantAPIKeyScope) ([]PortalKBDescriptor, error)
}

// ErrPortalKBAmbiguous requires the caller to select an exact authorized KB ID.
var ErrPortalKBAmbiguous = errors.New("ambiguous knowledge base name; use an exact knowledge base ID")

// PortalMCPResolver reuses M2 whole-KB classification and M3 private grants.
// Unknown/mixed public KBs are excluded as a unit, before any driver is called.
type PortalMCPResolver struct {
	Enabled           bool
	PublishedDefaults bool
	Directory         PortalKBDirectory
	Store             DocumentPolicyStore
	Public            *EnterprisePublicReader
	Documents         *DocumentReader
	Employees         EnterpriseEmployeeVerifier
	Manifest          *PortalManifestReader
}
type PortalKBTarget struct {
	descriptor       PortalKBDescriptor
	resolver         *PortalMCPResolver
	public           *EnterpriseReadGrant
	manifest         *PortalManifestGrant
	searches, reads  []*DocumentReadGrant
	principal        types.Principal
	caller           types.Caller
	credential       *types.TenantAPIKeyScope
	privateTenant    uint64
	privateSnapshot  *types.EnterpriseReadSnapshot
	privateDocuments []string
}

func (t *PortalKBTarget) Descriptor() PortalKBDescriptor { return t.descriptor }

// Public reports whether the target uses published access.
func (t *PortalKBTarget) Public() bool { return t.public != nil || t.manifest != nil }

func (t *PortalKBTarget) DocumentIDs() []string {
	if t.public != nil {
		return t.public.KnowledgeIDs()
	}
	if t.privateSnapshot != nil {
		return append([]string{}, t.privateDocuments...)
	}
	ids := []string{}
	for _, g := range t.reads {
		ids = append(ids, g.document)
	}
	return ids
}

func (r *PortalMCPResolver) Resolve(ctx context.Context, requested []string) ([]*PortalKBTarget, error) {
	defer perftrace.Measure(ctx, perftrace.Resolve)()
	ctx, diagnostics := WithPortalDiagnostics(ctx)
	if r == nil || !r.Enabled || r.Directory == nil || r.Store == nil || r.Public == nil || r.Documents == nil ||
		r.Employees == nil {
		return nil, ErrForbidden
	}
	if !r.Documents.enabled || r.Documents.base == nil || r.Documents.store == nil {
		return nil, ErrForbidden
	}
	p, ok := ctx.Value(types.PrincipalContextKey).(types.Principal)
	caller := types.CallerFromContext(ctx)
	key, keyed := types.TenantAPIKeyScopeFromContext(ctx)
	if !ok || p.Type != types.PrincipalWebUser || caller.UserID != p.ID || p.ID == "" || !keyed ||
		key.ScopeType != types.APIKeyScopeUserMCP ||
		key.FullAccess ||
		!key.HasCapability(types.APIKeyCapabilityRetrieve) {
		return nil, ErrUnauthorized
	}
	employee, err := r.Employees.IsEnterpriseEmployee(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	if !employee {
		return nil, ErrForbidden
	}
	var candidates []PortalKBDescriptor
	if len(requested) == 0 {
		if filter, ok := r.Directory.(PortalMCPCandidateFilter); ok {
			candidates, err = filter.ListPortalMCPCandidatesForSubject(ctx, p.ID, key)
		} else {
			candidates, err = r.Directory.ListPortalMCPCandidates(ctx)
		}
	} else {
		candidates, err = r.Directory.ListPortalMCPCandidates(ctx)
	}
	if err != nil {
		return nil, err
	}
	if len(requested) > 128 {
		return nil, ErrForbidden
	}
	wanted := map[string]bool{}
	selected := map[string]bool{}
	for _, selector := range requested {
		if selector == "" {
			return nil, ErrForbidden
		}
		// Resolve names using directory metadata before loading any policy or
		// document snapshot. Exact IDs take precedence over matching names.
		var matched []string
		for _, kb := range candidates {
			if kb.ID == selector {
				matched = []string{kb.ID}
				break
			}
			if strings.EqualFold(strings.TrimSpace(kb.Name), strings.TrimSpace(selector)) {
				matched = append(matched, kb.ID)
			}
		}
		if len(matched) > 1 {
			return nil, ErrPortalKBAmbiguous
		}
		if len(matched) == 0 {
			return nil, ErrForbidden
		}
		for _, id := range matched {
			wanted[id], selected[id] = true, true
		}
	}
	out := []*PortalKBTarget{}
candidateLoop:
	for _, kb := range candidates {
		// Requested scope is immutable. Removing a held source from the
		// outstanding checks must never turn an empty set into "all KBs".
		if len(selected) > 0 && !selected[kb.ID] {
			continue
		}
		if kb.TenantID == 0 || kb.ID == "" {
			return nil, ErrForbidden
		}
		kb.Name, err = SanitizePortalText(kb.Name)
		if err != nil {
			return nil, err
		}
		kb.SpaceName, err = SanitizePortalText(kb.SpaceName)
		if err != nil {
			return nil, err
		}
		if target, handled, e := r.resolveManifestCandidate(ctx, kb); handled {
			if e != nil {
				return nil, e
			}
			if target != nil {
				out = append(out, target)
			}
			continue candidateLoop
		}
		snapshot, err := loadPortalDocumentSnapshot(ctx, r.Store, r.PublishedDefaults, p.ID, key.KeyID, kb.ID)
		if err != nil {
			if errors.Is(err, types.ErrPrivateKnowledgeBase) {
				// Another user's private KB is invisible, not a partial scope:
				// skip it without diagnostics so it cannot be used as an oracle.
				continue candidateLoop
			}
			if errors.Is(err, types.ErrDocumentSnapshotBudgetExceeded) {
				// An oversized candidate remains readable nowhere; skip it
				// silently so one large KB cannot block unrelated reads.
				continue candidateLoop
			}
			if errors.Is(err, types.ErrLegacySourceRestricted) {
				recordPortalRestriction(ctx, kb.ID)
				delete(wanted, kb.ID)
				continue candidateLoop
			}
			return nil, err
		}
		if snapshot == nil {
			return nil, ErrForbidden
		}
		if err = checkLiveDocumentCredential(snapshot, p.ID, key.KeyID, true); err != nil {
			return nil, err
		}
		if snapshot.TenantID != kb.TenantID || snapshot.KBID != kb.ID || !snapshot.UserActive || !snapshot.TenantActive || snapshot.KBTemporary || snapshot.KBType != "document" || !r.PublishedDefaults && len(snapshot.Documents) == 0 {
			continue
		}
		target := &PortalKBTarget{descriptor: kb, resolver: r, principal: p, caller: caller, credential: normalizedReadCredential(ctx)}
		if r.PublishedDefaults {
			if key.HasCapability(types.APIKeyCapabilityEnterpriseRetrieve) {
				if _, e := portalPublishedDocuments(snapshot); e == nil {
					grant, e := r.Public.Authorize(ctx, kb.ID)
					if e != nil {
						if errors.Is(e, types.ErrPrivateKnowledgeBase) {
							continue candidateLoop
						}
						if errors.Is(e, types.ErrLegacySourceRestricted) {
							recordPortalRestriction(ctx, kb.ID)
							delete(wanted, kb.ID)
							continue candidateLoop
						}
						return nil, e
					}
					target.public = grant
				}
			}
			if target.public == nil {
				e := target.authorizePrivateSnapshot(ctx, snapshot)
				if errors.Is(e, ErrForbidden) && kb.TenantID != caller.TenantID {
					target.privateTenant = kb.TenantID
					private, x := target.privateContext(ctx)
					if x == nil {
						e = target.authorizePrivateSnapshot(private, snapshot)
					} else {
						e = x
					}
				}
				if errors.Is(e, ErrForbidden) {
					continue
				}
				if e != nil {
					if errors.Is(e, types.ErrPrivateKnowledgeBase) {
						continue candidateLoop
					}
					if errors.Is(e, types.ErrLegacySourceRestricted) {
						recordPortalRestriction(ctx, kb.ID)
						delete(wanted, kb.ID)
						continue candidateLoop
					}
					return nil, e
				}
			}
			if e := target.Revalidate(ctx); e != nil {
				if errors.Is(e, types.ErrPrivateKnowledgeBase) {
					continue candidateLoop
				}
				if errors.Is(e, types.ErrLegacySourceRestricted) {
					recordPortalRestriction(ctx, kb.ID)
					delete(wanted, kb.ID)
					continue candidateLoop
				}
				return nil, e
			}
			out = append(out, target)
			continue
		}
		// Avoid calling the public evaluator for clearly pending or mixed KBs. Its
		// complete version/classification checks remain authoritative for admission.
		if key.HasCapability(types.APIKeyCapabilityEnterpriseRetrieve) && snapshot.PortalPublished && approvedOrdinary(snapshot.Space) && approvedOrdinary(snapshot.KB) {
			clean := true
			for _, d := range snapshot.Documents {
				if !approvedOrdinary(d.EnterprisePolicy) || d.ResourceVersion != d.CurrentVersion {
					clean = false
					break
				}
			}
			if clean {
				g, e := r.Public.Authorize(ctx, kb.ID)
				if e != nil {
					if errors.Is(e, types.ErrPrivateKnowledgeBase) {
						continue candidateLoop
					}
					if errors.Is(e, types.ErrLegacySourceRestricted) {
						recordPortalRestriction(ctx, kb.ID)
						delete(wanted, kb.ID)
						continue candidateLoop
					}
					return nil, e
				}
				target.public = g

			}
		}
		if target.public == nil {
			if len(snapshot.Documents) > MaxDocumentAllowSet {
				continue
			}
			// An independent private entitlement survives Portal withdrawal. This MVP
			// requires an entirely authorized KB; partial mixed private KBs remain HOLD.
			err := target.authorizePrivate(ctx, snapshot)
			if errors.Is(err, ErrForbidden) && kb.TenantID != caller.TenantID {
				target.privateTenant = kb.TenantID
				private, e := target.privateContext(ctx)
				if e == nil {
					err = target.authorizePrivate(private, snapshot)
				} else {
					err = e
				}
			}
			if errors.Is(err, ErrForbidden) {
				continue
			}
			if err != nil {
				if errors.Is(err, types.ErrPrivateKnowledgeBase) {
					continue candidateLoop
				}
				return nil, err
			}
		}
		if err := target.Revalidate(ctx); err != nil {
			if errors.Is(err, types.ErrPrivateKnowledgeBase) {
				continue candidateLoop
			}
			return nil, err
		}
		out = append(out, target)
	}
	if len(wanted) > 0 {
		for _, t := range out {
			delete(wanted, t.descriptor.ID)
		}
		if len(wanted) > 0 {
			return nil, ErrForbidden
		}
	}
	if len(out) == 0 && diagnostics.Partial() {
		return nil, types.ErrLegacySourceRestricted
	}
	return out, nil
}

func (t *PortalKBTarget) Revalidate(ctx context.Context) error {
	// Only the explicit Wiki snapshot adapter may reuse a preissued binding.
	// Live original-store reads here would deadlock a held single connection;
	// preissue/postrelease use the retained original context without this key.
	if ctx == nil || ctx.Value(portalWikiOperationKey{}) != nil {
		return ErrForbidden
	}
	if t == nil || t.resolver == nil || !t.resolver.Enabled {
		return ErrForbidden
	}
	p, ok := ctx.Value(types.PrincipalContextKey).(types.Principal)
	if !ok || p != t.principal || !reflect.DeepEqual(types.CallerFromContext(ctx), t.caller) ||
		!reflect.DeepEqual(normalizedReadCredential(ctx), t.credential) {
		return ErrUnauthorized
	}
	if t.manifest != nil {
		if !t.resolver.PublishedDefaults || t.resolver.Manifest != t.manifest.reader {
			return ErrForbidden
		}
		return t.manifest.Revalidate(ctx)
	}
	employee, err := t.resolver.Employees.IsEnterpriseEmployee(ctx, p.ID)
	if err != nil {
		return err
	}
	if !employee {
		return ErrForbidden
	}
	if t.public != nil {
		if err := t.resolver.Public.Revalidate(ctx, t.public); err != nil {
			return err
		}
		// Whole-KB public admission already verifies every document policy and
		// current version. Reuse the live KB/Key base once per operation, rather
		// than loading N whole-KB snapshots for N individual documents.
		for _, operation := range []types.DocumentOperation{types.DocumentRead, types.DocumentSearch} {
			if err := t.resolver.Documents.base.CheckDocumentReadBase(ctx, t.descriptor.TenantID, t.descriptor.ID, operation, true); err != nil {
				return err
			}
		}
		return nil
	}
	if t.privateSnapshot != nil {
		fresh, e := loadPortalDocumentSnapshot(
			ctx, t.resolver.Store, t.resolver.PublishedDefaults, p.ID, t.credential.KeyID, t.descriptor.ID,
		)
		if e != nil {
			return e
		}
		if !samePortalSnapshot(fresh, t.privateSnapshot) {
			return ErrForbidden
		}
		if e := checkLiveDocumentCredential(fresh, p.ID, t.credential.KeyID, true); e != nil {
			return e
		}
		private, e := t.privateContext(ctx)
		if e != nil {
			return e
		}
		for _, operation := range []types.DocumentOperation{types.DocumentRead, types.DocumentSearch} {
			if e := t.resolver.Documents.base.CheckDocumentReadBase(private, t.descriptor.TenantID, t.descriptor.ID, operation, false); e != nil {
				return e
			}
		}
		return nil
	}
	if len(t.reads) == 0 || len(t.searches) != len(t.reads) {
		return ErrForbidden
	}
	private, err := t.privateContext(ctx)
	if err != nil {
		return err
	}
	for _, g := range append(append([]*DocumentReadGrant{}, t.reads...), t.searches...) {
		if err := g.Revalidate(private); err != nil {
			return err
		}
	}
	return nil
}

func (t *PortalKBTarget) privateContext(ctx context.Context) (context.Context, error) {
	if t.privateTenant == 0 {
		return ctx, nil
	}
	base, ok := t.resolver.Documents.base.(interface {
		PrivateWorkspaceContext(context.Context, uint64) (context.Context, error)
	})
	if !ok {
		return nil, ErrForbidden
	}
	return base.PrivateWorkspaceContext(ctx, t.privateTenant)
}

func (t *PortalKBTarget) authorizePrivate(ctx context.Context, snapshot *types.EnterpriseReadSnapshot) error {
	t.reads = nil
	t.searches = nil
	for _, d := range snapshot.Documents {
		read, err := t.resolver.Documents.Authorize(ctx, t.descriptor.ID, d.ID, types.DocumentRead)
		if err != nil {
			return err
		}
		search, err := t.resolver.Documents.Authorize(ctx, t.descriptor.ID, d.ID, types.DocumentSearch)
		if err != nil {
			return err
		}
		if read.public || search.public {
			return ErrForbidden
		}
		t.reads = append(t.reads, read)
		t.searches = append(t.searches, search)
	}
	return nil
}

func (t *PortalKBTarget) authorizePrivateSnapshot(ctx context.Context, snapshot *types.EnterpriseReadSnapshot) error {
	for _, operation := range []types.DocumentOperation{types.DocumentRead, types.DocumentSearch} {
		if err := t.resolver.Documents.base.CheckDocumentReadBase(ctx, t.descriptor.TenantID, t.descriptor.ID, operation, false); err != nil {
			return err
		}
	}
	ids, err := portalEffectiveDocuments(snapshot)
	if err != nil {
		return err
	}
	t.privateSnapshot = snapshot
	t.privateDocuments = ids
	return nil
}

type (
	portalRetrievalKey   struct{}
	portalRetrievalScope struct {
		target *PortalKBTarget
		others []*PortalKBTarget
	}
)

func (t *PortalKBTarget) SearchContext(ctx context.Context) (context.Context, error) {
	if err := t.Revalidate(ctx); err != nil {
		return nil, err
	}
	return context.WithValue(
		types.WithExecutionTenant(ctx, t.descriptor.TenantID),
		portalRetrievalKey{},
		portalRetrievalScope{target: t},
	), nil
}

// PortalGroupSearchContext combines only already-issued whole-KB grants with
// identical tenant, model and public/private policy semantics. Store identity
// is verified by the coordinator before selecting the shared PostgreSQL engine.
func PortalGroupSearchContext(ctx context.Context, targets []*PortalKBTarget) (context.Context, error) {
	if len(targets) == 0 || len(targets) > 128 || targets[0] == nil {
		return nil, ErrForbidden
	}
	first := targets[0]
	seen := make(map[string]bool, len(targets))
	for _, target := range targets {
		if target == nil || target.resolver != first.resolver ||
			target.descriptor.TenantID != first.descriptor.TenantID ||
			target.descriptor.EmbeddingModelID != first.descriptor.EmbeddingModelID ||
			target.Public() != first.Public() || seen[target.descriptor.ID] ||
			target.public == nil && target.privateSnapshot == nil {
			return nil, ErrForbidden
		}
		if err := target.Revalidate(ctx); err != nil {
			return nil, err
		}
		seen[target.descriptor.ID] = true
	}
	return context.WithValue(types.WithExecutionTenant(ctx, first.descriptor.TenantID),
		portalRetrievalKey{}, portalRetrievalScope{first, append([]*PortalKBTarget(nil), targets[1:]...)}), nil
}

// GuardPortalRetrieval is consumed by the real PostgreSQL entrypoints before
// SQL. Unknown drivers cannot consume this opaque scope. IDs only intersect.
func GuardPortalRetrieval(
	ctx context.Context,
	engine types.RetrieverEngineType,
	params types.RetrieveParams,
) (types.RetrieveParams, error) {
	s, present := ctx.Value(portalRetrievalKey{}).(portalRetrievalScope)
	if !present {
		return params, nil
	}
	if s.target == nil || engine != types.PostgresRetrieverEngineType || params.TopK < 1 || params.TopK > 100 ||
		len(params.Query) > 4096 ||
		len(params.KnowledgeIDs) > MaxDocumentAllowSet ||
		len(params.TagIDs) > 0 ||
		params.AdditionalParams != nil {
		return types.RetrieveParams{}, ErrDocumentFilterDenied
	}
	// Manifest metadata support does not certify the old chunk relation. Until
	// the independent ordinary pre-TopK capability is connected, reject rather
	// than passing an empty document list to that adapter (including mixed groups).
	for _, target := range append([]*PortalKBTarget{s.target}, s.others...) {
		if target == nil || target.manifest != nil {
			return types.RetrieveParams{}, ErrDocumentFilterDenied
		}
	}
	tenant, ok := types.TenantIDFromContext(ctx)
	if !ok || tenant != s.target.descriptor.TenantID {
		return types.RetrieveParams{}, ErrDocumentFilterDenied
	}
	if len(s.others) > 0 {
		return guardPortalGroup(ctx, s, params)
	}
	if err := s.target.Revalidate(ctx); err != nil {
		return types.RetrieveParams{}, err
	}
	if s.target.public != nil || s.target.privateSnapshot != nil {
		for _, id := range params.KnowledgeBaseIDs {
			if id != s.target.descriptor.ID {
				return types.RetrieveParams{}, ErrDocumentFilterDenied
			}
		}
		for _, id := range params.KnowledgeIDs {
			found := false
			for _, allowed := range s.target.DocumentIDs() {
				if id == allowed {
					found = true
					break
				}
			}
			if !found {
				return types.RetrieveParams{}, ErrDocumentFilterDenied
			}
		}
		// Empty document IDs here mean the certified whole-KB SQL relation,
		// exclusively within this opaque PostgreSQL scope. Never passed to any
		// unsupported driver or reused as a legacy empty allow-set.
		params.KnowledgeBaseIDs = []string{s.target.descriptor.ID}
		return params, nil
	}
	set := AuthorizedDocumentSet{tenantID: tenant, kbID: s.target.descriptor.ID, ids: s.target.DocumentIDs()}
	return set.Constrain(tenant, s.target.descriptor.ID, params, true)
}

func guardPortalGroup(
	ctx context.Context, scope portalRetrievalScope, params types.RetrieveParams,
) (types.RetrieveParams, error) {
	targets := append([]*PortalKBTarget{scope.target}, scope.others...)
	kbs := make(map[string]bool, len(targets))
	docs := make(map[string]bool)
	for _, target := range targets {
		if err := target.Revalidate(ctx); err != nil {
			return types.RetrieveParams{}, err
		}
		kbs[target.descriptor.ID] = true
		for _, id := range target.DocumentIDs() {
			docs[id] = true
		}
	}
	for _, id := range params.KnowledgeBaseIDs {
		if !kbs[id] {
			return types.RetrieveParams{}, ErrDocumentFilterDenied
		}
	}
	for _, id := range params.KnowledgeIDs {
		if !docs[id] {
			return types.RetrieveParams{}, ErrDocumentFilterDenied
		}
	}
	if len(params.KnowledgeBaseIDs) == 0 {
		for _, target := range targets {
			params.KnowledgeBaseIDs = append(params.KnowledgeBaseIDs, target.descriptor.ID)
		}
	}
	return params, nil
}

// PortalRetrievalGrouped selects per-KB candidate budgets within a certified
// group; a shared SQL query must never replace them with a global TopK.
func PortalRetrievalGrouped(ctx context.Context) bool {
	scope, ok := ctx.Value(portalRetrievalKey{}).(portalRetrievalScope)
	return ok && scope.target != nil && len(scope.others) > 0
}

// PortalRetrievalKBHasDocuments distinguishes an empty authorized KB from a
// non-empty KB whose bound vector index is unavailable.
func PortalRetrievalKBHasDocuments(ctx context.Context, kb string) bool {
	scope, ok := ctx.Value(portalRetrievalKey{}).(portalRetrievalScope)
	if !ok || scope.target == nil {
		return webPortalRetrievalKBHasDocuments(ctx, kb)
	}
	for _, target := range append([]*PortalKBTarget{scope.target}, scope.others...) {
		if target.descriptor.ID == kb {
			return target.HasReadableDocuments()
		}
	}
	return false
}

func PortalRetrievalTenant(ctx context.Context) (uint64, bool) {
	s, ok := ctx.Value(portalRetrievalKey{}).(portalRetrievalScope)
	if !ok || s.target == nil {
		return webPortalRetrievalTenant(ctx)
	}
	return s.target.descriptor.TenantID, true
}

func PortalRetrievalPublic(ctx context.Context) bool {
	s, ok := ctx.Value(portalRetrievalKey{}).(portalRetrievalScope)
	if !ok || s.target == nil {
		return webPortalRetrievalPublic(ctx)
	}
	return s.target.Public()
}

func PortalRetrievalHasDocuments(ctx context.Context) bool {
	s, ok := ctx.Value(portalRetrievalKey{}).(portalRetrievalScope)
	if !ok || s.target == nil {
		return webPortalRetrievalHasDocuments(ctx)
	}
	return s.target.HasReadableDocuments()
}

func PortalRetrievalPublishedDefaults(ctx context.Context) bool {
	s, ok := ctx.Value(portalRetrievalKey{}).(portalRetrievalScope)
	if !ok || s.target == nil {
		return webPortalRetrievalPublishedDefaults(ctx)
	}
	return s.target.resolver.PublishedDefaults
}
