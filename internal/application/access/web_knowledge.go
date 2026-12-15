package access

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
)

// WebDocumentSelection distinguishes inherited access, an explicit allow-set,
// and DENY_ALL. An empty explicit set never means inherited/full-KB access.
type WebDocumentSelection struct {
	Mode string
	IDs  []string
}

const (
	// WebDocumentsInherit applies existing workspace and KB read rules.
	WebDocumentsInherit = "inherit"
	// WebDocumentsSelected permits only an explicit nonempty document set.
	WebDocumentsSelected = "selected"
	// WebDocumentsNone denies all documents, including whole-KB search.
	WebDocumentsNone = "none"
)

// WebKnowledgePolicy is the server-side ACL seam shared by selection, tools
// and evidence checks. Implementations may further restrict an existing
// workspace grant; they cannot grant another workspace. A nil policy uses the
// current inherited KB/document rules, including private KB ownership and
// document lifecycle checks below. Portal/public policy is never consulted.
type WebKnowledgePolicy interface {
	CheckKnowledgeBaseRead(context.Context, types.Caller, *types.KnowledgeBase) error
	ResolveDocuments(context.Context, types.Caller, *types.KnowledgeBase) (WebDocumentSelection, error)
}

// WebKnowledgeLookup loads authoritative KB ownership and lifecycle facts.
type WebKnowledgeLookup interface {
	GetKnowledgeBaseByIDOnly(context.Context, string) (*types.KnowledgeBase, error)
}

// WebDocumentLookup loads authoritative document ownership and lifecycle facts.
type WebDocumentLookup interface {
	GetKnowledgeByIDOnly(context.Context, string) (*types.Knowledge, error)
}

// WebKnowledgeReadScope is an exact, read-only KB scope selected by the server
// after agent/request intersection. Its workspace and ACL facts are reloaded
// at every boundary. It never becomes a tenant role or a write grant.
type WebKnowledgeReadScope struct {
	workspaces         *WebWorkspaceAccess
	kbs                map[string]uint64
	lookup             WebKnowledgeLookup
	policy             WebKnowledgePolicy
	selections         map[string]WebDocumentSelection
	documents          WebDocumentLookup
	observedMu         sync.Mutex
	observed           map[string]webDocumentBinding
	observationVersion uint64
	coverageIncomplete bool
	graphSlots         chan struct{}
}

// ErrWebKnowledgeCoverageIncomplete prevents partial search from appearing complete.
var ErrWebKnowledgeCoverageIncomplete = errors.New("authorized knowledge coverage is incomplete; retry this question")

// RecordCoverageFailure is sticky for this round: later successful tools cannot
// turn an incomplete search into an apparently complete model answer.
func (s *WebKnowledgeReadScope) RecordCoverageFailure() {
	if s == nil {
		return
	}
	s.observedMu.Lock()
	s.coverageIncomplete = true
	s.observedMu.Unlock()
}

type webDocumentBinding struct {
	tenant  uint64
	kb      string
	updated time.Time
}

// NewWebKnowledgeReadScope intersects exact KB owners with live workspace and document grants.
func NewWebKnowledgeReadScope(ctx context.Context, workspaces *WebWorkspaceAccess, kbs []*types.KnowledgeBase,
	lookup WebKnowledgeLookup, policy WebKnowledgePolicy,
	documents ...WebDocumentLookup,
) (*WebKnowledgeReadScope, error) {
	if workspaces == nil || lookup == nil {
		return nil, ErrForbidden
	}
	if err := workspaces.Revalidate(ctx); err != nil {
		return nil, err
	}
	if policy == nil && workspaces.resolver != nil {
		policy = workspaces.resolver.KnowledgePolicy()
	}
	s := &WebKnowledgeReadScope{workspaces: workspaces, kbs: map[string]uint64{}, lookup: lookup, policy: policy}
	s.graphSlots = make(chan struct{}, 4)
	s.observed = map[string]webDocumentBinding{}
	s.selections = map[string]WebDocumentSelection{}
	if len(documents) > 0 {
		s.documents = documents[0]
	}
	for _, kb := range kbs {
		if err := s.checkLoadedKB(ctx, kb); err != nil {
			return nil, err
		}
		s.kbs[kb.ID] = kb.TenantID
		selection, err := s.Documents(ctx, kb.ID, kb.TenantID)
		if err != nil {
			return nil, err
		}
		s.selections[kb.ID] = selection
	}
	return s, nil
}

func (s *WebKnowledgeReadScope) checkLoadedKB(ctx context.Context, kb *types.KnowledgeBase) error {
	if s == nil || s.workspaces == nil || kb == nil || kb.ID == "" || kb.DeletedAt.Valid || kb.IsTemporary ||
		!s.workspaces.AllowsTenant(kb.TenantID) || !s.workspaces.AllowsKnowledgeBaseFilter(kb.ID) ||
		kb.PrivateOwnerID != "" && kb.PrivateOwnerID != s.workspaces.Caller().UserID {
		return ErrForbidden
	}
	if err := s.workspaces.Revalidate(ctx); err != nil {
		return err
	}
	if s.policy != nil {
		return s.policy.CheckKnowledgeBaseRead(ctx, s.workspaces.Caller(), kb)
	}
	return nil
}

// Context attaches the server-only proof after live membership validation.
func (s *WebKnowledgeReadScope) Context(ctx context.Context) (context.Context, error) {
	if s == nil || s.workspaces == nil {
		return nil, ErrForbidden
	}
	if err := s.workspaces.Revalidate(ctx); err != nil {
		return nil, err
	}
	return context.WithValue(ctx, types.WebKnowledgeAccessContextKey, s), nil
}

// WebKnowledgeReadScopeFromContext distinguishes absent legacy scope from a
// malformed strict scope. A present-but-invalid value must never fall back.
func WebKnowledgeReadScopeFromContext(ctx context.Context) (*WebKnowledgeReadScope, bool, error) {
	if ctx == nil {
		return nil, false, nil
	}
	if ctx.Value(types.WebWorkspaceAccessContextKey) == nil && ctx.Value(types.WebKnowledgeAccessContextKey) == nil {
		return nil, false, nil
	}
	s, ok := ctx.Value(types.WebKnowledgeAccessContextKey).(*WebKnowledgeReadScope)
	if !ok || s == nil || s.workspaces == nil {
		return nil, true, ErrForbidden
	}
	if workspace := ctx.Value(types.WebWorkspaceAccessContextKey); workspace != nil && workspace != s.workspaces {
		return nil, true, ErrForbidden
	}
	if err := s.workspaces.Revalidate(ctx); err != nil {
		return nil, true, err
	}
	return s, true, nil
}

// KnowledgeBaseIDs returns an independent list of exact authorized KB IDs.
func (s *WebKnowledgeReadScope) KnowledgeBaseIDs() []string {
	if s == nil {
		return nil
	}
	ids := make([]string, 0, len(s.kbs))
	for id := range s.kbs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// CheckKnowledgeBase revalidates an exact KB owner against current policy.
func (s *WebKnowledgeReadScope) CheckKnowledgeBase(ctx context.Context, id string, tenant uint64) error {
	if s == nil || s.lookup == nil || tenant == 0 || s.kbs[id] != tenant {
		return ErrForbidden
	}
	kb, err := s.lookup.GetKnowledgeBaseByIDOnly(ctx, id)
	if err != nil {
		return err
	}
	if kb == nil || kb.ID != id || kb.TenantID != tenant {
		return ErrForbidden
	}
	return s.checkLoadedKB(ctx, kb)
}

// KnowledgeBaseTenant returns the immutable owner binding, never a new grant.
// Consumers still call Documents/CheckKnowledgeBase before executing reads.
func (s *WebKnowledgeReadScope) KnowledgeBaseTenant(id string) uint64 {
	if s == nil {
		return 0
	}
	return s.kbs[id]
}

// SourceMetadata uses persisted owner bindings and live workspace records. A
// result's client/index metadata cannot name another space or impersonate a KB.
func (s *WebKnowledgeReadScope) SourceMetadata(ctx context.Context, id string) (map[string]string, error) {
	owner := s.KnowledgeBaseTenant(id)
	if err := s.CheckKnowledgeBase(ctx, id, owner); err != nil {
		return nil, err
	}
	kb, err := s.lookup.GetKnowledgeBaseByIDOnly(ctx, id)
	if err != nil {
		return nil, err
	}
	if kb == nil || kb.TenantID != owner {
		return nil, ErrForbidden
	}
	tenants, err := s.workspaces.resolver.Tenants.GetTenantsByIDs(ctx, []uint64{owner})
	if err != nil {
		return nil, err
	}
	tenant := tenants[owner]
	if tenant == nil || tenant.ID != owner || !isActiveWebTenant(tenant, owner) {
		return nil, ErrForbidden
	}
	if err := s.workspaces.Revalidate(ctx); err != nil {
		return nil, err
	}
	return map[string]string{
		"tenant_id":      strconv.FormatUint(owner, 10),
		"workspace_name": tenant.Name, "knowledge_base_name": kb.Name,
	}, nil
}

// Documents returns live document grants capped by the original round selection.
func (s *WebKnowledgeReadScope) Documents(ctx context.Context, id string, tenant uint64) (WebDocumentSelection, error) {
	if err := s.CheckKnowledgeBase(ctx, id, tenant); err != nil {
		return WebDocumentSelection{}, err
	}
	if s.policy == nil {
		return WebDocumentSelection{Mode: WebDocumentsInherit}, nil
	}
	kb, err := s.lookup.GetKnowledgeBaseByIDOnly(ctx, id)
	if err != nil {
		return WebDocumentSelection{}, err
	}
	selection, err := s.policy.ResolveDocuments(ctx, s.workspaces.Caller(), kb)
	if err != nil {
		return WebDocumentSelection{}, err
	}
	selection.IDs = append([]string(nil), selection.IDs...)
	switch selection.Mode {
	case WebDocumentsInherit, WebDocumentsNone:
		if len(selection.IDs) != 0 {
			return WebDocumentSelection{}, ErrForbidden
		}
	case WebDocumentsSelected:
		if len(selection.IDs) == 0 {
			return WebDocumentSelection{Mode: WebDocumentsNone}, nil
		}
		for _, id := range selection.IDs {
			if id == "" {
				return WebDocumentSelection{}, ErrForbidden
			}
		}
	default:
		return WebDocumentSelection{}, ErrForbidden
	}
	// Permission additions apply on the next round. A live policy may only
	// narrow this round's original selection, including an original DENY_ALL.
	if original, exists := s.selections[id]; exists {
		switch original.Mode {
		case WebDocumentsNone:
			return WebDocumentSelection{Mode: WebDocumentsNone}, nil
		case WebDocumentsSelected:
			if selection.Mode == WebDocumentsInherit {
				return WebDocumentSelection{Mode: WebDocumentsSelected, IDs: slices.Clone(original.IDs)}, nil
			}
			if selection.Mode == WebDocumentsSelected {
				selection.IDs = slices.DeleteFunc(slices.Clone(original.IDs), func(document string) bool {
					return !slices.Contains(selection.IDs, document)
				})
				if len(selection.IDs) == 0 {
					selection.Mode = WebDocumentsNone
				}
			}
		}
	}
	return selection, nil
}

// CheckDocument validates a live document and records its immutable source binding.
func (s *WebKnowledgeReadScope) CheckDocument(ctx context.Context, k *types.Knowledge) error {
	if k == nil || k.ID == "" || k.DeletedAt.Valid || k.ParseStatus == types.ParseStatusDeleting ||
		k.EnableStatus == "disabled" {
		return ErrForbidden
	}
	selection, err := s.Documents(ctx, k.KnowledgeBaseID, k.TenantID)
	if err != nil {
		return err
	}
	if selection.Mode == WebDocumentsNone ||
		selection.Mode == WebDocumentsSelected && !slices.Contains(selection.IDs, k.ID) {
		return ErrForbidden
	}
	s.observedMu.Lock()
	defer s.observedMu.Unlock()
	binding := webDocumentBinding{tenant: k.TenantID, kb: k.KnowledgeBaseID, updated: k.UpdatedAt}
	if original, exists := s.observed[k.ID]; exists {
		if original != binding {
			return ErrForbidden
		}
	} else {
		s.observationVersion++
	}
	s.observed[k.ID] = binding
	return nil
}

// CheckSourceDocuments proves every document in a derived content source closure.
func (s *WebKnowledgeReadScope) CheckSourceDocuments(ctx context.Context, kbID string, sourceIDs []string) error {
	if s == nil || s.documents == nil {
		return ErrForbidden
	}
	return CheckDerivedSources(sourceIDs, func(id string) error {
		row, err := s.documents.GetKnowledgeByIDOnly(ctx, id)
		if err != nil {
			return err
		}
		if row == nil || row.KnowledgeBaseID != kbID {
			return ErrForbidden
		}
		return s.CheckDocument(ctx, row)
	})
}

// CheckReferences revalidates each reference and its nested citation sources.
func (s *WebKnowledgeReadScope) CheckReferences(ctx context.Context, references types.References) error {
	if s == nil || s.documents == nil || len(references) == 0 {
		return ErrForbidden
	}
	var check func(*types.SearchResult) error
	check = func(reference *types.SearchResult) error {
		if reference == nil || reference.KnowledgeID == "" || reference.KnowledgeBaseID == "" {
			return ErrForbidden
		}
		row, err := s.documents.GetKnowledgeByIDOnly(ctx, reference.KnowledgeID)
		if err != nil {
			return err
		}
		if row == nil || row.KnowledgeBaseID != reference.KnowledgeBaseID {
			return ErrForbidden
		}
		if stamp := reference.Metadata["web_source_updated_at"]; stamp != "" &&
			stamp != row.UpdatedAt.UTC().Format(time.RFC3339Nano) {
			return ErrForbidden
		}
		if owner := reference.Metadata["tenant_id"]; owner != "" && owner != strconv.FormatUint(row.TenantID, 10) {
			return ErrForbidden
		}
		if err := s.CheckDocument(ctx, row); err != nil {
			return err
		}
		for _, source := range reference.CitationSources {
			if err := check(source); err != nil {
				return err
			}
		}
		return nil
	}
	for _, reference := range references {
		if err := check(reference); err != nil {
			return err
		}
	}
	return nil
}

// CheckEvidence reauthorizes the complete server-verified source closure of a
// stored answer. A verified empty closure is valid; missing proof is denied.
func (s *WebKnowledgeReadScope) CheckEvidence(ctx context.Context, verified bool, evidence types.References) error {
	if !verified {
		return ErrForbidden
	}
	for _, source := range evidence {
		if source == nil || source.Metadata["tenant_id"] == "" || source.Metadata["web_source_updated_at"] == "" {
			return ErrForbidden
		}
	}
	if len(evidence) > 0 {
		if err := s.CheckReferences(ctx, evidence); err != nil {
			return err
		}
	}
	return s.ValidateOutput(ctx)
}

// CheckEvidenceReferences additionally proves that displayed/stored references
// cannot introduce a source absent from the full server-produced closure.
func (s *WebKnowledgeReadScope) CheckEvidenceReferences(ctx context.Context, verified bool,
	evidence, references types.References,
) error {
	if err := s.CheckEvidence(ctx, verified, evidence); err != nil {
		return err
	}
	closure := make(map[string]string, len(evidence))
	for _, source := range evidence {
		closure[source.KnowledgeID] = source.KnowledgeBaseID
	}
	var check func(*types.SearchResult) error
	check = func(reference *types.SearchResult) error {
		if reference == nil || reference.KnowledgeID == "" || reference.KnowledgeBaseID == "" ||
			closure[reference.KnowledgeID] != reference.KnowledgeBaseID {
			return ErrForbidden
		}
		for _, nested := range reference.CitationSources {
			if err := check(nested); err != nil {
				return err
			}
		}
		return nil
	}
	for _, reference := range references {
		if err := check(reference); err != nil {
			return err
		}
	}
	if len(references) > 0 {
		return s.CheckReferences(ctx, references)
	}
	return nil
}

// CheckWebHistoryMessage prevents scoped answers from crossing into legacy
// replay and validates all stored evidence before a strict round uses them.
func CheckWebHistoryMessage(ctx context.Context, message *types.Message) error {
	if message == nil {
		return ErrForbidden
	}
	scope, strict, err := WebKnowledgeReadScopeFromContext(ctx)
	if err != nil {
		return err
	}
	if !strict {
		if message.ExecutionContext.KnowledgeScope != nil {
			return ErrForbidden
		}
		return nil
	}
	if message.Role == "user" {
		return scope.ValidateOutput(ctx)
	}
	proof := message.ExecutionContext
	if proof.KnowledgeScope == nil || !message.IsCompleted {
		return ErrForbidden
	}
	return scope.CheckEvidenceReferences(ctx, proof.KnowledgeEvidenceVerified,
		proof.KnowledgeEvidence, message.KnowledgeReferences)
}

// EvidenceSnapshot persists every observed source, rather than only citations
// selected by the model. It saves no content, storage handle or model secrets.
func (s *WebKnowledgeReadScope) EvidenceSnapshot(ctx context.Context) (types.References, error) {
	if err := s.ValidateOutput(ctx); err != nil {
		return nil, err
	}
	s.observedMu.Lock()
	version := s.observationVersion
	ids := make([]string, 0, len(s.observed))
	bindings := make(map[string]webDocumentBinding, len(s.observed))
	for id, binding := range s.observed {
		ids = append(ids, id)
		bindings[id] = binding
	}
	s.observedMu.Unlock()
	slices.Sort(ids)
	evidence := make(types.References, 0, len(ids))
	for _, id := range ids {
		binding := bindings[id]
		evidence = append(evidence, &types.SearchResult{
			KnowledgeID: id, KnowledgeBaseID: binding.kb,
			Metadata: map[string]string{
				"tenant_id":             strconv.FormatUint(binding.tenant, 10),
				"web_source_updated_at": binding.updated.UTC().Format(time.RFC3339Nano),
			},
		})
	}
	if err := s.ValidateOutput(ctx); err != nil {
		return nil, err
	}
	s.observedMu.Lock()
	stable := version == s.observationVersion
	s.observedMu.Unlock()
	if !stable {
		return nil, ErrForbidden
	}
	return evidence, nil
}

// ValidateOutput checks the live source closure observed by this round, including
// sources retained from history. The set is monotonic and synchronized across
// parallel tools; a revoke fails the whole output instead of erasing its proof.
func (s *WebKnowledgeReadScope) ValidateOutput(ctx context.Context) error {
	if s == nil || s.workspaces == nil {
		return ErrForbidden
	}
	s.observedMu.Lock()
	incomplete := s.coverageIncomplete
	s.observedMu.Unlock()
	if incomplete {
		return ErrWebKnowledgeCoverageIncomplete
	}
	if err := s.workspaces.Revalidate(ctx); err != nil {
		return err
	}
	for id, original := range s.selections {
		current, err := s.Documents(ctx, id, s.kbs[id])
		if err != nil {
			return err
		}
		if original.Mode == WebDocumentsInherit && current.Mode != WebDocumentsInherit {
			return ErrForbidden
		}
		if original.Mode == WebDocumentsSelected && current.Mode != WebDocumentsInherit {
			if current.Mode != WebDocumentsSelected {
				return ErrForbidden
			}
			for _, documentID := range original.IDs {
				if !slices.Contains(current.IDs, documentID) {
					return ErrForbidden
				}
			}
		}
	}
	s.observedMu.Lock()
	ids := make([]string, 0, len(s.observed))
	for id := range s.observed {
		ids = append(ids, id)
	}
	s.observedMu.Unlock()
	if len(ids) > 0 && s.documents == nil {
		return ErrForbidden
	}
	for _, id := range ids {
		row, err := s.documents.GetKnowledgeByIDOnly(ctx, id)
		if err != nil {
			return err
		}
		if row == nil || row.ID != id {
			return ErrForbidden
		}
		if err := s.CheckDocument(ctx, row); err != nil {
			return err
		}
	}
	return s.workspaces.Revalidate(ctx)
}
