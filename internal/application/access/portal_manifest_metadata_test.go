package access

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type manifestMetadataStoreFake struct {
	*manifestStoreFake
	page          *types.PortalManifestMetadataPage
	metadataCalls int
	metadataErr   error
	afterPage     func()
	probeSize     int64
	probes        int
}

func (s *manifestMetadataStoreFake) ProbePortalManifestSize(
	ctx context.Context,
	req types.PortalManifestRequest,
) (int64, error) {
	s.fresh(ctx)
	s.probes++
	if req.KBID != s.m.KBID {
		return 1, nil
	}
	return s.probeSize, nil
}

func (s *manifestMetadataStoreFake) ReadPortalManifestMetadata(
	ctx context.Context,
	_ types.PortalManifestRequest,
	_ types.PortalManifestMetadataQuery,
) (*types.PortalManifestMetadataPage, error) {
	s.fresh(ctx)
	s.metadataCalls++
	if s.metadataErr != nil {
		return nil, s.metadataErr
	}
	m := s.m
	page := &types.PortalManifestMetadataPage{
		Manifest:  &m,
		Total:     s.page.Total,
		Documents: append([]types.PortalManifestDocumentMetadata{}, s.page.Documents...),
	}
	if s.afterPage != nil {
		s.afterPage()
	}
	return page, nil
}

func manifestMetadataFixture(
	t *testing.T,
) (context.Context, *PortalManifestGrant, *manifestMetadataStoreFake, *PortalManifestReader) {
	ctx, r, base := manifestFixture(t)
	s := &manifestMetadataStoreFake{
		manifestStoreFake: base,
		page: &types.PortalManifestMetadataPage{
			Total: 1,
			Documents: []types.PortalManifestDocumentMetadata{
				{
					ID:              "a",
					TenantID:        99,
					KnowledgeBaseID: "kb",
					Title:           "ordinary",
					FileName:        "ordinary.md",
					FileType:        "md",
					Type:            "file",
					ParseStatus:     "completed",
					EnableStatus:    "enabled",
					UpdatedAt:       time.Now(),
				},
			},
		},
	}
	r.Store = s
	g, err := r.Authorize(ctx, 99, "kb")
	require.NoError(t, err)
	return ctx, g, s, r
}

func TestPortalManifestMetadataFreshFinalAndSafeProjection(t *testing.T) {
	ctx, g, s, _ := manifestMetadataFixture(t)
	s.page.Documents[0].CustomMetadata = types.JSON(`{"topic":"safe","evil":"https://files.invalid/?token=SECRET"}`)
	page, err := g.ListDocumentsPage(ctx, "", 1, 20)
	require.NoError(t, err)
	require.EqualValues(t, 1, page.Total)
	require.Len(t, page.Documents, 1)
	require.NotContains(t, string(page.Documents[0].CustomMetadata), "SECRET")
	require.Equal(t, 1, s.metadataCalls)
	require.Equal(t, 1, s.checks, "selected IDs need a separate live check after metadata")
	// Owned output is independent of the adapter's result slice.
	s.page.Documents[0].Title = "mutated"
	require.Equal(t, "ordinary", page.Documents[0].Title)
	s.page.Documents[0].Title = "ordinary"
	_, err = g.SearchDocuments(ctx, " ordinary ", 101)
	require.NoError(t, err)
}

func TestPortalManifestMetadataEmptyPageStillRevalidatesTotal(t *testing.T) {
	ctx, g, s, _ := manifestMetadataFixture(t)
	s.page.Total = 2049
	s.page.Documents = nil
	page, err := g.ListDocumentsPage(ctx, "", 3000, 1)
	require.NoError(t, err)
	require.EqualValues(t, 2049, page.Total)
	require.Empty(t, page.Documents)
	require.Equal(t, 2, s.loads, "admission plus fresh count-only final boundary")
	require.Zero(t, s.checks)
	s.afterPage = func() { s.m.BlockedDocumentCount = 1 }
	page, err = g.ListDocumentsPage(ctx, "", 3000, 1)
	require.ErrorIs(t, err, ErrForbidden)
	require.Nil(t, page, "no revoked total may escape an empty page")
}

func TestPortalManifestMetadataMixedInvalidAndUnsupported(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*manifestMetadataStoreFake)
	}{
		{"wrong_tenant", func(s *manifestMetadataStoreFake) { s.page.Documents[0].TenantID = 100 }},
		{"wrong_kb", func(s *manifestMetadataStoreFake) { s.page.Documents[0].KnowledgeBaseID = "other" }},
		{"disabled", func(s *manifestMetadataStoreFake) { s.page.Documents[0].EnableStatus = "disabled" }},
		{"failed", func(s *manifestMetadataStoreFake) { s.page.Documents[0].ParseStatus = "failed" }},
		{"nonordinary", func(s *manifestMetadataStoreFake) { s.page.Documents[0].Type = "url" }},
		{"duplicate", func(s *manifestMetadataStoreFake) {
			s.page.Total = 2
			s.page.Documents = append(s.page.Documents, s.page.Documents[0])
		}},
		{"short_page", func(s *manifestMetadataStoreFake) { s.page.Documents = nil }},
		{"count_overreadable", func(s *manifestMetadataStoreFake) { s.page.Total = 9886 }},
		{"illegal_mixed_ids", func(s *manifestMetadataStoreFake) { s.matched = []string{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, g, s, _ := manifestMetadataFixture(t)
			tc.change(s)
			page, err := g.ListDocumentsPage(ctx, "", 1, 20)
			require.Error(t, err)
			require.Nil(t, page)
		})
	}
	ctx, r, s := manifestFixture(t)
	g, err := r.Authorize(ctx, 99, "kb")
	require.NoError(t, err)
	page, err := g.ListDocumentsPage(ctx, "", 1, 20)
	require.ErrorIs(t, err, ErrForbidden)
	require.Nil(t, page)
	require.Zero(t, s.checks, "no fallback through an ID-only metadata adapter")
}

func TestPortalManifestMetadataRevocationAndCancellationAfterQuery(t *testing.T) {
	for _, scenario := range []string{"policy", "digest", "off", "base", "employee", "cancel"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, g, s, r := manifestMetadataFixture(t)
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			s.afterPage = func() {
				switch scenario {
				case "policy":
					s.m.BlockedDocumentCount = 1
				case "digest":
					s.m.Digest = "bad"
				case "off":
					r.Enabled = false
				case "base":
					r.Base = &manifestBaseFake{err: ErrForbidden}
				case "employee":
					r.Employees = &manifestEmployeeFake{}
				case "cancel":
					cancel()
				}
			}
			page, err := g.ListDocumentsPage(ctx, "", 1, 20)
			require.Error(t, err)
			require.Nil(t, page)
			if scenario == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
			}
		})
	}
	ctx, g, s, _ := manifestMetadataFixture(t)
	s.metadataErr = errors.New("metadata database error")
	page, err := g.ListDocumentsPage(ctx, "", 1, 20)
	require.ErrorIs(t, err, s.metadataErr)
	require.Nil(t, page)
}

func TestPortalManifestMetadataRejectsInvalidBoundsAndNil(t *testing.T) {
	ctx, g, s, _ := manifestMetadataFixture(t)
	for _, bounds := range [][2]int{{0, 20}, {10001, 20}, {1, 0}, {1, 101}} {
		page, err := g.ListDocumentsPage(ctx, "", bounds[0], bounds[1])
		require.Error(t, err)
		require.Nil(t, page)
	}
	for _, limit := range []int{0, 102} {
		_, err := g.SearchDocuments(ctx, "query", limit)
		require.Error(t, err)
	}
	var absent *PortalManifestGrant
	_, err := absent.ListDocumentsPage(ctx, "", 1, 20)
	require.ErrorIs(t, err, ErrForbidden)
	// Exercise the fail-closed boundary with an intentionally absent request context.
	var missingContext context.Context
	_, err = g.ListDocumentsPage(missingContext, "", 1, 20)
	require.ErrorIs(t, err, ErrForbidden)
	require.Zero(t, s.metadataCalls)
}
