package access

import (
	"context"
	"fmt"
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
)

// WebUserLookup loads the live user account for an authenticated Web principal.
// Satisfied directly by interfaces.UserService and interfaces.UserRepository.
type WebUserLookup interface {
	GetUserByID(ctx context.Context, id string) (*types.User, error)
}

// WebMembershipLookup loads live workspace memberships for a Web user.
// Satisfied directly by interfaces.TenantMemberService.
type WebMembershipLookup interface {
	GetMembership(ctx context.Context, userID string, tenantID uint64) (*types.TenantMember, error)
	ListByUser(ctx context.Context, userID string) ([]*types.TenantMember, error)
}

// WebTenantLookup batch-loads live workspace records.
// Satisfied directly by interfaces.TenantService and interfaces.TenantRepository.
type WebTenantLookup interface {
	GetTenantsByIDs(ctx context.Context, ids []uint64) (map[uint64]*types.Tenant, error)
}

// WebWorkspaceAccessResolver resolves read-only cross-workspace access for
// interactive Web users. Collaborators are server-side injected only; there is
// no client policy selector, admin bypass, org-share expansion, Portal public
// fallback, or synthetic API key issuance.
type WebWorkspaceAccessResolver struct {
	Users           WebUserLookup
	Members         WebMembershipLookup
	Tenants         WebTenantLookup
	knowledgePolicy WebKnowledgePolicy
}

// WithKnowledgePolicy returns a configured server-side resolver copy. Inject
// the same configured resolver into QA, history and source-file adapters so
// document policy does not depend on which Web read surface was used.
func (r *WebWorkspaceAccessResolver) WithKnowledgePolicy(policy WebKnowledgePolicy) *WebWorkspaceAccessResolver {
	if r == nil {
		return nil
	}
	configured := *r
	configured.knowledgePolicy = policy
	return &configured
}

// KnowledgePolicy returns the server-configured shared KB/document policy.
func (r *WebWorkspaceAccessResolver) KnowledgePolicy() WebKnowledgePolicy {
	if r == nil {
		return nil
	}
	return r.knowledgePolicy
}

// NewWebWorkspaceAccessResolver constructs a server-side WebWorkspaceAccessResolver.
func NewWebWorkspaceAccessResolver(
	users WebUserLookup,
	members WebMembershipLookup,
	tenants WebTenantLookup,
) *WebWorkspaceAccessResolver {
	return &WebWorkspaceAccessResolver{
		Users:   users,
		Members: members,
		Tenants: tenants,
	}
}

// WebWorkspaceGrant is an immutable, read-only authorization entry for a single
// active workspace membership. It never grants write access or mutates Caller.
type WebWorkspaceGrant struct {
	tenantID uint64
	role     types.TenantRole
}

// TenantID returns the authorized workspace ID.
func (g WebWorkspaceGrant) TenantID() uint64 { return g.tenantID }

// Role returns the user's live TenantRole in this workspace at resolution time.
// It is informational only and does not mint a write grant.
func (g WebWorkspaceGrant) Role() types.TenantRole { return g.role }

// ReadOnly always reports true for a resolved WebWorkspaceGrant.
func (g WebWorkspaceGrant) ReadOnly() bool { return g.tenantID != 0 && g.role.IsValid() }

// WebWorkspaceAccess is a server-issued, immutable, read-only workspace
// selection bound to the original Web user Principal and Caller.
//
// KnowledgeBaseFilter is strictly a request filter; actual KB and document reads
// must still run existing/future KB and DocumentReader/DocumentReadScope ACL checks.
type WebWorkspaceAccess struct {
	resolver    *WebWorkspaceAccessResolver
	scope       *types.KnowledgeScope
	legacy      bool
	mode        types.KnowledgeScopeMode
	principal   types.Principal
	caller      types.Caller
	tenantIDs   []uint64
	grants      map[uint64]WebWorkspaceGrant
	grantList   []WebWorkspaceGrant
	kbFilter    []string
	kbFilterSet map[string]struct{}
}

// IsLegacy reports whether this access was resolved from an explicit nil
// (legacy single-workspace) KnowledgeScope.
func (a *WebWorkspaceAccess) IsLegacy() bool {
	return a != nil && a.legacy
}

// Mode returns the resolved KnowledgeScopeMode, or empty string for legacy nil scope.
func (a *WebWorkspaceAccess) Mode() types.KnowledgeScopeMode {
	if a == nil {
		return ""
	}
	return a.mode
}

// Principal returns a value copy of the authenticated PrincipalWebUser.
func (a *WebWorkspaceAccess) Principal() types.Principal {
	if a == nil {
		return types.Principal{}
	}
	return a.principal
}

// Caller returns a value copy of the immutable original Caller captured at Resolve.
func (a *WebWorkspaceAccess) Caller() types.Caller {
	if a == nil {
		return types.Caller{}
	}
	return a.caller
}

// ReadOnly reports whether this grant is a valid read-only authorization.
// WebWorkspaceAccess never issues write grants.
func (a *WebWorkspaceAccess) ReadOnly() bool {
	return a != nil && len(a.tenantIDs) > 0 && a.caller.TenantID != 0 && a.principal.Type == types.PrincipalWebUser
}

// TenantIDs returns a fresh owned copy of the authorized workspace IDs.
func (a *WebWorkspaceAccess) TenantIDs() []uint64 {
	if a == nil || len(a.tenantIDs) == 0 {
		return nil
	}
	return append([]uint64(nil), a.tenantIDs...)
}

// AllowsTenant reports whether tenantID is in the authorized workspace selection.
func (a *WebWorkspaceAccess) AllowsTenant(tenantID uint64) bool {
	if a == nil || tenantID == 0 {
		return false
	}
	_, ok := a.grants[tenantID]
	return ok
}

// Workspaces returns a fresh owned copy of the authorized workspace grants.
func (a *WebWorkspaceAccess) Workspaces() []WebWorkspaceGrant {
	if a == nil || len(a.grantList) == 0 {
		return nil
	}
	return append([]WebWorkspaceGrant(nil), a.grantList...)
}

// Workspace returns the grant for tenantID if authorized.
func (a *WebWorkspaceAccess) Workspace(tenantID uint64) (WebWorkspaceGrant, bool) {
	if a == nil || tenantID == 0 {
		return WebWorkspaceGrant{}, false
	}
	g, ok := a.grants[tenantID]
	return g, ok
}

// HasKnowledgeBaseFilter reports whether the request specified an optional
// knowledge_base_ids filter.
func (a *WebWorkspaceAccess) HasKnowledgeBaseFilter() bool {
	return a != nil && len(a.kbFilter) > 0
}

// KnowledgeBaseFilter returns an owned copy of the requested knowledge_base_ids
// filter, or nil if no KB filter was specified. This is a filter only and never
// authorizes KB or document access.
func (a *WebWorkspaceAccess) KnowledgeBaseFilter() []string {
	if a == nil || len(a.kbFilter) == 0 {
		return nil
	}
	return append([]string(nil), a.kbFilter...)
}

// AllowsKnowledgeBaseFilter checks only the optional request KB filter.
// Callers must still enforce KB and DocumentReader ACL checks before reading.
func (a *WebWorkspaceAccess) AllowsKnowledgeBaseFilter(kbID string) bool {
	if a == nil || kbID == "" {
		return false
	}
	if len(a.kbFilterSet) == 0 {
		return true
	}
	_, ok := a.kbFilterSet[kbID]
	return ok
}

// MatchesContext verifies that ctx carries the exact same authenticated Web
// principal, immutable original Caller, and no API key credentials.
func (a *WebWorkspaceAccess) MatchesContext(ctx context.Context) error {
	if a == nil || len(a.tenantIDs) == 0 {
		return ErrForbidden
	}
	p, caller, err := authenticateWebPrincipal(ctx)
	if err != nil {
		return err
	}
	if p != a.principal || caller != a.caller {
		return ErrUnauthorized
	}
	return nil
}

// Revalidate re-checks context identity and reloads live user, membership, and
// workspace facts to detect revocations or account/workspace deactivation.
func (a *WebWorkspaceAccess) Revalidate(ctx context.Context) error {
	if a == nil || a.resolver == nil {
		return ErrForbidden
	}
	if err := a.MatchesContext(ctx); err != nil {
		return err
	}
	fresh, err := a.resolver.Resolve(ctx, a.scope)
	if err != nil {
		return err
	}
	if !sameWebWorkspaceAccess(a, fresh) {
		return ErrForbidden
	}
	return nil
}

// Context attaches this read-only workspace access to ctx without changing the
// authenticated Caller or execution tenant.
func (a *WebWorkspaceAccess) Context(ctx context.Context) (context.Context, error) {
	if err := a.MatchesContext(ctx); err != nil {
		return nil, err
	}
	return context.WithValue(ctx, types.WebWorkspaceAccessContextKey, a), nil
}

// WebWorkspaceAccessFromContext extracts and identity-validates WebWorkspaceAccess
// from ctx. It never authorizes without a matching PrincipalWebUser and Caller.
func WebWorkspaceAccessFromContext(ctx context.Context) (*WebWorkspaceAccess, error) {
	if ctx == nil {
		return nil, ErrUnauthorized
	}
	access, ok := ctx.Value(types.WebWorkspaceAccessContextKey).(*WebWorkspaceAccess)
	if !ok || access == nil {
		return nil, ErrForbidden
	}
	if err := access.MatchesContext(ctx); err != nil {
		return nil, err
	}
	return access, nil
}

// Resolve validates the authenticated Web caller, live user, active memberships,
// and active tenants, returning an immutable, read-only WebWorkspaceAccess.
//
// A nil scope explicitly resolves in legacy single-workspace mode (current
// workspace only) and never expands to all accessible workspaces. Unauthorized,
// disabled, or missing selections fail closed without leaking workspace metadata.
func (r *WebWorkspaceAccessResolver) Resolve(
	ctx context.Context,
	scope *types.KnowledgeScope,
) (*WebWorkspaceAccess, error) {
	if r == nil {
		return nil, ErrForbidden
	}
	return r.resolveWithReaders(ctx, scope, r.Users, r.Members, r.Tenants)
}

func (r *WebWorkspaceAccessResolver) resolveWithReaders(ctx context.Context, scope *types.KnowledgeScope,
	users WebUserLookup, members WebMembershipLookup, tenantReader WebTenantLookup,
) (*WebWorkspaceAccess, error) {
	if r == nil || users == nil || members == nil || tenantReader == nil {
		return nil, ErrForbidden
	}
	p, caller, err := authenticateWebPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	var normalized *types.KnowledgeScope
	legacy := scope.IsLegacy()
	if !legacy {
		normalized, err = scope.Normalize()
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrForbidden, err)
		}
	}

	user, err := users.GetUserByID(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	if user == nil || user.ID != p.ID || !user.IsActive || user.DeletedAt.Valid {
		return nil, ErrForbidden
	}

	currentMember, err := members.GetMembership(ctx, p.ID, caller.TenantID)
	if err != nil {
		return nil, err
	}
	if !isActiveWebMembership(currentMember, p.ID, caller.TenantID) {
		return nil, ErrForbidden
	}
	if currentMember.Role != caller.Role {
		// Never hand an ACL policy a stale higher role from authentication.
		// Caller stays immutable; a new authenticated request must refresh it.
		return nil, ErrForbidden
	}

	var orderedGrants []WebWorkspaceGrant
	switch {
	case legacy, normalized.Mode == types.KnowledgeScopeModeCurrentWorkspace:
		tenants, err := tenantReader.GetTenantsByIDs(ctx, []uint64{caller.TenantID})
		if err != nil {
			return nil, err
		}
		if !isActiveWebTenant(tenants[caller.TenantID], caller.TenantID) {
			return nil, ErrForbidden
		}
		orderedGrants = []WebWorkspaceGrant{{
			tenantID: caller.TenantID,
			role:     currentMember.Role,
		}}

	case normalized.Mode == types.KnowledgeScopeModeSelected:
		orderedGrants, err = r.resolveSelectedWorkspacesWithReaders(
			ctx, p.ID, caller.TenantID, currentMember, normalized.TenantIDs, members, tenantReader,
		)
		if err != nil {
			return nil, err
		}

	case normalized.Mode == types.KnowledgeScopeModeAllAccessibleWorkspaces:
		orderedGrants, err = r.resolveAllAccessibleWorkspacesWithReaders(ctx, p.ID, caller.TenantID, members, tenantReader)
		if err != nil {
			return nil, err
		}

	default:
		return nil, ErrForbidden
	}

	if len(orderedGrants) == 0 {
		return nil, ErrForbidden
	}

	tenantIDs := make([]uint64, 0, len(orderedGrants))
	grantMap := make(map[uint64]WebWorkspaceGrant, len(orderedGrants))
	for _, g := range orderedGrants {
		tenantIDs = append(tenantIDs, g.tenantID)
		grantMap[g.tenantID] = g
	}

	var mode types.KnowledgeScopeMode
	var kbFilter []string
	var kbFilterSet map[string]struct{}
	if normalized != nil {
		mode = normalized.Mode
		if len(normalized.KnowledgeBaseIDs) > 0 {
			kbFilter = append([]string(nil), normalized.KnowledgeBaseIDs...)
			kbFilterSet = make(map[string]struct{}, len(kbFilter))
			for _, id := range kbFilter {
				kbFilterSet[id] = struct{}{}
			}
		}
	}

	return &WebWorkspaceAccess{
		resolver:    r,
		scope:       normalized.Clone(),
		legacy:      legacy,
		mode:        mode,
		principal:   p,
		caller:      caller,
		tenantIDs:   tenantIDs,
		grants:      grantMap,
		grantList:   append([]WebWorkspaceGrant(nil), orderedGrants...),
		kbFilter:    kbFilter,
		kbFilterSet: kbFilterSet,
	}, nil
}

func (r *WebWorkspaceAccessResolver) resolveSelectedWorkspacesWithReaders(
	ctx context.Context,
	userID string,
	currentTenantID uint64,
	currentMember *types.TenantMember,
	selectedIDs []uint64,
	members WebMembershipLookup, tenantReader WebTenantLookup,
) ([]WebWorkspaceGrant, error) {
	if len(selectedIDs) == 0 {
		return nil, ErrForbidden
	}

	grants := make([]WebWorkspaceGrant, 0, len(selectedIDs))
	lookupTenants := make([]uint64, 0, len(selectedIDs)+1)
	includesCurrent := false

	for _, tenantID := range selectedIDs {
		if tenantID == 0 {
			return nil, ErrForbidden
		}
		var member *types.TenantMember
		if tenantID == currentTenantID {
			includesCurrent = true
			member = currentMember
		} else {
			var err error
			member, err = members.GetMembership(ctx, userID, tenantID)
			if err != nil {
				return nil, err
			}
			if !isActiveWebMembership(member, userID, tenantID) {
				return nil, ErrForbidden
			}
		}
		lookupTenants = append(lookupTenants, tenantID)
		grants = append(grants, WebWorkspaceGrant{
			tenantID: tenantID,
			role:     member.Role,
		})
	}

	if !includesCurrent {
		lookupTenants = append(lookupTenants, currentTenantID)
	}

	tenants, err := tenantReader.GetTenantsByIDs(ctx, lookupTenants)
	if err != nil {
		return nil, err
	}
	if !isActiveWebTenant(tenants[currentTenantID], currentTenantID) {
		return nil, ErrForbidden
	}
	for _, tenantID := range selectedIDs {
		if !isActiveWebTenant(tenants[tenantID], tenantID) {
			return nil, ErrForbidden
		}
	}
	return grants, nil
}

func (r *WebWorkspaceAccessResolver) resolveAllAccessibleWorkspacesWithReaders(
	ctx context.Context,
	userID string,
	currentTenantID uint64,
	members WebMembershipLookup, tenantReader WebTenantLookup,
) ([]WebWorkspaceGrant, error) {
	memberships, err := members.ListByUser(ctx, userID)
	if err != nil {
		return nil, err
	}

	seen := make(map[uint64]struct{}, len(memberships))
	activeMembers := make([]*types.TenantMember, 0, len(memberships))
	candidateIDs := make([]uint64, 0, len(memberships))
	hasCurrent := false

	for _, m := range memberships {
		if m == nil {
			continue
		}
		if m.UserID != userID {
			return nil, ErrForbidden
		}
		if m.TenantID == 0 || m.Status != types.TenantMemberStatusActive || m.DeletedAt.Valid || !m.Role.IsValid() {
			continue
		}
		if _, dup := seen[m.TenantID]; dup {
			continue
		}
		seen[m.TenantID] = struct{}{}
		if m.TenantID == currentTenantID {
			hasCurrent = true
		}
		activeMembers = append(activeMembers, m)
		candidateIDs = append(candidateIDs, m.TenantID)
	}

	if !hasCurrent {
		return nil, ErrForbidden
	}

	tenants, err := tenantReader.GetTenantsByIDs(ctx, candidateIDs)
	if err != nil {
		return nil, err
	}
	if !isActiveWebTenant(tenants[currentTenantID], currentTenantID) {
		return nil, ErrForbidden
	}

	grants := make([]WebWorkspaceGrant, 0, len(activeMembers))
	for _, m := range activeMembers {
		if !isActiveWebTenant(tenants[m.TenantID], m.TenantID) {
			continue
		}
		grants = append(grants, WebWorkspaceGrant{
			tenantID: m.TenantID,
			role:     m.Role,
		})
	}
	if len(grants) == 0 {
		return nil, ErrForbidden
	}
	return grants, nil
}

func authenticateWebPrincipal(ctx context.Context) (types.Principal, types.Caller, error) {
	if ctx == nil {
		return types.Principal{}, types.Caller{}, ErrUnauthorized
	}
	p, ok := ctx.Value(types.PrincipalContextKey).(types.Principal)
	if !ok ||
		p.Type != types.PrincipalWebUser ||
		p.ID == "" ||
		strings.TrimSpace(p.ID) != p.ID ||
		types.IsSyntheticUserID(p.ID) {
		return types.Principal{}, types.Caller{}, ErrUnauthorized
	}
	caller, hasCaller := ctx.Value(types.CallerContextKey).(types.Caller)
	if !hasCaller {
		// Strict Web access requires an identity captured by authentication.
		// Legacy execution keys must not synthesize a new authenticated caller.
		return types.Principal{}, types.Caller{}, ErrUnauthorized
	}
	if caller.UserID == "" || caller.TenantID == 0 || !caller.Role.IsValid() || caller.UserID != p.ID {
		return types.Principal{}, types.Caller{}, ErrUnauthorized
	}
	if uid, hasUID := types.UserIDFromContext(ctx); hasUID && uid != p.ID {
		return types.Principal{}, types.Caller{}, ErrUnauthorized
	}
	ctxUser, hasUser := ctx.Value(types.UserContextKey).(*types.User)
	if hasUser && ctxUser != nil && ctxUser.ID != p.ID {
		return types.Principal{}, types.Caller{}, ErrUnauthorized
	}
	_, keyed := types.TenantAPIKeyScopeFromContext(ctx)
	if keyed || ctx.Value(types.TenantAPIKeyScopeContextKey) != nil {
		return types.Principal{}, types.Caller{}, ErrForbidden
	}
	if _, audited := types.AuditAPIKeyFromContext(ctx); audited {
		return types.Principal{}, types.Caller{}, ErrForbidden
	}
	return p, caller.Normalize(), nil
}

func isActiveWebMembership(m *types.TenantMember, userID string, tenantID uint64) bool {
	return m != nil &&
		tenantID != 0 &&
		m.UserID == userID &&
		m.TenantID == tenantID &&
		m.Status == types.TenantMemberStatusActive &&
		!m.DeletedAt.Valid &&
		m.Role.IsValid()
}

func isActiveWebTenant(t *types.Tenant, tenantID uint64) bool {
	return t != nil &&
		tenantID != 0 &&
		t.ID == tenantID &&
		!t.DeletedAt.Valid &&
		strings.EqualFold(strings.TrimSpace(t.Status), "active")
}

func sameWebWorkspaceAccess(a, b *WebWorkspaceAccess) bool {
	if a == nil || b == nil {
		return false
	}
	if a.legacy != b.legacy || a.mode != b.mode || a.principal != b.principal || a.caller != b.caller {
		return false
	}
	if len(a.grantList) > len(b.grantList) {
		return false
	}
	// Newly granted spaces belong to the next round. They neither widen this
	// immutable selection nor invalidate still-authorized in-flight evidence.
	// Compare by identity so repository ordering is not an authorization rule.
	for _, grant := range a.grantList {
		if fresh, ok := b.grants[grant.tenantID]; !ok || grant != fresh {
			return false
		}
	}
	if len(a.kbFilter) != len(b.kbFilter) {
		return false
	}
	for i := range a.kbFilter {
		if a.kbFilter[i] != b.kbFilter[i] {
			return false
		}
	}
	return true
}
