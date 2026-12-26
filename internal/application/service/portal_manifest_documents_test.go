package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// This exercises real Resolve/service dispatch with an explicit fake manifest
// capability, not PG SQL/epoch/source/MVCC equivalence or production composition.
type manifestConsumerStore struct {
	m             types.PortalKBManifest
	row           types.PortalManifestDocumentMetadata
	afterPage     func()
	checks, loads int
}

func (s *manifestConsumerStore) LoadPortalPublishedManifest(
	context.Context,
	types.PortalManifestRequest,
) (*types.PortalKBManifest, error) {
	s.loads++
	m := s.m
	return &m, nil
}

func (s *manifestConsumerStore) ProbePortalManifestSize(
	_ context.Context,
	r types.PortalManifestRequest,
) (int64, error) {
	if r.KBID == s.m.KBID {
		return 2049, nil
	}
	return 1, nil
}

func (s *manifestConsumerStore) CheckPortalManifestDocuments(
	_ context.Context,
	_ types.PortalManifestRequest,
	ids []string,
) (*types.PortalManifestDocumentCheck, error) {
	s.checks++
	m := s.m
	matched := []string{}
	for _, id := range ids {
		if id == s.row.ID {
			matched = append(matched, id)
		}
	}
	return &types.PortalManifestDocumentCheck{Manifest: &m, MatchedIDs: matched}, nil
}

func (s *manifestConsumerStore) ReadPortalManifestMetadata(
	_ context.Context,
	_ types.PortalManifestRequest,
	q types.PortalManifestMetadataQuery,
) (*types.PortalManifestMetadataPage, error) {
	m := s.m
	rows := []types.PortalManifestDocumentMetadata{}
	if q.Offset == 0 {
		rows = append(rows, s.row)
	}
	page := &types.PortalManifestMetadataPage{Manifest: &m, Total: 1, Documents: rows}
	if s.afterPage != nil {
		s.afterPage()
	}
	return page, nil
}

type manifestConsumerEmployee struct{}

func (manifestConsumerEmployee) IsEnterpriseEmployee(context.Context, string) (bool, error) {
	return true, nil
}

type manifestConsumerBase struct{}

func (manifestConsumerBase) CheckDocumentReadBase(
	context.Context,
	uint64,
	string,
	types.DocumentOperation,
	bool,
) error {
	return nil
}

type manifestConsumerDirectory struct {
	*repository.EnterpriseAccessRepository
	store         *manifestConsumerStore
	afterMetadata func()
}

func manifestConsumerDescriptor() access.PortalKBDescriptor {
	return access.PortalKBDescriptor{
		ID:        "manifest-kb",
		TenantID:  99,
		Name:      "Manifest KB",
		SpaceName: "Enterprise",
		Type:      "document",
	}
}

func (d *manifestConsumerDirectory) ListPortalMCPCandidates(ctx context.Context) ([]access.PortalKBDescriptor, error) {
	rows, err := d.EnterpriseAccessRepository.ListPortalMCPCandidates(ctx)
	return append(rows, manifestConsumerDescriptor()), err
}

func (d *manifestConsumerDirectory) ListPortalMCPCandidatesForSubject(
	ctx context.Context,
	u string,
	k types.TenantAPIKeyScope,
) ([]access.PortalKBDescriptor, error) {
	rows, err := d.EnterpriseAccessRepository.ListPortalMCPCandidatesForSubject(ctx, u, k)
	return append(rows, manifestConsumerDescriptor()), err
}

func (d *manifestConsumerDirectory) LookupPortalDocumentKB(ctx context.Context, id string) (string, error) {
	if id == d.store.row.ID {
		return "manifest-kb", nil
	}
	return d.EnterpriseAccessRepository.LookupPortalDocumentKB(ctx, id)
}

func (d *manifestConsumerDirectory) LoadPortalMCPMetadata(
	ctx context.Context,
	targets []*access.PortalKBTarget,
) (map[string]access.PortalKBMetadata, error) {
	finite := []*access.PortalKBTarget{}
	out := map[string]access.PortalKBMetadata{}
	for _, target := range targets {
		if target.ManifestGrant() != nil {
			out[target.Descriptor().ID] = access.PortalKBMetadata{
				ID:          target.Descriptor().ID,
				Description: "ordinary metadata",
				CreatorName: "Author",
			}
		} else {
			finite = append(finite, target)
		}
	}
	if len(finite) > 0 {
		rows, err := d.EnterpriseAccessRepository.LoadPortalMCPMetadata(ctx, finite)
		if err != nil {
			return nil, err
		}
		for k, v := range rows {
			out[k] = v
		}
	}
	if d.afterMetadata != nil {
		d.afterMetadata()
	}
	return out, nil
}

func newManifestConsumerService(
	t *testing.T,
) (context.Context, *PortalMCPKnowledge, *manifestConsumerStore, *manifestConsumerDirectory) {
	f := fixture.New(t)
	f.PreparePublished(t)
	s := publishedServiceM7(t, f)
	ctx := fixture.Key("A", 1, 1, true)
	store := &manifestConsumerStore{
		m: types.PortalKBManifest{
			Version:          types.PortalPublishedManifestVersion,
			Kind:             types.PortalEvidencePublishedManifest,
			UserID:           "A",
			KeyID:            1,
			TenantID:         99,
			CallerTenantID:   1,
			KBID:             "manifest-kb",
			LiveDocCount:     2049,
			ReadableDocCount: 1,
			Digest:           strings.Repeat("a", 64),
		},
		row: types.PortalManifestDocumentMetadata{
			ID:              "manifest-doc",
			TenantID:        99,
			KnowledgeBaseID: "manifest-kb",
			Title:           "ordinary",
			FileName:        "ordinary.md",
			FileType:        "md",
			Type:            "file",
			ParseStatus:     "completed",
			EnableStatus:    "enabled",
			UpdatedAt:       time.Now(),
		},
	}
	s.Resolver.Manifest = &access.PortalManifestReader{
		Enabled:           true,
		PublishedDefaults: true,
		MaxDocuments:      9886,
		Store:             store,
		Employees:         manifestConsumerEmployee{},
		Base:              manifestConsumerBase{},
	}
	directory := &manifestConsumerDirectory{
		EnterpriseAccessRepository: repository.NewEnterpriseAccessRepository(f.DB),
		store:                      store,
	}
	s.Resolver.Directory = directory
	return ctx, s, store, directory
}

func TestPortalManifestConsumerDiscoveryMetadataPageAndSearch(t *testing.T) {
	ctx, s, _, _ := newManifestConsumerService(t)
	targets, err := s.Resolve(ctx, nil)
	require.NoError(t, err)
	var big *access.PortalKBTarget
	for _, target := range targets {
		if target.Descriptor().ID == "manifest-kb" {
			big = target
		}
	}
	require.NotNil(t, big)
	require.Empty(t, big.DocumentIDs())
	require.True(t, big.HasReadableDocuments())
	metadata, err := s.KnowledgeBaseMetadata(ctx, targets)
	require.NoError(t, err)
	require.Equal(t, 1, metadata["manifest-kb"].DocumentCount)
	page, err := s.ListDocumentsPage(ctx, []*access.PortalKBTarget{big}, "", 1, 20)
	require.NoError(t, err)
	require.Equal(t, 1, page.Total)
	require.Len(t, page.Documents, 1)
	page, err = s.ListDocumentsPage(ctx, []*access.PortalKBTarget{big}, "", 2, 20)
	require.NoError(t, err)
	require.Equal(t, 1, page.Total)
	require.Empty(t, page.Documents)
	result, err := s.SearchDocuments(ctx, []string{"manifest-kb"}, "ordinary", 20)
	require.NoError(t, err)
	require.Len(t, result.Documents, 1)
	require.Equal(t, "manifest-doc", result.Documents[0].DocumentID)
}

func TestPortalManifestConsumerFreshFinalRejectsMetadataRevocation(t *testing.T) {
	for _, operation := range []string{"metadata", "page", "search"} {
		t.Run(operation, func(t *testing.T) {
			ctx, s, store, directory := newManifestConsumerService(t)
			targets, err := s.Resolve(ctx, []string{"manifest-kb"})
			require.NoError(t, err)
			if operation == "metadata" {
				directory.afterMetadata = func() { store.m.BlockedDocumentCount = 1 }
				rows, err := s.KnowledgeBaseMetadata(ctx, targets)
				require.Error(t, err)
				require.Nil(t, rows)
			}
			if operation == "page" {
				store.afterPage = func() { store.m.MissingOrInvalidEpochCount = 1 }
				rows, err := s.ListDocumentsPage(ctx, targets, "", 1, 20)
				require.Error(t, err)
				require.Nil(t, rows)
			}
			if operation == "search" {
				store.afterPage = func() { store.m.Digest = strings.Repeat("b", 64) }
				rows, err := s.SearchDocuments(ctx, []string{"manifest-kb"}, "ordinary", 20)
				require.Error(t, err)
				require.Nil(t, rows)
			}
		})
	}
}

func TestPortalManifestConsumerLiveIDsAndUnsupportedBodies(t *testing.T) {
	ctx, s, store, _ := newManifestConsumerService(t)
	targets, err := s.Resolve(ctx, []string{"manifest-kb"})
	require.NoError(t, err)
	hit := PortalMCPHit{TenantID: 99, KBID: "manifest-kb", DocumentID: "manifest-doc"}
	before := store.checks
	require.NoError(t, validatePortalManifestHits(ctx, targets, []PortalMCPHit{hit}))
	require.NoError(t, validatePortalManifestHits(ctx, targets, []PortalMCPHit{hit}))
	require.Equal(t, before+2, store.checks)
	bad := hit
	bad.DocumentID = "foreign"
	require.Error(t, validatePortalManifestHits(ctx, targets, []PortalMCPHit{hit, bad}))
	bad = hit
	bad.TenantID = 100
	require.Error(t, validatePortalManifestHits(ctx, targets, []PortalMCPHit{hit, bad}))
	_, err = s.ListDocuments(ctx, "manifest-kb")
	require.ErrorIs(t, err, access.ErrForbidden)
	_, err = s.ReadDocument(ctx, "manifest-doc")
	require.ErrorIs(t, err, access.ErrForbidden)
	_, _, err = s.ReadDocumentPage(ctx, "manifest-doc", 0, 20)
	require.ErrorIs(t, err, access.ErrForbidden)
	_, _, err = s.ReadDocumentMatches(ctx, "manifest-doc", "ordinary", 0, 20)
	require.ErrorIs(t, err, access.ErrForbidden)
}
