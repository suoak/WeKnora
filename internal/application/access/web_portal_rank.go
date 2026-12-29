package access

import (
	"context"
	"errors"
	"reflect"
	"slices"
)

// ErrWebDocumentIndexIncomplete accompanies healthy metadata hints when one
// native body-index channel failed or has an incompatible model dimension.
var ErrWebDocumentIndexIncomplete = errors.New("web document index is incomplete")

// ErrWebDocumentIndexNotReady is coverage status, not a retrieval failure.
var ErrWebDocumentIndexNotReady = errors.New("web document index is not ready")

// WebDocumentRankParams contains selection hints only, never document authority.
type WebDocumentRankParams struct {
	Query     string
	Embedding []float32
	Threshold float64
	Keyword   bool
	Limit     int
	Excluded  []string
}

// WebDocumentRankCandidate is an internal identity/score projection. No body,
// title, locator, vector, source handle or canonical row crosses this boundary.
type WebDocumentRankCandidate struct {
	TenantID   uint64
	KBID       string
	DocumentID string
	Score      float64
}

// WebTextTargetUnion retains independent sealed proofs for one actual owner/KB.
// It deliberately has no Context method or general body/file capability.
type WebTextTargetUnion struct {
	alternatives []*WebTextTarget
	descriptor   PortalKBDescriptor
}

// NewWebTextTargetUnion composes provenances without combining their facts.
func NewWebTextTargetUnion(targets ...*WebTextTarget) (*WebTextTargetUnion, error) {
	if len(targets) == 0 || len(targets) > 128 {
		return nil, ErrForbidden
	}
	var first *WebTextTarget
	for _, target := range targets {
		if target == nil || target.store == nil || target.descriptor.ID == "" || target.descriptor.TenantID == 0 ||
			target.public == nil && target.member == nil && target.shared == nil {
			return nil, ErrForbidden
		}
		if first == nil {
			first = target
		} else if !reflect.TypeOf(first.store).Comparable() || target.store != first.store ||
			target.descriptor.ID != first.descriptor.ID || target.descriptor.TenantID != first.descriptor.TenantID {
			return nil, ErrForbidden
		}
	}
	return &WebTextTargetUnion{slices.Clone(targets), first.Descriptor()}, nil
}

// Alternatives returns independent opaque proofs, never a union body context.
func (u *WebTextTargetUnion) Alternatives() []*WebTextTarget {
	if u == nil {
		return nil
	}
	return slices.Clone(u.alternatives)
}

// WebDocumentRankBinding is an internal metadata predicate input. Only Bindings
// on an already sealed union supplies these facts to the actual native driver.
type WebDocumentRankBinding struct {
	Target     *WebTextTarget
	Descriptor PortalKBDescriptor
	Selection  WebDocumentSelection
	Public     bool
}

// Bindings refreshes each alternative independently; a denied proof cannot
// erase another valid proof or lend its metadata/source facts to that proof.
func (u *WebTextTargetUnion) Bindings(ctx context.Context, namespace any) ([]WebDocumentRankBinding, error) {
	if u == nil || len(u.alternatives) == 0 {
		return nil, ErrForbidden
	}
	var bindings []WebDocumentRankBinding
	var contextFailure error
	nonContextFailure := false
	for _, target := range u.alternatives {
		d, selection, public, err := target.DocumentRankBinding(ctx, namespace)
		if err != nil {
			if IsWebKnowledgeAuthorizationDenial(err) || errors.Is(err, ErrDocumentFilterDenied) {
				nonContextFailure = true
			} else if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				contextFailure = err
			} else {
				nonContextFailure = true
			}
			continue
		}
		bindings = append(bindings, WebDocumentRankBinding{target, d, selection, public})
	}
	if len(bindings) == 0 {
		// A genuine refusal still wins over a simultaneous timeout. Only a
		// set of purely context-expired alternatives retains that cause.
		if contextFailure != nil && !nonContextFailure {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, contextFailure
		}
		return nil, ErrForbidden
	}
	return bindings, nil
}

// DocumentRankBinding permits metadata selection by a real driver's namespace.
// It neither authorizes any candidate document nor issues a body-read profile.
func (t *WebTextTarget) DocumentRankBinding(ctx context.Context, namespace any,
) (PortalKBDescriptor, WebDocumentSelection, bool, error) {
	if err := t.Revalidate(ctx); err != nil {
		return PortalKBDescriptor{}, WebDocumentSelection{}, false, err
	}
	source, ok := t.store.(interface{ WebTextReadNamespace() any })
	if !ok || namespace == nil {
		return PortalKBDescriptor{}, WebDocumentSelection{}, false, ErrDocumentFilterDenied
	}
	expected := source.WebTextReadNamespace()
	if expected == nil || !reflect.TypeOf(expected).Comparable() || expected != namespace {
		return PortalKBDescriptor{}, WebDocumentSelection{}, false, ErrDocumentFilterDenied
	}
	selection, err := t.Documents(ctx)
	if err != nil {
		return PortalKBDescriptor{}, WebDocumentSelection{}, false, err
	}
	if selection.Mode != WebDocumentsInherit && selection.Mode != WebDocumentsSelected &&
		selection.Mode != WebDocumentsNone {
		return PortalKBDescriptor{}, WebDocumentSelection{}, false, ErrDocumentFilterDenied
	}
	if _, _, err := authenticateWebPrincipal(ctx); err != nil {
		return PortalKBDescriptor{}, WebDocumentSelection{}, false, err
	}
	return t.Descriptor(), selection, t.public != nil, nil
}

// WebDocumentRanker is optional and read-only; only sealed driver adapters
// implement the actual native metadata projection.
type WebDocumentRanker interface {
	RankWebDocuments(
		context.Context,
		*WebTextTargetUnion,
		WebDocumentRankParams,
	) ([]WebDocumentRankCandidate, bool, error)
}

// CheckWebDocumentRankCandidate refuses foreign metadata before exact proof.
func (u *WebTextTargetUnion) CheckWebDocumentRankCandidate(candidate WebDocumentRankCandidate) error {
	if u == nil || candidate.TenantID != u.descriptor.TenantID || candidate.KBID != u.descriptor.ID ||
		candidate.DocumentID == "" {
		return ErrDocumentFilterDenied
	}
	return nil
}

// FilterDocumentRankHints rejects stale subject/version metadata in one stage.
// An accepted hint is NOT a read grant: every subsequent row/body operation
// must still obtain the ordinary live concrete parsed-document proof.
func (t *WebTextTarget) FilterDocumentRankHints(ctx context.Context, documents []string,
	facts map[string]*WebDocumentReadFacts,
) (map[string]bool, error) {
	selection, err := t.Documents(ctx)
	if err != nil {
		return nil, err
	}
	allowed := map[string]bool{}
	for _, document := range documents {
		if document == "" || selection.Mode == WebDocumentsNone ||
			selection.Mode == WebDocumentsSelected && !slices.Contains(selection.IDs, document) {
			continue
		}
		if t.checkSubjectFacts(ctx, document, facts[document]) == nil {
			allowed[document] = true
		}
	}
	return allowed, nil
}
