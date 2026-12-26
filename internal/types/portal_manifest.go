package types

import (
	"context"
	"encoding/hex"
	"errors"
)

// PortalEvidenceKind distinguishes finite snapshots from manifest preflight evidence.
// Evidence kinds are not interchangeable. In particular, a manifest is a KB
// preflight/fence, never a document allow-set or a receipt for personal content.
type PortalEvidenceKind string

// Evidence kinds distinguish finite IDs from live preflight.
const (
	PortalEvidenceFullSnapshot      PortalEvidenceKind = "full_snapshot"
	PortalEvidencePublishedManifest PortalEvidenceKind = "published_manifest"
	PortalPublishedManifestVersion                     = "published-manifest-knowhub-account-v3"
)

// ErrPortalManifestUnavailable indicates that this store cannot issue manifest evidence.
var ErrPortalManifestUnavailable = errors.New("portal manifest unavailable")

// PortalManifestRequest is server constructed after public admission. A zero
// resource limit is not unlimited and cannot enable this optional capability.
type PortalManifestRequest struct {
	UserID         string
	KeyID          uint64
	TenantID       uint64
	CallerTenantID uint64
	KBID           string
	MaxDocuments   int64
}

// Valid checks the input bounds and required fields for this operation.
func (r PortalManifestRequest) Valid() bool {
	return r.UserID != "" && r.KeyID != 0 && r.TenantID != 0 && r.CallerTenantID != 0 && r.KBID != "" &&
		r.MaxDocuments > 0
}

// PortalKBManifest contains no document IDs and conveys no document authority.
// LiveDocCount is the raw non-deleted inventory; ReadableDocCount is ordinary
// parsed, enabled and visible metadata. The two counts need not be equal.
type PortalKBManifest struct {
	Version                    string
	Kind                       PortalEvidenceKind
	UserID                     string
	KeyID                      uint64
	TenantID                   uint64
	CallerTenantID             uint64
	KBID                       string
	LiveDocCount               int64
	ReadableDocCount           int64
	InvalidIdentityCount       int64
	MissingOrInvalidEpochCount int64
	BlockedDocumentCount       int64
	Digest                     string
}

// ValidFor checks request binding, inventory integrity and digest shape.
func (m *PortalKBManifest) ValidFor(r PortalManifestRequest) bool {
	if m == nil {
		return false
	}
	digest, err := hex.DecodeString(m.Digest)
	if err != nil || len(digest) != 32 {
		return false
	}
	return m != nil && r.Valid() && m.Version == PortalPublishedManifestVersion &&
		m.Kind == PortalEvidencePublishedManifest && m.UserID == r.UserID && m.KeyID == r.KeyID &&
		m.TenantID == r.TenantID && m.CallerTenantID == r.CallerTenantID && m.KBID == r.KBID && m.LiveDocCount >= 0 &&
		m.LiveDocCount <= r.MaxDocuments && m.ReadableDocCount >= 0 && m.ReadableDocCount <= m.LiveDocCount &&
		m.InvalidIdentityCount == 0 &&
		m.MissingOrInvalidEpochCount == 0 &&
		m.BlockedDocumentCount == 0 &&
		len(m.Digest) == 64
}

// PortalManifestDocumentCheck is produced in the SAME fresh transaction as its
// manifest. MatchedIDs contains only requested, live authorized ordinary IDs.
type PortalManifestDocumentCheck struct {
	Manifest   *PortalKBManifest
	MatchedIDs []string
}

// PortalPublishedManifestStore is optional. Implementations must own a new
// short read-only REPEATABLE READ transaction on real PostgreSQL on every call,
// honor cancellation, and never reuse an admission/candidate transaction.
// Empty ids means no document check; it must never mean unrestricted access.
type PortalPublishedManifestStore interface {
	LoadPortalPublishedManifest(context.Context, PortalManifestRequest) (*PortalKBManifest, error)
	CheckPortalManifestDocuments(context.Context, PortalManifestRequest, []string) (*PortalManifestDocumentCheck, error)
}

// PortalPublishedManifestSizeStore probes inventory size without granting access.
// Size is a bounded inventory hint, never authority. The probe returns at most
// 2049, sufficient to select the old <=2048 path without loading a big snapshot.
type PortalPublishedManifestSizeStore interface {
	ProbePortalManifestSize(context.Context, PortalManifestRequest) (int64, error)
}
