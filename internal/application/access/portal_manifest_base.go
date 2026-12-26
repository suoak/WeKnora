package access

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
)

// This uses the SAME membership/Key/KB checks as the formal Personal base.
// Only the enterprise publication proof is provided by the independent manifest
// store, rather than recursively requesting an old whole-document snapshot.
type (
	portalManifestDocumentBase   struct{ live *LiveDocumentBaseVerifier }
	portalManifestEnterpriseBase struct{ reader *PortalManifestReader }
)

// NewPortalManifestDocumentBase checks membership, key scope and KB identity using a live manifest.
func NewPortalManifestDocumentBase(
	reader *PortalManifestReader,
	members DocumentMembershipLookup,
	keys DocumentKeyScopeLookup,
	kbs DocumentKBLookup,
) (DocumentBaseVerifier, error) {
	if reader == nil || nilManifestDependency(reader.Store) || nilManifestDependency(reader.Employees) ||
		nilManifestDependency(members) ||
		nilManifestDependency(keys) ||
		nilManifestDependency(kbs) {
		return nil, ErrForbidden
	}
	return &portalManifestDocumentBase{
		live: &LiveDocumentBaseVerifier{
			Members:        members,
			Keys:           keys,
			KBs:            kbs,
			EnterpriseBase: &portalManifestEnterpriseBase{reader: reader},
		},
	}, nil
}

func (b *portalManifestDocumentBase) CheckDocumentReadBase(
	ctx context.Context,
	tenant uint64,
	kb string,
	operation types.DocumentOperation,
	enterprise bool,
) error {
	if ctx == nil || b == nil || b.live == nil || !enterprise ||
		operation != types.DocumentRead && operation != types.DocumentSearch {
		return ErrForbidden
	}
	return b.live.CheckDocumentReadBase(WithoutPortalSnapshotReads(ctx), tenant, kb, operation, true)
}

func (b *portalManifestEnterpriseBase) CheckEnterpriseDocumentBase(
	ctx context.Context,
	tenant uint64,
	kb string,
) error {
	if b == nil || b.reader == nil {
		return ErrForbidden
	}
	// admission never invokes Base. Calling Authorize here would recurse.
	p, c, key, err := b.reader.admission(ctx)
	if err != nil {
		return err
	}
	req := types.PortalManifestRequest{
		UserID:         p.ID,
		KeyID:          key.KeyID,
		CallerTenantID: c.TenantID,
		TenantID:       tenant,
		KBID:           kb,
		MaxDocuments:   b.reader.MaxDocuments,
	}
	if !req.Valid() {
		return ErrForbidden
	}
	m, err := b.reader.Store.LoadPortalPublishedManifest(WithoutPortalSnapshotReads(ctx), req)
	if err != nil {
		return err
	}
	if !m.ValidFor(req) {
		return ErrForbidden
	}
	return nil
}
