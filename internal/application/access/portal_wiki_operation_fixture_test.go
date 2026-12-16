package access

import "strings"

// Negative in-memory fault injection over an ACTUAL resolved target. Creates
// no target/grant/credential and is absent from production builds.
func FaultPortalWikiTargetForTest(target *PortalKBTarget, mode string) func() {
	switch mode {
	case "descriptor":
		old := target.descriptor.ID
		target.descriptor.ID = "changed-target"
		return func() { target.descriptor.ID = old }
	case "grant_pointer":
		old := target.public
		copy := *old
		target.public = &copy
		return func() { target.public = old }
	case "grant_documents":
		old := target.public.documents
		target.public.documents = append(append([]string(nil), old...), "new-unproved-document")
		return func() { target.public.documents = old }
	case "grant_snapshot":
		old := target.public.snapshot.KB.Revision
		target.public.snapshot.KB.Revision++
		return func() { target.public.snapshot.KB.Revision = old }
	case "resolver_disabled":
		old := target.resolver.Enabled
		target.resolver.Enabled = false
		return func() { target.resolver.Enabled = old }
	case "identity_budget":
		old := target.descriptor.Name
		target.descriptor.Name = strings.Repeat("x", (1<<20)+1)
		return func() { target.descriptor.Name = old }
	default:
		panic("unknown negative target fault")
	}
}

func SwapPortalWikiTargetStoreForTest(target *PortalKBTarget, replacement any, mode string) func() {
	switch mode {
	case "resolver":
		old := target.resolver.Store
		target.resolver.Store = replacement.(DocumentPolicyStore)
		return func() { target.resolver.Store = old }
	case "directory":
		old := target.resolver.Directory
		target.resolver.Directory = replacement.(PortalKBDirectory)
		return func() { target.resolver.Directory = old }
	case "public":
		old := target.resolver.Public.store
		target.resolver.Public.store = replacement.(EnterprisePolicyStore)
		return func() { target.resolver.Public.store = old }
	case "documents":
		old := target.resolver.Documents.store
		target.resolver.Documents.store = replacement.(DocumentPolicyStore)
		return func() { target.resolver.Documents.store = old }
	case "grant_reader":
		g := target.reads[0]
		old := g.reader
		copy := *old
		copy.store = replacement.(DocumentPolicyStore)
		g.reader = &copy
		return func() { g.reader = old }
	default:
		panic("unknown negative store fault")
	}
}
