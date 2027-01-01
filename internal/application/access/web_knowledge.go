package access

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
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
	d1                 *nativeD1NamespaceParent
	nativeDefault      *nativeDefaultNamespaceOperation
	nativeMaterials    *nativeDefaultMaterialRecords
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
	coverageTimeout    bool
	// coverageNonTimeout records an explicit authorization/ACL or non-timeout
	// coverage denial. It is sticky and always takes precedence over
	// coverageTimeout so a later or earlier timeout never masks a real denial.
	coverageNonTimeout bool
	graphSlots         chan struct{}
	nativeUses         uint64
	nativeReservation  *webScopeReservation
	coverageEpoch      uint64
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
	s.coverageNonTimeout = true
	s.coverageFailureLocked()
	s.observedMu.Unlock()
}

// RecordCoverageTimeout records a sticky incomplete coverage caused by the
// strict search time budget expiring rather than an authorization denial. The
// scope stays fail-closed; only the public failure classification differs.
func (s *WebKnowledgeReadScope) RecordCoverageTimeout(_ error) {
	if s == nil {
		return
	}
	s.observedMu.Lock()
	s.coverageTimeout = true
	s.coverageFailureLocked()
	s.observedMu.Unlock()
}

// coverageErrorLocked returns the fail-closed coverage sentinel matching the
// recorded cause. A recorded authorization/ACL or non-timeout coverage denial
// always wins over a recorded timeout, whichever arrived first. Callers must
// hold observedMu.
func (s *WebKnowledgeReadScope) coverageErrorLocked() error {
	if s.coverageNonTimeout {
		return ErrWebKnowledgeCoverageIncomplete
	}
	if s.coverageTimeout {
		return ErrWebKnowledgeCoverageTimeout
	}
	return ErrWebKnowledgeCoverageIncomplete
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
	use, err := s.beginWebScopeUse()
	if err != nil {
		return nil, err
	}
	defer use.finish()
	for _, kb := range kbs {
		if err := s.checkLoadedKBAdmitted(use, ctx, kb); err != nil {
			return nil, err
		}
		s.kbs[kb.ID] = kb.TenantID
		selection, err := s.documentsAdmitted(use, ctx, kb.ID, kb.TenantID)
		if err != nil {
			return nil, err
		}
		s.selections[kb.ID] = selection
	}
	return s, nil
}

func (s *WebKnowledgeReadScope) checkLoadedKB(ctx context.Context, kb *types.KnowledgeBase) error {
	use, admissionErr := s.beginWebScopeUse()
	if admissionErr != nil {
		return ErrForbidden
	}
	defer use.finish()
	return s.checkLoadedKBAdmitted(use, ctx, kb)
}

func (s *WebKnowledgeReadScope) checkLoadedKBAdmitted(use *webScopeUse, ctx context.Context, kb *types.KnowledgeBase) error {
	if err := use.valid(s); err != nil {
		return ErrForbidden
	}
	if s == nil || s.workspaces == nil || kb == nil || kb.ID == "" || kb.DeletedAt.Valid || kb.IsTemporary ||
		!s.workspaces.AllowsTenant(kb.TenantID) || !s.workspaces.AllowsKnowledgeBaseFilter(kb.ID) ||
		kb.PrivateOwnerID != "" && kb.PrivateOwnerID != s.workspaces.Caller().UserID {
		return ErrForbidden
	}
	if err := s.revalidateNamespace(ctx); err != nil {
		return err
	}
	if s.policy != nil {
		return s.policy.CheckKnowledgeBaseRead(ctx, s.workspaces.Caller(), kb)
	}
	return nil
}

// Context attaches the server-only proof after live membership validation.
func (s *WebKnowledgeReadScope) Context(ctx context.Context) (context.Context, error) {
	use, admissionErr := s.beginWebScopeUse()
	if admissionErr != nil {
		return nil, ErrForbidden
	}
	defer use.finish()
	return s.contextAdmitted(use, ctx)
}

func (s *WebKnowledgeReadScope) contextAdmitted(use *webScopeUse, ctx context.Context) (context.Context, error) {
	if err := use.valid(s); err != nil {
		return nil, ErrForbidden
	}
	if s == nil || s.workspaces == nil {
		return nil, ErrForbidden
	}
	if err := s.revalidateNamespace(ctx); err != nil {
		return nil, err
	}
	return context.WithValue(ctx, types.WebKnowledgeAccessContextKey, s), nil
}

// WebKnowledgeReadScopeFromContext distinguishes absent legacy scope from a
// malformed strict scope. A present-but-invalid value must never fall back.
func WebKnowledgeReadScopeFromContext(ctx context.Context) (*WebKnowledgeReadScope, bool, error) {
	s, strict, err := extractWebKnowledgeReadScope(ctx)
	if err != nil || !strict {
		return s, strict, err
	}
	use, err := s.beginWebScopeUse()
	if err != nil {
		return nil, true, err
	}
	defer use.finish()
	if err := s.revalidateNamespace(ctx); err != nil {
		return nil, true, err
	}
	return s, true, nil
}

func extractWebKnowledgeReadScope(ctx context.Context) (*WebKnowledgeReadScope, bool, error) {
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
	return s, true, nil
}

// KnowledgeBaseIDs returns an independent list of exact authorized KB IDs.
// An internally reserved scope returns nil and records incomplete coverage;
// the no-error accessor must never expose a reservation as an ordinary grant.
func (s *WebKnowledgeReadScope) KnowledgeBaseIDs() []string {
	use, admissionErr := s.beginWebScopeUse()
	if admissionErr != nil {
		return nil
	}
	defer use.finish()
	return s.knowledgeBaseIDsAdmitted(use)
}

func (s *WebKnowledgeReadScope) knowledgeBaseIDsAdmitted(use *webScopeUse) []string {
	if err := use.valid(s); err != nil {
		return nil
	}
	s.observedMu.Lock()
	defer s.observedMu.Unlock()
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
	use, admissionErr := s.beginWebScopeUse()
	if admissionErr != nil {
		return ErrForbidden
	}
	defer use.finish()
	return s.checkKnowledgeBaseAdmitted(use, ctx, id, tenant)
}

func (s *WebKnowledgeReadScope) checkKnowledgeBaseAdmitted(use *webScopeUse, ctx context.Context, id string, tenant uint64) error {
	if err := use.valid(s); err != nil {
		return ErrForbidden
	}
	if s == nil || s.lookup == nil || tenant == 0 || s.kbs[id] != tenant {
		return ErrForbidden
	}
	kb, err := s.readKBForNamespace(ctx, id)
	if err != nil {
		return err
	}
	if kb == nil || kb.ID != id || kb.TenantID != tenant {
		return ErrForbidden
	}
	return s.checkLoadedKBAdmitted(use, ctx, kb)
}

// KnowledgeBaseTenant returns the immutable owner binding, never a new grant.
// Consumers still call Documents/CheckKnowledgeBase before executing reads.
// During internal reservation it returns 0 and records incomplete coverage.
func (s *WebKnowledgeReadScope) KnowledgeBaseTenant(id string) uint64 {
	use, admissionErr := s.beginWebScopeUse()
	if admissionErr != nil {
		return 0
	}
	defer use.finish()
	return s.knowledgeBaseTenantAdmitted(use, id)
}

func (s *WebKnowledgeReadScope) knowledgeBaseTenantAdmitted(use *webScopeUse, id string) uint64 {
	if err := use.valid(s); err != nil {
		return 0
	}
	s.observedMu.Lock()
	defer s.observedMu.Unlock()
	if s == nil {
		return 0
	}
	return s.kbs[id]
}

// SourceMetadata uses persisted owner bindings and live workspace records. A
// result's client/index metadata cannot name another space or impersonate a KB.
func (s *WebKnowledgeReadScope) SourceMetadata(ctx context.Context, id string) (map[string]string, error) {
	use, admissionErr := s.beginWebScopeUse()
	if admissionErr != nil {
		return nil, ErrForbidden
	}
	defer use.finish()
	return s.sourceMetadataAdmitted(use, ctx, id)
}

func (s *WebKnowledgeReadScope) sourceMetadataAdmitted(use *webScopeUse, ctx context.Context, id string) (map[string]string, error) {
	if err := use.valid(s); err != nil {
		return nil, ErrForbidden
	}
	owner := s.knowledgeBaseTenantAdmitted(use, id)
	if err := s.checkKnowledgeBaseAdmitted(use, ctx, id, owner); err != nil {
		return nil, err
	}
	kb, err := s.readKBForNamespace(ctx, id)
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
	if err := s.revalidateNamespace(ctx); err != nil {
		return nil, err
	}
	return map[string]string{
		"tenant_id":      strconv.FormatUint(owner, 10),
		"workspace_name": tenant.Name, "knowledge_base_name": kb.Name,
	}, nil
}

// Documents returns live document grants capped by the original round selection.
func (s *WebKnowledgeReadScope) Documents(ctx context.Context, id string, tenant uint64) (WebDocumentSelection, error) {
	use, admissionErr := s.beginWebScopeUse()
	if admissionErr != nil {
		return WebDocumentSelection{}, ErrForbidden
	}
	defer use.finish()
	return s.documentsAdmitted(use, ctx, id, tenant)
}

func (s *WebKnowledgeReadScope) documentsAdmitted(use *webScopeUse, ctx context.Context, id string, tenant uint64) (WebDocumentSelection, error) {
	if err := use.valid(s); err != nil {
		return WebDocumentSelection{}, ErrForbidden
	}
	if err := s.checkKnowledgeBaseAdmitted(use, ctx, id, tenant); err != nil {
		return WebDocumentSelection{}, err
	}
	if s.policy == nil {
		return WebDocumentSelection{Mode: WebDocumentsInherit}, nil
	}
	kb, err := s.readKBForNamespace(ctx, id)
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
	use, admissionErr := s.beginWebScopeUse()
	if admissionErr != nil {
		return ErrForbidden
	}
	defer use.finish()
	return s.checkDocumentAdmitted(use, ctx, k)
}

func (s *WebKnowledgeReadScope) checkDocumentAdmitted(use *webScopeUse, ctx context.Context, k *types.Knowledge) (err error) {
	if err := use.valid(s); err != nil {
		return ErrForbidden
	}
	if k == nil || k.ID == "" || k.DeletedAt.Valid || k.ParseStatus == types.ParseStatusDeleting ||
		k.EnableStatus == "disabled" {
		return ErrForbidden
	}
	selection, err := s.documentsAdmitted(use, ctx, k.KnowledgeBaseID, k.TenantID)
	if err != nil {
		return err
	}
	if selection.Mode == WebDocumentsNone ||
		selection.Mode == WebDocumentsSelected && !slices.Contains(selection.IDs, k.ID) {
		return ErrForbidden
	}
	binding := webDocumentBinding{tenant: k.TenantID, kb: k.KnowledgeBaseID, updated: k.UpdatedAt}
	if s.d1 != nil {
		if err := s.d1.chargeDocumentStamp(k); err != nil {
			return err
		}
	}
	record, recordErr := beginNativeDefaultWebRecord(use, ctx, s, k.ID, binding)
	if recordErr != nil {
		return recordErr
	}
	if record != nil {
		defer finishNativeDefaultWebRecord(s, record, &err)
	}
	s.observedMu.Lock()
	defer s.observedMu.Unlock()
	if s.nativeMaterials != nil {
		stamp := types.NativeWikiNamespaceDocumentStamp(k)
		if expected, exists := s.nativeMaterials.expected[k.ID]; s.nativeMaterials.expected != nil && (!exists || expected != stamp) {
			s.coverageFailureLocked()
			return ErrForbidden
		}
		if s.nativeMaterials.observed == nil {
			s.nativeMaterials.observed = map[string]string{}
		}
		s.nativeMaterials.observed[k.ID] = stamp
	}
	if original, exists := s.observed[k.ID]; exists {
		if original != binding {
			if s.nativeDefault != nil {
				s.coverageFailureLocked()
			}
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
	use, admissionErr := s.beginWebScopeUse()
	if admissionErr != nil {
		return ErrForbidden
	}
	defer use.finish()
	return s.checkSourceDocumentsAdmitted(use, ctx, kbID, sourceIDs)
}

func (s *WebKnowledgeReadScope) checkSourceDocumentsAdmitted(use *webScopeUse, ctx context.Context, kbID string, sourceIDs []string) error {
	if err := use.valid(s); err != nil {
		return ErrForbidden
	}
	if s == nil || s.documents == nil {
		return ErrForbidden
	}
	return CheckDerivedSources(sourceIDs, func(id string) error {
		row, err := s.readDocumentForNamespace(ctx, id)
		if err != nil {
			return err
		}
		if row == nil || row.KnowledgeBaseID != kbID {
			return ErrForbidden
		}
		return s.checkDocumentAdmitted(use, ctx, row)
	})
}

// CheckReferences revalidates each reference and its nested citation sources.
func (s *WebKnowledgeReadScope) CheckReferences(ctx context.Context, references types.References) error {
	use, admissionErr := s.beginWebScopeUse()
	if admissionErr != nil {
		return ErrForbidden
	}
	defer use.finish()
	return s.checkReferencesAdmitted(use, ctx, references)
}

func (s *WebKnowledgeReadScope) checkReferencesAdmitted(use *webScopeUse, ctx context.Context, references types.References) error {
	if err := use.valid(s); err != nil {
		return ErrForbidden
	}
	if s == nil || s.documents == nil || len(references) == 0 {
		return ErrForbidden
	}
	var check func(*types.SearchResult) error
	check = func(reference *types.SearchResult) error {
		if reference == nil || reference.KnowledgeID == "" || reference.KnowledgeBaseID == "" {
			return ErrForbidden
		}
		row, err := s.readDocumentForNamespace(ctx, reference.KnowledgeID)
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
		if err := s.checkDocumentAdmitted(use, ctx, row); err != nil {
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
	use, admissionErr := s.beginWebScopeUse()
	if admissionErr != nil {
		return ErrForbidden
	}
	defer use.finish()
	return s.checkEvidenceAdmitted(use, ctx, verified, evidence)
}

func (s *WebKnowledgeReadScope) checkEvidenceAdmitted(use *webScopeUse, ctx context.Context, verified bool, evidence types.References) error {
	if err := use.valid(s); err != nil {
		return ErrForbidden
	}
	if !verified {
		return ErrForbidden
	}
	for _, source := range evidence {
		if source == nil || source.Metadata["tenant_id"] == "" || source.Metadata["web_source_updated_at"] == "" {
			return ErrForbidden
		}
	}
	if len(evidence) > 0 {
		if err := s.checkReferencesAdmitted(use, ctx, evidence); err != nil {
			return err
		}
	}
	return s.validateOutputAdmitted(use, ctx)
}

// CheckEvidenceReferences additionally proves that displayed/stored references
// cannot introduce a source absent from the full server-produced closure.
func (s *WebKnowledgeReadScope) CheckEvidenceReferences(ctx context.Context, verified bool,
	evidence, references types.References,
) error {
	use, admissionErr := s.beginWebScopeUse()
	if admissionErr != nil {
		return ErrForbidden
	}
	defer use.finish()
	return s.checkEvidenceReferencesAdmitted(use, ctx, verified, evidence, references)
}

func (s *WebKnowledgeReadScope) checkEvidenceReferencesAdmitted(use *webScopeUse, ctx context.Context, verified bool,
	evidence, references types.References,
) error {
	if err := use.valid(s); err != nil {
		return ErrForbidden
	}
	if err := s.checkEvidenceAdmitted(use, ctx, verified, evidence); err != nil {
		return err
	}
	if err := checkCitedReferencesInEvidence(references, evidence); err != nil {
		return err
	}
	if len(references) > 0 {
		return s.checkReferencesAdmitted(use, ctx, references)
	}
	return nil
}

// CheckWebHistoryMessage prevents scoped answers from crossing into legacy
// replay and validates all stored evidence before a strict round uses them.
func CheckWebHistoryMessage(ctx context.Context, message *types.Message) error {
	if message == nil {
		return ErrForbidden
	}
	scope, strict, err := extractWebKnowledgeReadScope(ctx)
	if err != nil {
		return err
	}
	if !strict {
		if message.ExecutionContext.KnowledgeScope != nil {
			return ErrForbidden
		}
		return nil
	}
	use, err := scope.beginWebScopeUse()
	if err != nil {
		return err
	}
	defer use.finish()
	if err := scope.revalidateNamespace(ctx); err != nil {
		return err
	}
	if message.Role == "user" {
		return scope.validateOutputAdmitted(use, ctx)
	}
	proof := message.ExecutionContext
	if proof.KnowledgeScope == nil || !message.IsCompleted {
		return ErrForbidden
	}
	return scope.checkEvidenceReferencesAdmitted(use, ctx, proof.KnowledgeEvidenceVerified,
		proof.KnowledgeEvidence, message.KnowledgeReferences)
}

// EvidenceSnapshot persists every observed source, rather than only citations
// selected by the model. It saves no content, storage handle or model secrets.
func (s *WebKnowledgeReadScope) EvidenceSnapshot(ctx context.Context) (types.References, error) {
	use, admissionErr := s.beginWebScopeUse()
	if admissionErr != nil {
		return nil, ErrForbidden
	}
	defer use.finish()
	return s.evidenceSnapshotAdmitted(use, ctx)
}

func (s *WebKnowledgeReadScope) evidenceSnapshotAdmitted(use *webScopeUse, ctx context.Context) (types.References, error) {
	if err := use.valid(s); err != nil {
		return nil, ErrForbidden
	}
	if err := s.validateOutputAdmitted(use, ctx); err != nil {
		return nil, err
	}
	s.observedMu.Lock()
	version := s.observationVersion
	epoch := s.coverageEpoch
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
	if err := s.validateOutputAdmitted(use, ctx); err != nil {
		return nil, err
	}
	s.observedMu.Lock()
	incomplete := s.coverageIncomplete
	stable := version == s.observationVersion && epoch == s.coverageEpoch && !incomplete
	cause := s.coverageErrorLocked()
	s.observedMu.Unlock()
	if !stable {
		if incomplete {
			return nil, cause
		}
		return nil, ErrForbidden
	}
	if err := event.CheckSynthesisEvidencePublication(ctx); err != nil {
		return nil, err
	}
	if err := event.CheckEvidenceProviderPhaseDeadline(ctx); err != nil {
		return nil, err
	}
	return evidence, nil
}

// ValidateOutput checks the live source closure observed by this round, including
// sources retained from history. The set is monotonic and synchronized across
// parallel tools; a revoke fails the whole output instead of erasing its proof.
func (s *WebKnowledgeReadScope) ValidateOutput(ctx context.Context) error {
	use, admissionErr := s.beginWebScopeUse()
	if admissionErr != nil {
		return ErrForbidden
	}
	defer use.finish()
	return s.validateOutputAdmitted(use, ctx)
}

func (s *WebKnowledgeReadScope) validateOutputAdmitted(use *webScopeUse, ctx context.Context) error {
	if err := use.valid(s); err != nil {
		return ErrForbidden
	}
	if s == nil || s.workspaces == nil {
		return ErrForbidden
	}
	s.observedMu.Lock()
	incomplete := s.coverageIncomplete
	epoch := s.coverageEpoch
	s.observedMu.Unlock()
	if incomplete {
		return s.coverageErrorLocked()
	}
	if err := s.revalidateNamespace(ctx); err != nil {
		return err
	}
	for id, original := range s.selections {
		current, err := s.documentsAdmitted(use, ctx, id, s.kbs[id])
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
		row, err := s.readDocumentForNamespace(ctx, id)
		if err != nil {
			return err
		}
		if row == nil || row.ID != id {
			return ErrForbidden
		}
		if err := s.checkDocumentAdmitted(use, ctx, row); err != nil {
			return err
		}
	}
	if err := s.revalidateNamespace(ctx); err != nil {
		return err
	}
	s.observedMu.Lock()
	stable := epoch == s.coverageEpoch && !s.coverageIncomplete
	cause := s.coverageErrorLocked()
	s.observedMu.Unlock()
	if !stable {
		return cause
	}
	return nil
}
