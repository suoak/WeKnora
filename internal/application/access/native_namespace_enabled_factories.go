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
