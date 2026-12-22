package access

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/types"
)

// WebPortalPublicResolver authorizes keyless first-party Web reads against
// Portal-published public knowledge bases under the published-default policy.
//
// It deliberately never accepts API keys (including UserMCP keys), never mints
// a fake credential or membership grant, and never widens WebKnowledgePolicy or
// PortalMCPResolver admission. Zero values and missing collaborators fail closed.
type WebPortalPublicResolver struct {
	Enabled   bool
	Directory PortalKBDirectory
	Store     DocumentPolicyStore
	Users     WebUserLookup
	Employees EnterpriseEmployeeVerifier
}

// WebPortalReadGrant is an opaque, immutable, read-only authorization for a
// single Portal-published public knowledge base issued to one authenticated
// keyless Web user. It cannot be converted into an MCP grant, workspace
// membership, write grant, Wiki authority, or raw file/attachment capability.
type WebPortalReadGrant struct {
	resolver   *WebPortalPublicResolver
	descriptor PortalKBDescriptor
	principal  types.Principal
	caller     types.Caller
	documents  []string
	docSet     map[string]struct{}
	snapshot   *types.EnterpriseReadSnapshot
}

// Descriptor returns a value copy of the server-loaded KB metadata.
func (g *WebPortalReadGrant) Descriptor() PortalKBDescriptor {
	if g == nil {
		return PortalKBDescriptor{}
	}
	return cloneWebTextDescriptor(g.descriptor)
}

// TenantID returns the authoritative owner tenant ID of the Portal-public KB.
func (g *WebPortalReadGrant) TenantID() uint64 {
	if g == nil {
		return 0
	}
	return g.descriptor.TenantID
}

// KBID returns the authoritative Portal-public KB ID.
func (g *WebPortalReadGrant) KBID() string {
	if g == nil {
		return ""
	}
	return g.descriptor.ID
}

// Principal returns a value copy of the authenticated PrincipalWebUser.
func (g *WebPortalReadGrant) Principal() types.Principal {
	if g == nil {
		return types.Principal{}
	}
	return g.principal
}

// Caller returns a value copy of the immutable Caller bound at issuance.
func (g *WebPortalReadGrant) Caller() types.Caller {
	if g == nil {
		return types.Caller{}
	}
	return g.caller
}

// DocumentIDs returns a fresh owned copy of the live published document IDs.
func (g *WebPortalReadGrant) DocumentIDs() []string {
	if g == nil || len(g.documents) == 0 {
		return []string{}
	}
	return append([]string(nil), g.documents...)
}

// ContainsDocument reports whether knowledgeID is in this grant's published set.
func (g *WebPortalReadGrant) ContainsDocument(knowledgeID string) bool {
	if g == nil || knowledgeID == "" {
		return false
	}
	_, ok := g.docSet[knowledgeID]
	return ok
}

// Resolve enumerates live Portal-published public KBs for the authenticated
// keyless Web user.
//
// Passing requestedKBIDs == nil enumerates all accessible Portal-published KBs.
// Passing a non-nil empty slice fails closed (DENY_ALL) and never widens to all.
// Passing specific KB IDs filters server-enumerated candidates to those IDs and
// returns only the ones that satisfy Portal-published policy.
func (r *WebPortalPublicResolver) Resolve(
	ctx context.Context,
	requestedKBIDs []string,
) ([]*WebPortalReadGrant, error) {
	return r.resolve(ctx, requestedKBIDs, false)
}

// ResolveStrict behaves like Resolve, except every explicitly requested KB ID
// must be authorized as Portal-published public or the call fails closed.
func (r *WebPortalPublicResolver) ResolveStrict(
	ctx context.Context,
	requestedKBIDs []string,
) ([]*WebPortalReadGrant, error) {
	if len(requestedKBIDs) == 0 {
		return nil, ErrForbidden
	}
	return r.resolve(ctx, requestedKBIDs, true)
}

// ResolveKnowledgeBase authorizes a single explicit Portal-published KB.
func (r *WebPortalPublicResolver) ResolveKnowledgeBase(
	ctx context.Context,
	kbID string,
) (*WebPortalReadGrant, error) {
	if !isValidWebPortalID(kbID) {
		return nil, ErrForbidden
	}
	grants, err := r.resolve(ctx, []string{kbID}, true)
	if err != nil {
		return nil, err
	}
	if len(grants) != 1 || grants[0] == nil || grants[0].descriptor.ID != kbID {
		return nil, ErrForbidden
	}
	return grants[0], nil
}

// ResolveDocument resolves the exact Portal-published KB grant that contains
// documentID. Client KB claims are never trusted as authority.
func (r *WebPortalPublicResolver) ResolveDocument(
	ctx context.Context,
	documentID string,
) (*WebPortalReadGrant, error) {
	if !isValidWebPortalID(documentID) {
		return nil, ErrForbidden
	}
	if r == nil || !r.Enabled || r.Directory == nil || r.Store == nil || r.Users == nil || r.Employees == nil {
		return nil, ErrForbidden
	}
	// Authenticate before doing any lookup so unauthorized callers never probe
	// document existence.
	if _, _, err := r.authenticateLiveWebEmployee(ctx); err != nil {
		return nil, err
	}
	var requested []string
	if directory, ok := r.Directory.(interface {
		LookupPortalDocumentKB(context.Context, string) (string, error)
	}); ok {
		kbID, err := directory.LookupPortalDocumentKB(ctx, documentID)
		if err != nil {
			return nil, err
		}
		if !isValidWebPortalID(kbID) {
			return nil, ErrForbidden
		}
		requested = []string{kbID}
	}
	grants, err := r.resolve(ctx, requested, len(requested) > 0)
	if err != nil {
		return nil, err
	}
	for _, grant := range grants {
		if grant != nil && grant.ContainsDocument(documentID) {
			if err := grant.Revalidate(ctx); err != nil {
				return nil, err
			}
			return grant, nil
		}
	}
	return nil, ErrForbidden
}

func (r *WebPortalPublicResolver) authenticateLiveWebEmployee(
	ctx context.Context,
) (types.Principal, types.Caller, error) {
	if r == nil || !r.Enabled || r.Store == nil || r.Users == nil || r.Employees == nil {
		return types.Principal{}, types.Caller{}, ErrForbidden
	}
	p, caller, err := authenticateWebPrincipal(ctx)
	if err != nil {
		return types.Principal{}, types.Caller{}, err
	}
	user, err := r.Users.GetUserByID(ctx, p.ID)
	if err != nil {
		return types.Principal{}, types.Caller{}, err
	}
	if user == nil || user.ID != p.ID || !user.IsActive || user.DeletedAt.Valid {
		return types.Principal{}, types.Caller{}, ErrForbidden
	}
	employee, err := r.Employees.IsEnterpriseEmployee(ctx, p.ID)
	if err != nil {
		return types.Principal{}, types.Caller{}, err
	}
	if !employee {
		return types.Principal{}, types.Caller{}, ErrForbidden
	}
	return p, caller, nil
}

func (r *WebPortalPublicResolver) resolve(
	ctx context.Context,
	requestedKBIDs []string,
	requireAllRequested bool,
) ([]*WebPortalReadGrant, error) {
	if r == nil || !r.Enabled || r.Directory == nil || r.Store == nil || r.Users == nil || r.Employees == nil {
		return nil, ErrForbidden
	}
	p, caller, err := r.authenticateLiveWebEmployee(ctx)
	if err != nil {
		return nil, err
	}
	// Distinguish omitted/nil ("all") from explicit empty slice (DENY_ALL).
	var selected map[string]bool
	if requestedKBIDs != nil {
		if len(requestedKBIDs) == 0 || len(requestedKBIDs) > 128 {
			return nil, ErrForbidden
		}
		selected = make(map[string]bool, len(requestedKBIDs))
		for _, id := range requestedKBIDs {
			if !isValidWebPortalID(id) {
				return nil, ErrForbidden
			}
			selected[id] = true
		}
	}

	var candidates []PortalKBDescriptor
	if directory, ok := r.Directory.(interface {
		ListWebPortalCandidates(context.Context, []string, int) ([]PortalKBDescriptor, bool, error)
	}); ok {
		var truncated bool
		candidates, truncated, err = directory.ListWebPortalCandidates(ctx, requestedKBIDs, 128)
		if truncated {
			recordPortalRestriction(ctx, "web_candidate_cap")
		}
	} else {
		candidates, err = r.Directory.ListPortalMCPCandidates(ctx)
	}
	if err != nil {
		return nil, err
	}
	out := make([]*WebPortalReadGrant, 0)
	seenKB := make(map[string]struct{}, len(candidates))
	for _, kb := range candidates {
		if selected != nil && !selected[kb.ID] {
			continue
		}
		if kb.TenantID == 0 || kb.ID == "" {
			return nil, ErrForbidden
		}
		if _, dup := seenKB[kb.ID]; dup {
			continue
		}
		seenKB[kb.ID] = struct{}{}

		kb.Name, err = SanitizePortalText(kb.Name)
		if err != nil {
			recordPortalRestriction(ctx, kb.ID)
			continue
		}
		kb.SpaceName, err = SanitizePortalText(kb.SpaceName)
		if err != nil {
			recordPortalRestriction(ctx, kb.ID)
			continue
		}

		// keyID=0 represents a real keyless first-party Web principal, never a
		// synthetic UserMCP credential.
		snapshot, err := loadPortalDocumentSnapshot(ctx, r.Store, true, p.ID, 0, kb.ID)
		if err != nil {
			if errors.Is(err, types.ErrLegacySourceRestricted) {
				recordPortalRestriction(ctx, kb.ID)
				continue
			}
			if errors.Is(err, types.ErrPrivateKnowledgeBase) || errors.Is(err, ErrNotFound) {
				continue
			}
			recordPortalRestriction(ctx, kb.ID)
			continue
		}
		if snapshot == nil {
			continue
		}
		if snapshot.UserID != p.ID || !snapshot.UserActive {
			return nil, ErrForbidden
		}
		if snapshot.TenantID != kb.TenantID || snapshot.KBID != kb.ID ||
			!snapshot.TenantActive || snapshot.KBTemporary || snapshot.KBType != "document" {
			continue
		}
		docIDs, err := portalPublishedDocuments(snapshot)
		if err != nil {
			continue
		}
		docIDs = append([]string(nil), docIDs...)
		slices.Sort(docIDs)
		docSet := make(map[string]struct{}, len(docIDs))
		for _, id := range docIDs {
			docSet[id] = struct{}{}
		}
		grant := &WebPortalReadGrant{
			resolver:   r,
			descriptor: kb,
			principal:  p,
			caller:     caller,
			documents:  docIDs,
			docSet:     docSet,
			snapshot:   snapshot,
		}
		if err := grant.Revalidate(ctx); err != nil {
			if errors.Is(err, types.ErrLegacySourceRestricted) {
				recordPortalRestriction(ctx, kb.ID)
				continue
			}
			if errors.Is(err, types.ErrPrivateKnowledgeBase) || errors.Is(err, ErrForbidden) {
				continue
			}
			recordPortalRestriction(ctx, kb.ID)
			continue
		}
		out = append(out, grant)
	}

	if requireAllRequested && selected != nil {
		if len(out) != len(selected) {
			return nil, ErrForbidden
		}
		for _, grant := range out {
			if !selected[grant.descriptor.ID] {
				return nil, ErrForbidden
			}
		}
	}
	return out, nil
}

// Revalidate checks live keyless Web identity, active user account, active
// employee eligibility, and current published-default snapshot equality.
func (g *WebPortalReadGrant) Revalidate(ctx context.Context) error {
	if ctx == nil || ctx.Value(portalWikiOperationKey{}) != nil {
		return ErrForbidden
	}
	// An output boundary must not inherit candidate-phase snapshot or account
	// facts. Revocation during retrieval must be visible in this check.
	ctx = WithoutPortalSnapshotReads(ctx)
	if g == nil || g.resolver == nil || !g.resolver.Enabled {
		return ErrForbidden
	}
	p, caller, err := g.resolver.authenticateLiveWebEmployee(ctx)
	if err != nil {
		return err
	}
	if p != g.principal || caller != g.caller {
		return ErrUnauthorized
	}
	fresh, err := loadPortalDocumentSnapshot(ctx, g.resolver.Store, true, p.ID, 0, g.descriptor.ID)
	if err != nil {
		return err
	}
	if fresh == nil || fresh.UserID != p.ID || !fresh.UserActive ||
		fresh.TenantID != g.descriptor.TenantID || fresh.KBID != g.descriptor.ID {
		return ErrForbidden
	}
	if !samePortalSnapshot(fresh, g.snapshot) {
		return ErrForbidden
	}
	docIDs, err := portalPublishedDocuments(fresh)
	if err != nil {
		return ErrForbidden
	}
	docIDs = append([]string(nil), docIDs...)
	slices.Sort(docIDs)
	if !slices.Equal(docIDs, g.documents) {
		return ErrForbidden
	}
	return nil
}

type (
	webPortalRetrievalKey   struct{}
	webPortalRetrievalScope struct {
		grant *WebPortalReadGrant
	}
)

// SearchContext binds this opaque Portal-public grant to a single-KB execution
// context for retrieval. It never installs workspace membership, MCP scope,
// WebKnowledgeReadScope, or KBGrants.
func (g *WebPortalReadGrant) SearchContext(ctx context.Context) (context.Context, error) {
	if err := g.Revalidate(ctx); err != nil {
		return nil, err
	}
	if ctx.Value(portalRetrievalKey{}) != nil ||
		ctx.Value(types.WebKnowledgeAccessContextKey) != nil ||
		ctx.Value(types.WebWorkspaceAccessContextKey) != nil ||
		ctx.Value(documentSearchContextKey{}) != nil {
		return nil, ErrForbidden
	}
	return context.WithValue(
		types.WithExecutionTenant(ctx, g.descriptor.TenantID),
		webPortalRetrievalKey{},
		webPortalRetrievalScope{grant: g},
	), nil
}

// GuardWebPortalRetrieval enforces live keyless Web Portal-public bounds before
// any retriever driver executes SQL. Unknown drivers and mixed scopes fail closed.
func GuardWebPortalRetrieval(
	ctx context.Context,
	engine types.RetrieverEngineType,
	params types.RetrieveParams,
) (types.RetrieveParams, error) {
	scope, present := ctx.Value(webPortalRetrievalKey{}).(webPortalRetrievalScope)
	if !present {
		return params, nil
	}
	if scope.grant == nil ||
		ctx.Value(portalRetrievalKey{}) != nil ||
		ctx.Value(types.WebKnowledgeAccessContextKey) != nil ||
		ctx.Value(types.WebWorkspaceAccessContextKey) != nil ||
		ctx.Value(documentSearchContextKey{}) != nil {
		return types.RetrieveParams{}, ErrDocumentFilterDenied
	}
	// Only PostgreSQL has the published-default canonical current-chunk SQL
	// predicate. An ID prefilter alone does not prove equivalent source policy.
	if engine != types.PostgresRetrieverEngineType {
		return types.RetrieveParams{}, ErrDocumentFilterDenied
	}
	if params.TopK < 1 || params.TopK > 100 ||
		len(params.Query) > 4096 ||
		len(params.KnowledgeIDs) > MaxDocumentAllowSet ||
		len(params.TagIDs) > 0 ||
		params.AdditionalParams != nil {
		return types.RetrieveParams{}, ErrDocumentFilterDenied
	}
	tenant, ok := types.TenantIDFromContext(ctx)
	if !ok || tenant != scope.grant.descriptor.TenantID {
		return types.RetrieveParams{}, ErrDocumentFilterDenied
	}
	if err := scope.grant.Revalidate(ctx); err != nil {
		return types.RetrieveParams{}, err
	}
	if len(scope.grant.documents) == 0 {
		return types.RetrieveParams{}, ErrDocumentFilterDenied
	}
	for _, id := range params.KnowledgeBaseIDs {
		if id != scope.grant.descriptor.ID {
			return types.RetrieveParams{}, ErrDocumentFilterDenied
		}
	}
	for _, id := range params.KnowledgeIDs {
		if !scope.grant.ContainsDocument(id) {
			return types.RetrieveParams{}, ErrDocumentFilterDenied
		}
	}
	params.KnowledgeBaseIDs = []string{scope.grant.descriptor.ID}
	return params, nil
}

func webPortalRetrievalTenant(ctx context.Context) (uint64, bool) {
	s, ok := ctx.Value(webPortalRetrievalKey{}).(webPortalRetrievalScope)
	if !ok || s.grant == nil {
		if target, ok := ctx.Value(webTextTargetKey{}).(*WebTextTarget); ok && target != nil {
			return target.descriptor.TenantID, true
		}
		return 0, false
	}
	return s.grant.descriptor.TenantID, true
}

func webPortalRetrievalPublic(ctx context.Context) bool {
	s, ok := ctx.Value(webPortalRetrievalKey{}).(webPortalRetrievalScope)
	return ok && s.grant != nil
}

func webPortalRetrievalHasDocuments(ctx context.Context) bool {
	s, ok := ctx.Value(webPortalRetrievalKey{}).(webPortalRetrievalScope)
	if !ok || s.grant == nil {
		target, ok := ctx.Value(webTextTargetKey{}).(*WebTextTarget)
		return ok && target != nil
	}
	return ok && s.grant != nil && len(s.grant.documents) > 0
}

func webPortalRetrievalKBHasDocuments(ctx context.Context, kb string) bool {
	s, ok := ctx.Value(webPortalRetrievalKey{}).(webPortalRetrievalScope)
	if !ok || s.grant == nil {
		target, ok := ctx.Value(webTextTargetKey{}).(*WebTextTarget)
		return ok && target != nil && target.descriptor.ID == kb
	}
	return ok && s.grant != nil && s.grant.descriptor.ID == kb && len(s.grant.documents) > 0
}

func webPortalRetrievalPublishedDefaults(ctx context.Context) bool {
	s, ok := ctx.Value(webPortalRetrievalKey{}).(webPortalRetrievalScope)
	return ok && s.grant != nil
}

func isValidWebPortalID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	if !utf8.ValidString(id) || strings.TrimSpace(id) != id {
		return false
	}
	return !strings.ContainsFunc(id, unicode.IsControl)
}
