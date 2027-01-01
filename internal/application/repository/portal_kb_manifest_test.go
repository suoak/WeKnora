package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func manifestTestPointer[T any](v T) *T { return &v }
func manifestTestRequest() types.PortalManifestRequest {
	return types.PortalManifestRequest{
		UserID:         "alice",
		KeyID:          1,
		TenantID:       99,
		CallerTenantID: 99,
		KBID:           "kb",
		MaxDocuments:   9886,
	}
}

func TestPortalManifestRepositoryNilContextHasNoFallback(t *testing.T) {
	r := &PortalPublishedManifestRepository{}
	// Exercise the fail-closed boundary with an intentionally absent request context.
	var missingContext context.Context
	_, err := r.LoadPortalPublishedManifest(missingContext, manifestTestRequest())
	require.ErrorIs(t, err, access.ErrForbidden)
	_, err = r.CheckPortalManifestDocuments(missingContext, manifestTestRequest(), []string{"doc"})
	require.ErrorIs(t, err, access.ErrForbidden)
	_, err = r.ReadPortalManifestContent(
		missingContext,
		manifestTestRequest(),
		types.PortalManifestContentQuery{Kind: types.PortalManifestContentMetadata, DocumentID: "doc"},
	)
	require.ErrorIs(t, err, access.ErrForbidden)
}

func manifestTestDocument() manifestDocument {
	return manifestDocument{
		ID:           "doc",
		TenantID:     99,
		KBID:         "kb",
		Type:         manifestTestPointer("file"),
		ParseStatus:  manifestTestPointer("completed"),
		EnableStatus: manifestTestPointer("enabled"),
		Channel:      manifestTestPointer("api"),
		Generation:   manifestTestPointer(int64(1)),
		Incarnation:  manifestTestPointer(strings.Repeat("a", 32)),
		UpdatedAt:    manifestTestPointer(time.Date(2026, 12, 26, 0, 0, 0, 123000, time.UTC)),
		Readable:     true,
	}
}

func TestPortalManifestDocumentIntegrityAndReadableRelations(t *testing.T) {
	req := manifestTestRequest()
	for _, tc := range []struct {
		name           string
		change         func(*manifestDocument)
		hold, readable bool
	}{
		{"ordinary", func(*manifestDocument) {}, false, true},
		{"missing_epoch", func(d *manifestDocument) { d.Generation = nil }, true, false},
		{"zero_epoch", func(d *manifestDocument) { d.Generation = manifestTestPointer(int64(0)) }, true, false},
		{"negative_epoch", func(d *manifestDocument) { d.Generation = manifestTestPointer(int64(-1)) }, true, false},
		{"bad_incarnation", func(d *manifestDocument) { d.Incarnation = manifestTestPointer("short") }, true, false},
		{"missing_incarnation", func(d *manifestDocument) { d.Incarnation = nil }, true, false},
		{"zero_updated", func(d *manifestDocument) { d.UpdatedAt = manifestTestPointer(time.Time{}) }, true, false},
		{"wrong_tenant", func(d *manifestDocument) { d.TenantID = 100 }, true, false},
		{"wrong_kb", func(d *manifestDocument) { d.KBID = "foreign" }, true, false},
		{"no_id", func(d *manifestDocument) { d.ID = "" }, true, false},
		{"disabled", func(d *manifestDocument) { d.EnableStatus = manifestTestPointer("disabled") }, false, false},
		{"failed", func(d *manifestDocument) { d.ParseStatus = manifestTestPointer("failed") }, false, false},
		{"faq", func(d *manifestDocument) { d.Type = manifestTestPointer("faq") }, false, false},
		{"disabled_deny_holds_kb", func(d *manifestDocument) {
			d.EnableStatus = manifestTestPointer("disabled")
			d.Policy = &manifestPolicy{Policy: manifestTestPointer("deny")}
		}, true, false},
		{"failed_restricted_holds_kb", func(d *manifestDocument) {
			d.ParseStatus = manifestTestPointer("failed")
			d.Policy = &manifestPolicy{Policy: manifestTestPointer("restricted")}
		}, true, false},
		{"nonordinary_mixed_holds_kb", func(d *manifestDocument) {
			d.Type = manifestTestPointer("url")
			d.Policy = &manifestPolicy{ContentClass: manifestTestPointer("mixed")}
		}, true, false},
		{"personal_no_receipt", func(d *manifestDocument) {
			d.Channel = manifestTestPointer("feishu_personal")
		}, false, false},
		{"exact_receipt_never_ordinary", func(d *manifestDocument) { d.ExactReceipt = true }, false, false},
		{"archived", func(d *manifestDocument) {
			d.Lifecycle = &manifestLifecycle{State: manifestTestPointer("archived")}
		}, false, false},
		{"revoked_datasource", func(d *manifestDocument) {
			d.Sources = []manifestSource{{ID: "source", State: manifestTestPointer("revoked")}}
		}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := manifestTestDocument()
			tc.change(&d)
			readable, err := d.readableFor(req)
			if tc.hold {
				require.ErrorIs(t, err, access.ErrForbidden)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.readable, readable)
		})
	}
}

func TestPortalManifestCredentialFence(t *testing.T) {
	digest := func(fields string) string {
		var a manifestAnchor
		require.NoError(t, json.Unmarshal([]byte(`{"Credential":{`+fields+`}}`), &a))
		h := sha256.New()
		require.NoError(t, encodeManifestFact(json.NewEncoder(h), &a))
		return hex.EncodeToString(h.Sum(nil))
	}
	base := digest(`"KeyFingerprint":"original"`)
	require.Equal(t, base, digest(`"KeyFingerprint":"original","LastUsedAt":"later","UpdatedAt":"later"`))
	require.NotEqual(t, base, digest(`"KeyFingerprint":"rotated"`))
	require.NotEqual(t, base, digest(`"KeyFingerprint":"original","KnowledgeBaseIDs":["other"]`))
}

func TestPortalManifestTypedDigest(t *testing.T) {
	digest := func(v any) string {
		h := sha256.New()
		require.NoError(t, encodeManifestFact(json.NewEncoder(h), v))
		return hex.EncodeToString(h.Sum(nil))
	}
	a, b := manifestTestDocument(), manifestTestDocument()
	zone := b.UpdatedAt.In(time.FixedZone("offset", 8*60*60))
	b.UpdatedAt = &zone
	require.Equal(t, digest(&a), digest(&b), "session timezone must not change the fence")
	baseline := digest(&a)
	for _, change := range []func(*manifestDocument){
		func(d *manifestDocument) { d.ID = "same-count-replacement" },
		func(d *manifestDocument) { d.Generation = manifestTestPointer(int64(2)) },
		func(d *manifestDocument) { d.Incarnation = manifestTestPointer(strings.Repeat("b", 32)) },
		func(d *manifestDocument) { d.Channel = nil },
		func(d *manifestDocument) { d.Channel = manifestTestPointer("") },
		func(d *manifestDocument) { d.Policy = &manifestPolicy{} },
		func(d *manifestDocument) { d.Policy = &manifestPolicy{ResourceVersion: manifestTestPointer("changed")} },
		func(d *manifestDocument) {
			d.Lifecycle = &manifestLifecycle{
				State:   manifestTestPointer("active"),
				Version: manifestTestPointer(int64(1)),
			}
		},
		func(d *manifestDocument) { d.DataSourceID = manifestTestPointer("source") },
	} {
		d := manifestTestDocument()
		change(&d)
		require.NotEqual(t, baseline, digest(&d))
	}
	a, b = manifestTestDocument(), manifestTestDocument()
	a.Channel = nil
	b.Channel = manifestTestPointer("")
	require.NotEqual(t, digest(&a), digest(&b))
}

func TestPortalManifestAnchorUnsupportedAndCredentialGates(t *testing.T) {
	req := manifestTestRequest()
	now := time.Now()
	valid := func() manifestAnchor {
		return manifestAnchor{
			UserID:       "alice",
			UserActive:   true,
			TenantID:     99,
			KBID:         "kb",
			KBType:       "document",
			TenantStatus: "active",
			PortalStatus: "published",
			CallerMember: true,
			Credential: manifestCredential{
				PersonalScopeMode: "dynamic_all",
				EnterpriseCredential: types.EnterpriseCredential{
					ID:           1,
					OwnerUserID:  manifestTestPointer("alice"),
					ScopeType:    types.APIKeyScopeUserMCP,
					Capabilities: types.StringArray{"retrieve", "enterprise_retrieve"},
				},
			},
		}
	}
	a := valid()
	require.True(t, a.validFor(req, now))
	for _, tc := range []struct {
		name   string
		change func(*manifestAnchor)
	}{
		{"fixed", func(a *manifestAnchor) { a.Credential.PersonalScopeMode = "fixed" }},
		{"private", func(a *manifestAnchor) { a.Private = true }},
		{"evaluation", func(a *manifestAnchor) { a.Evaluation = true }},
		{"temporary", func(a *manifestAnchor) { a.KBTemporary = true }},
		{"faq", func(a *manifestAnchor) { a.KBType = "faq" }},
		{"legacy_source", func(a *manifestAnchor) { a.ManagedSource = true }},
		{"unpublished", func(a *manifestAnchor) { a.PortalStatus = "archived" }},
		{"caller_membership_revoked", func(a *manifestAnchor) { a.CallerMember = false }},
		{"source_wrong_tenant", func(a *manifestAnchor) { a.SourceIdentityInvalid = true }},
		{"inactive_user", func(a *manifestAnchor) { a.UserActive = false }},
		{"wrong_owner", func(a *manifestAnchor) { a.Credential.OwnerUserID = manifestTestPointer("other") }},
		{"revoked_key", func(a *manifestAnchor) { a.Credential.RevokedAt = &now }},
		{"expired_key", func(a *manifestAnchor) { a.Credential.ExpiresAt = &now }},
		{"missing_enterprise", func(a *manifestAnchor) { a.Credential.Capabilities = types.StringArray{"retrieve"} }},
		{"pending_version_raw_deny", func(a *manifestAnchor) {
			a.KB = &manifestPolicy{Policy: manifestTestPointer("deny"), ResourceVersion: manifestTestPointer("stale")}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) { a := valid(); tc.change(&a); require.False(t, a.validFor(req, now)) })
	}
}

func TestPortalManifestCapabilityRejectsSQLiteAndZero(t *testing.T) {
	_, err := NewPortalPublishedManifestRepository(nil)
	require.ErrorIs(t, err, types.ErrPortalManifestUnavailable)
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	_, err = NewPortalPublishedManifestRepository(db)
	require.ErrorIs(t, err, types.ErrPortalManifestUnavailable)
	var absent *PortalPublishedManifestRepository
	_, err = absent.LoadPortalPublishedManifest(context.Background(), manifestTestRequest())
	require.ErrorIs(t, err, types.ErrPortalManifestUnavailable)
	_, err = absent.CheckPortalManifestDocuments(context.Background(), manifestTestRequest(), nil)
	require.ErrorIs(t, err, access.ErrForbidden)
}
