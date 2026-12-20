package access

import (
	"context"
	"errors"
	"reflect"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Intermediate code refuses until the actual owned body/transport is installed.
// This error never represents enabled terminal acceptance.
var ErrNativeEnabledDocumentIncomplete = errors.New("native enabled metadata implementation incomplete")

type NativeEnabledDocumentGraph struct {
	Reader     *DocumentReader
	Base       *LiveDocumentBaseVerifier
	Public     *EnterprisePublicReader
	Store      any
	Account    any
	Members    any
	Keys       any
	KBs        any
	Chunks     any
	Enterprise any
	Shares     any
	Agents     any
}

func nativeEnabledNamedPointer(value any, pkg, name string) bool {
	t := reflect.TypeOf(value)
	return t != nil && t.Kind() == reflect.Pointer && !reflect.ValueOf(value).IsNil() &&
		t.Elem().PkgPath() == pkg && t.Elem().Name() == name
}

// Pure identity inventory for the exact trusted service composition. This
// exposes no database/pool/context and invokes no collaborator or guard.
func CaptureNativeEnabledDocumentGraph(reader *DocumentReader) (NativeEnabledDocumentGraph, error) {
	const repo = "github.com/Tencent/WeKnora/internal/application/repository"
	const service = "github.com/Tencent/WeKnora/internal/application/service"
	refuse := func() (NativeEnabledDocumentGraph, error) {
		return NativeEnabledDocumentGraph{}, ErrNativeWikiNamespaceUnsupportedProfile
	}
	if reader == nil || !reader.enabled {
		return refuse()
	}
	base, ok := reader.base.(*LiveDocumentBaseVerifier)
	if !ok || base == nil || base.Files != nil || base.EnterpriseScope != nil ||
		!nativeEnabledNamedPointer(base.EnterpriseBase, service, "portalEnterpriseDocumentBaseRead") {
		return refuse()
	}
	if !nativeEnabledNamedPointer(reader.store, repo, "EnterpriseAccessRepository") ||
		!nativeEnabledNamedPointer(reader.employees, repo, "KnowHubPersonalUserVerifier") ||
		!nativeEnabledNamedPointer(base.Members, service, "tenantMemberService") ||
		!nativeEnabledNamedPointer(base.Keys, repo, "tenantAPIKeyRepository") ||
		!nativeEnabledNamedPointer(base.KBs, repo, "knowledgeBaseRepository") {
		return refuse()
	}
	if base.Shares != nil && !nativeEnabledNamedPointer(base.Shares, service, "kbShareService") ||
		base.Agents != nil && !nativeEnabledNamedPointer(base.Agents, service, "agentShareService") {
		return refuse()
	}
	if _, ok := reader.store.(interface {
		LoadPublishedDocumentReadSnapshot(context.Context, string, uint64, string) (*types.EnterpriseReadSnapshot, error)
	}); !ok {
		return refuse()
	}
	return NativeEnabledDocumentGraph{Reader: reader, Base: base, Store: reader.store, Account: reader.employees,
		Members: base.Members, Keys: base.Keys, KBs: base.KBs, Enterprise: base.EnterpriseBase, Shares: base.Shares, Agents: base.Agents}, nil
}

func CompleteNativeEnabledPublicGraph(graph NativeEnabledDocumentGraph, public *EnterprisePublicReader) (NativeEnabledDocumentGraph, error) {
	const repo = "github.com/Tencent/WeKnora/internal/application/repository"
	if public == nil || !public.options.Enabled || !public.options.PortalPublishedDefault ||
		!nativeEnabledNamedPointer(public.store, repo, "EnterpriseAccessRepository") ||
		!nativeEnabledNamedPointer(public.employees, repo, "KnowHubPersonalUserVerifier") ||
		any(public.store) != graph.Store || any(public.employees) != graph.Account ||
		!nativeEnabledNamedPointer(public.chunks, repo, "chunkRepository") {
		return NativeEnabledDocumentGraph{}, ErrNativeWikiNamespaceUnsupportedProfile
	}
	graph.Public, graph.Chunks = public, public.chunks
	return graph, nil
}

// Root shape is checked before the exact service composition's pure methods.
func CheckNativeEnabledOriginalRoot(root *gorm.DB) error {
	_, err := nativeA0Root(root)
	return err
}

type nativeEnabledPublishedStore interface {
	LoadPublishedDocumentReadSnapshot(context.Context, string, uint64, string) (*types.EnterpriseReadSnapshot, error)
}

// These constructors accept only the fixed repository counterparts while the
// exact service-owned composition is constructing. Interface method presence
// alone never enrolls an arbitrary store, account or base collaborator.
func NewNativeEnabledPublicReader(frame *gorm.DB, original *EnterprisePublicReader, store EnterprisePolicyReadStore, account EnterpriseEmployeeVerifier) (*EnterprisePublicReader, error) {
	if frame == nil || frame.Statement == nil {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	p, ok := frame.Statement.ConnPool.(*nativeA0Pool)
	if !ok || p == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := p.provenance.n.enabled.composition.ValidateNativeEnabledOriginal(p.provenance.root); err != nil {
		return nil, err
	}
	p.state.mu.Lock()
	constructing := p.state.phase == nativeA0Constructing && p.state.tx == nil && p.state.conn == nil
	p.state.mu.Unlock()
	if !constructing || original == nil || original != p.provenance.n.enabled.composition.NativeEnabledOriginalReads().Identity.Original[7] || !original.options.Enabled || !original.options.PortalPublishedDefault || !nativeEnabledNamedPointer(store, "github.com/Tencent/WeKnora/internal/application/repository", "nativeEnabledPolicyStore") || !nativeEnabledNamedPointer(account, "github.com/Tencent/WeKnora/internal/application/repository", "nativeEnabledAccountRead") {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	published, ok := store.(nativeEnabledPublishedStore)
	if !ok {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	return &EnterprisePublicReader{options: original.options, store: store, employees: account, ownedPublishedStore: published}, nil
}

func NewNativeEnabledDocumentReader(frame *gorm.DB, original *DocumentReader, store DocumentPolicyReadStore, members DocumentMembershipLookup, keys DocumentKeyScopeLookup, kbs DocumentKBLookup, account EnterpriseEmployeeVerifier, enterprise EnterpriseDocumentBaseRead) (*DocumentReader, error) {
	if frame == nil || frame.Statement == nil {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	p, ok := frame.Statement.ConnPool.(*nativeA0Pool)
	if !ok || p == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := p.provenance.n.enabled.composition.ValidateNativeEnabledOriginal(p.provenance.root); err != nil {
		return nil, err
	}
	p.state.mu.Lock()
	constructing := p.state.phase == nativeA0Constructing && p.state.tx == nil && p.state.conn == nil
	p.state.mu.Unlock()
	const repo = "github.com/Tencent/WeKnora/internal/application/repository"
	if !constructing || original == nil || original != p.provenance.n.enabled.composition.NativeEnabledOriginalReads().Identity.Original[8] || !original.enabled || !nativeEnabledNamedPointer(store, repo, "nativeEnabledPolicyStore") || !nativeEnabledNamedPointer(members, repo, "nativeEnabledMemberRead") || !nativeEnabledNamedPointer(keys, repo, "nativeEnabledKeyRead") || !nativeEnabledNamedPointer(kbs, repo, "nativeEnabledKBRead") || !nativeEnabledNamedPointer(account, repo, "nativeEnabledAccountRead") || !nativeEnabledNamedPointer(enterprise, "github.com/Tencent/WeKnora/internal/application/service", "portalEnterpriseDocumentBaseRead") {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	return &DocumentReader{enabled: true, store: store, employees: account, base: &LiveDocumentBaseVerifier{Members: members, Keys: keys, KBs: kbs, EnterpriseBase: enterprise}}, nil
}
