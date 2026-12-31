package access

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	secutils "github.com/Tencent/WeKnora/internal/utils"
)

// WebMessageFileDeps are server-injected collaborators used to reauthorize
// source files referenced by a scoped Web message. They are never populated
// from request data. Policy may be nil, which preserves the inherited
// KB/document rules; a non-nil policy is the server ACL seam.
type WebMessageFileDeps struct {
	Resolver       *WebWorkspaceAccessResolver
	KnowledgeBases WebKnowledgeLookup
	Documents      WebDocumentLookup
	Bindings       interfaces.KBResourceLookup
	FileBindings   interfaces.MessageFileBindingLookup
	Policy         WebKnowledgePolicy
}

// WebScopedMessageDeps are the server-injected collaborators required to
// reauthorize any persisted message carrying a KnowledgeScope snapshot. They
// are shared by source-file access and message-body reads; request data never
// populates them. Policy may be nil only when document ACL reads are disabled;
// with ACL enabled a nil policy fails closed.
type WebScopedMessageDeps struct {
	Resolver       *WebWorkspaceAccessResolver
	KnowledgeBases WebKnowledgeLookup
	Documents      WebDocumentLookup
	Policy         WebKnowledgePolicy
	// StreamProofNotFound classifies server-owned lookup errors for stream
	// diagnostics only. It never changes authorization or public errors.
	StreamProofNotFound func(error) bool
}

// authorizeScopedMessage re-resolves live workspace access using the original
// authenticated Web principal and immutable Caller, then proves the persisted
// message's verified full evidence closure in the exact current KB/document
// read scope. API keys, embed/IM principals, disabled users, revoked
// memberships, unverified or interrupted turns and legacy-unmarked messages
// all fail closed without any Portal, org-share or shared-agent fallback.
type authorizedScopedMessage struct {
	ctx       context.Context
	workspace *WebWorkspaceAccess
	scope     *WebKnowledgeReadScope
	kbs       map[string]*types.KnowledgeBase
	evidence  types.References
}

// webKnowledgePolicyGetter is implemented by resolvers configured with a
// server ACL policy on newer branches. It is optional here so the shared
// authorizer uses the resolver policy whenever present while remaining
// compatible with resolvers that only accept an explicit dependency policy.
type webKnowledgePolicyGetter interface {
	KnowledgePolicy() WebKnowledgePolicy
}

func effectiveWebKnowledgePolicy(
	resolver any, policy WebKnowledgePolicy,
) WebKnowledgePolicy {
	if policy != nil || resolver == nil {
		return policy
	}
	if getter, ok := resolver.(webKnowledgePolicyGetter); ok {
		return getter.KnowledgePolicy()
	}
	return nil
}

func authorizeScopedMessage(
	ctx context.Context, message *types.Message, deps WebScopedMessageDeps, diag proofDiagnostics,
) (*authorizedScopedMessage, error) {
	caller := types.CallerFromContext(ctx)
	if caller.TenantID == 0 || caller.UserID == "" {
		diag.failure(ctx, stepCaller, detailNone, ErrUnauthorized)
		return nil, ErrUnauthorized
	}
	if message == nil || message.ExecutionContext.KnowledgeScope == nil {
		diag.failure(ctx, stepMessage, detailInvalidShape, ErrForbidden)
		return nil, ErrForbidden
	}
	if deps.Resolver == nil || deps.KnowledgeBases == nil || deps.Documents == nil {
		diag.failure(ctx, stepDependencies, detailNone, ErrForbidden)
		return nil, ErrForbidden
	}
	normalized, err := message.ExecutionContext.KnowledgeScope.Normalize()
	if err != nil {
		diag.failure(ctx, stepNormalize, detailInvalidShape, err)
		return nil, ErrForbidden
	}
	policy := effectiveWebKnowledgePolicy(deps.Resolver, deps.Policy)
	if policy == nil {
		gate, ok := deps.Documents.(interface{ DocumentACLReadEnabled() bool })
		if ok && gate.DocumentACLReadEnabled() {
			diag.failure(ctx, stepPolicy, detailNone, ErrForbidden)
			return nil, ErrForbidden
		}
	}
	ws, err := deps.Resolver.Resolve(ctx, normalized)
	if err != nil {
		diag.failure(ctx, stepResolve, detailNone, err)
		return nil, opaqueWebAccessError(err)
	}
	if !ws.ReadOnly() {
		diag.failure(ctx, stepWorkspaceMode, detailNone, ErrForbidden)
		return nil, ErrForbidden
	}
	liveCtx, err := ws.Context(ctx)
	if err != nil {
		diag.failure(ctx, stepWorkspaceCtx, detailNone, err)
		return nil, opaqueWebAccessError(err)
	}

	// Only a completed assistant turn with the server-written verified proof
	// has replay authority. The stored scope is a selection hint, never proof.
	execution := message.ExecutionContext
	if message.Role == "user" || !message.IsCompleted || !execution.KnowledgeEvidenceVerified {
		diag.failure(liveCtx, stepEvidence, detailInvalidShape, ErrForbidden)
		return nil, ErrForbidden
	}
	evidence := execution.KnowledgeEvidence

	kbByID, err := loadScopedMessageKBs(liveCtx, message, normalized, WebMessageFileDeps{
		KnowledgeBases: deps.KnowledgeBases, Documents: deps.Documents,
	}, diag)
	if err != nil {
		return nil, err
	}
	kbs := make([]*types.KnowledgeBase, 0, len(kbByID))
	for _, kb := range kbByID {
		kbs = append(kbs, kb)
	}
	scope, err := NewWebKnowledgeReadScope(liveCtx, ws, kbs, deps.KnowledgeBases, policy, deps.Documents)
	if err != nil {
		diag.failure(liveCtx, stepNewScope, detailNone, err)
		return nil, opaqueWebAccessError(err)
	}
	if len(evidence) > 0 {
		if err := scope.CheckReferences(liveCtx, evidence); err != nil {
			diag.failure(liveCtx, stepCheckRefs, detailNone, err)
			return nil, opaqueWebAccessError(err)
		}
		if err := checkEvidenceMetadata(liveCtx, evidence, deps.Documents, diag); err != nil {
			return nil, err
		}
	}
	// Every displayed citation (including derived nested sources) must lie
	// inside the complete verified evidence closure for the same document
	// binding. A proven empty closure cannot back any cited source.
	if err := checkCitedReferencesInEvidence(message.KnowledgeReferences, evidence); err != nil {
		diag.failure(liveCtx, stepCitedRefs, detailEvidenceMismatch, err)
		return nil, err
	}
	if err := scope.ValidateOutput(liveCtx); err != nil {
		diag.failure(liveCtx, stepValidateOutput, detailNone, err)
		return nil, opaqueWebAccessError(err)
	}
	scopedCtx, err := scope.Context(liveCtx)
	if err != nil {
		diag.failure(liveCtx, stepScopeContext, detailNone, err)
		return nil, opaqueWebAccessError(err)
	}
	return &authorizedScopedMessage{
		ctx: scopedCtx, workspace: ws, scope: scope, kbs: kbByID, evidence: evidence,
	}, nil
}

// AuthorizeScopedMessage is the shared read authorization seam for stored
// messages carrying a KnowledgeScope snapshot. It revalidates live Web
// workspace membership and exact current KB/document read scope against the
// complete server-verified evidence closure (not the displayed citations) and
// returns the context with a fresh live WebKnowledgeReadScope attached. A
// verified empty closure with no citations is allowed for body-only callers.
func AuthorizeScopedMessage(
	ctx context.Context, message *types.Message, deps WebScopedMessageDeps,
) (context.Context, *WebKnowledgeReadScope, error) {
	return authorizeScopedMessageContext(ctx, message, deps, proofDiagnostics{})
}

func authorizeScopedMessageContext(
	ctx context.Context, message *types.Message, deps WebScopedMessageDeps, diag proofDiagnostics,
) (context.Context, *WebKnowledgeReadScope, error) {
	auth, err := authorizeScopedMessage(ctx, message, deps, diag)
	if err != nil {
		return nil, nil, err
	}
	return auth.ctx, auth.scope, nil
}

// IsScopedMessage reports whether the persisted message carries the
// server-written cross-workspace selection memo. The memo is not proof; it
// only routes access to the strict live reauthorization path.
func IsScopedMessage(message *types.Message) bool {
	return message != nil && message.ExecutionContext.KnowledgeScope != nil
}

// ResolveWebMessageFile authorizes a message source file for a message that
// carries a KnowledgeScope snapshot. Live workspace membership, exact
// KB/document read scope, stored references and persistent resource bindings
// are all required; there is no Portal, org-share or shared-agent fallback.
func ResolveWebMessageFile(
	ctx context.Context,
	message *types.Message,
	reference string,
	catalog FileCatalog,
	deps WebMessageFileDeps,
) (FileAccess, error) {
	var empty FileAccess
	caller := types.CallerFromContext(ctx)
	if caller.TenantID == 0 || caller.UserID == "" {
		return empty, ErrUnauthorized
	}
	if message == nil || message.ExecutionContext.KnowledgeScope == nil {
		return empty, ErrForbidden
	}
	if deps.Bindings == nil || deps.FileBindings == nil {
		return empty, ErrForbidden
	}

	// The requested reference must be present in persisted message evidence.
	// Tool arguments remain non-evidence; only stored rendering/reference fields
	// qualify.
	if !MessageReferencesFile(message, reference) {
		return empty, ErrForbidden
	}
	handle, ok := types.ParseResourcePath(reference)
	if !ok {
		return empty, ErrForbidden
	}

	// A source file can only be backed by a displayed source whose round proof
	// is non-empty; a proven empty closure cannot back any cited source.
	if len(message.ExecutionContext.KnowledgeEvidence) == 0 || len(message.KnowledgeReferences) == 0 {
		return empty, ErrForbidden
	}
	auth, err := authorizeScopedMessage(ctx, message, WebScopedMessageDeps{
		Resolver: deps.Resolver, KnowledgeBases: deps.KnowledgeBases,
		Documents: deps.Documents, Policy: deps.Policy,
	}, proofDiagnostics{})
	if err != nil {
		return empty, err
	}
	liveCtx, ws, scope, kbByID := auth.ctx, auth.workspace, auth.scope, auth.kbs
	if len(kbByID) == 0 {
		return empty, ErrForbidden
	}
	// Resolve the logical reference to its stored owner before any storage
	// access. A raw locator without a catalog identity cannot prove a binding.
	file, resource, err := resolveFile(liveCtx, catalog, reference)
	if err != nil {
		return empty, opaqueWebAccessError(err)
	}
	if resource == nil || resource.TenantID == 0 || !ws.AllowsTenant(resource.TenantID) {
		return empty, ErrForbidden
	}

	// Every document in the message closure that exposes this exact handle must
	// be a live, in-scope document bound to the resource's KB. At least one
	// matching live document and explicit binding is required.
	bound := false
	seenDocs := map[string]struct{}{}
	var checkRef func(*types.SearchResult) error
	checkRef = func(ref *types.SearchResult) error {
		if ref == nil {
			return ErrForbidden
		}
		if searchResultHasResourceHandle(ref, handle) {
			if _, checked := seenDocs[ref.KnowledgeID]; !checked {
				seenDocs[ref.KnowledgeID] = struct{}{}
				row, lookupErr := deps.Documents.GetKnowledgeByIDOnly(liveCtx, ref.KnowledgeID)
				if lookupErr != nil {
					return opaqueWebAccessError(lookupErr)
				}
				if row == nil || row.ID != ref.KnowledgeID || row.KnowledgeBaseID != ref.KnowledgeBaseID ||
					row.TenantID != resource.TenantID {
					return ErrForbidden
				}
				if checkErr := scope.CheckDocument(liveCtx, row); checkErr != nil {
					return opaqueWebAccessError(checkErr)
				}
				kb, ok := kbByID[row.KnowledgeBaseID]
				if !ok || kb.TenantID != row.TenantID {
					return ErrForbidden
				}
				kbBound, bindErr := deps.Bindings.IsReferencedByKnowledgeBase(
					liveCtx, resource.TenantID, row.KnowledgeBaseID, reference)
				if bindErr != nil {
					return opaqueWebAccessError(bindErr)
				}
				if !kbBound {
					return ErrForbidden
				}
				origins, originErr := deps.FileBindings.GetMessageFileBindings(
					liveCtx, resource.TenantID, reference, message.ID)
				if originErr != nil {
					return opaqueWebAccessError(originErr)
				}
				if origins == nil || !containsString(origins.KnowledgeBaseIDs, row.KnowledgeBaseID) {
					return ErrForbidden
				}
				bound = true
			}
		}
		for _, source := range ref.CitationSources {
			if err := checkRef(source); err != nil {
				return err
			}
		}
		return nil
	}
	for _, ref := range message.KnowledgeReferences {
		if err := checkRef(ref); err != nil {
			return empty, err
		}
	}
	if !bound {
		return empty, ErrForbidden
	}

	// Validate the observed closure and selection stability before storage is
	// allowed to open.
	if err := scope.ValidateOutput(liveCtx); err != nil {
		return empty, opaqueWebAccessError(err)
	}
	if err := secutils.ValidateStoragePathTenant(file.Path, resource.TenantID); err != nil {
		return empty, ErrForbidden
	}

	file.OwnerTenantID = resource.TenantID
	file.StorageBackendID = resource.StorageBackendID
	return file, nil
}

func loadScopedMessageKBs(
	ctx context.Context,
	message *types.Message,
	scope *types.KnowledgeScope,
	deps WebMessageFileDeps,
	diag proofDiagnostics,
) (map[string]*types.KnowledgeBase, error) {
	kbIDs := map[string]struct{}{}
	var addRefKBs func(types.References) error
	seenRef := map[string]struct{}{}
	addRefKBs = func(refs types.References) error {
		for _, ref := range refs {
			if ref == nil || ref.KnowledgeID == "" || ref.KnowledgeBaseID == "" {
				diag.failure(ctx, stepLoadDocument, detailInvalidShape, ErrForbidden)
				return ErrForbidden
			}
			if _, seen := seenRef[ref.KnowledgeID]; !seen {
				seenRef[ref.KnowledgeID] = struct{}{}
				row, err := deps.Documents.GetKnowledgeByIDOnly(ctx, ref.KnowledgeID)
				if err != nil {
					mapped := diag.readError(err)
					diag.failure(ctx, stepLoadDocument, detailNone, err)
					return mapped
				}
				if row == nil || row.ID != ref.KnowledgeID || row.KnowledgeBaseID != ref.KnowledgeBaseID {
					diag.lookupFailure(ctx, stepLoadDocument, nil, row == nil)
					return ErrForbidden
				}
				kbIDs[row.KnowledgeBaseID] = struct{}{}
			}
			if err := addRefKBs(ref.CitationSources); err != nil {
				return err
			}
		}
		return nil
	}
	if err := addRefKBs(message.KnowledgeReferences); err != nil {
		return nil, err
	}
	if message.ExecutionContext.KnowledgeEvidenceVerified {
		if err := addRefKBs(message.ExecutionContext.KnowledgeEvidence); err != nil {
			return nil, err
		}
	}
	// A stored snapshot KB filter is part of the selection memo. Reject forged
	// or no-longer-live filter entries rather than silently ignoring them.
	for _, id := range scope.KnowledgeBaseIDs {
		kb, err := deps.KnowledgeBases.GetKnowledgeBaseByIDOnly(ctx, id)
		if err != nil || kb == nil || kb.ID != id {
			mapped := ErrForbidden
			if err != nil && diag.preserveReadCause {
				mapped = diag.lookupError(err)
			}
			diag.lookupFailure(ctx, stepLoadKBFilter, err, kb == nil)
			return nil, mapped
		}
		kbIDs[id] = struct{}{}
	}
	out := make(map[string]*types.KnowledgeBase, len(kbIDs))
	for id := range kbIDs {
		kb, err := deps.KnowledgeBases.GetKnowledgeBaseByIDOnly(ctx, id)
		if err != nil {
			mapped := diag.readError(err)
			diag.failure(ctx, stepLoadKB, detailNone, err)
			return nil, mapped
		}
		if kb == nil || kb.ID != id {
			diag.lookupFailure(ctx, stepLoadKB, nil, kb == nil)
			return nil, ErrForbidden
		}
		out[id] = kb
	}
	return out, nil
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// checkEvidenceMetadata binds each verified evidence entry to the live
// document's tenant and source revision metadata. The snapshot must carry both
// server-written fields; missing or mismatched values fail closed.
func checkEvidenceMetadata(
	ctx context.Context, evidence types.References, documents WebDocumentLookup, diag proofDiagnostics,
) error {
	var check func(*types.SearchResult) error
	check = func(ref *types.SearchResult) error {
		if ref == nil || ref.KnowledgeID == "" || ref.KnowledgeBaseID == "" {
			diag.failure(ctx, stepEvidenceMeta, detailInvalidShape, ErrForbidden)
			return ErrForbidden
		}
		row, err := documents.GetKnowledgeByIDOnly(ctx, ref.KnowledgeID)
		if err != nil || row == nil || row.ID != ref.KnowledgeID || row.KnowledgeBaseID != ref.KnowledgeBaseID {
			mapped := ErrForbidden
			if err != nil && diag.preserveReadCause {
				mapped = diag.lookupError(err)
			}
			diag.lookupFailure(ctx, stepEvidenceMeta, err, row == nil)
			return mapped
		}
		stamp := ref.Metadata["web_source_updated_at"]
		owner := ref.Metadata["tenant_id"]
		if stamp == "" || owner == "" ||
			stamp != row.UpdatedAt.UTC().Format(time.RFC3339Nano) ||
			owner != strconv.FormatUint(row.TenantID, 10) {
			diag.failure(ctx, stepEvidenceMeta, detailEvidenceMismatch, ErrForbidden)
			return ErrForbidden
		}
		for _, source := range ref.CitationSources {
			if err := check(source); err != nil {
				return err
			}
		}
		return nil
	}
	for _, ref := range evidence {
		if err := check(ref); err != nil {
			return err
		}
	}
	return nil
}

// checkCitedReferencesInEvidence requires every displayed citation (including
// its nested citation sources) to appear in the server-verified full observed
// evidence closure for the same document binding. Content and citation-only
// fields may differ, but the identity cannot be invented outside the closure.
func checkCitedReferencesInEvidence(cited, evidence types.References) error {
	known := map[string]*types.SearchResult{}
	for _, ref := range evidence {
		if ref == nil || ref.KnowledgeID == "" || ref.KnowledgeBaseID == "" {
			return ErrForbidden
		}
		if previous, exists := known[ref.KnowledgeID]; exists && previous.KnowledgeBaseID != ref.KnowledgeBaseID {
			return ErrForbidden
		}
		known[ref.KnowledgeID] = ref
	}
	var check func(*types.SearchResult) error
	check = func(ref *types.SearchResult) error {
		if ref == nil || ref.KnowledgeID == "" || ref.KnowledgeBaseID == "" {
			return ErrForbidden
		}
		source, ok := known[ref.KnowledgeID]
		if !ok || source.KnowledgeBaseID != ref.KnowledgeBaseID {
			return ErrForbidden
		}
		// The full server closure supplies mandatory owner/version authority.
		// Display references may omit it, but may never contradict it.
		for _, key := range []string{"tenant_id", "web_source_updated_at"} {
			if value := ref.Metadata[key]; value != "" && value != source.Metadata[key] {
				return ErrForbidden
			}
		}
		for _, source := range ref.CitationSources {
			if err := check(source); err != nil {
				return err
			}
		}
		return nil
	}
	for _, ref := range cited {
		if err := check(ref); err != nil {
			return err
		}
	}
	return nil
}

func opaqueWebAccessError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrUnauthorized):
		return ErrUnauthorized
	case errors.Is(err, ErrNotFound):
		return ErrNotFound
	default:
		return ErrForbidden
	}
}
