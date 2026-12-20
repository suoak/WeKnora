package types

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm/schema"
)

func TestWikiAssetMetadataTupleExhaustsPersistedStruct(t *testing.T) {
	s, err := schema.Parse(&WikiPage{}, &sync.Map{}, schema.NamingStrategy{})
	require.NoError(t, err)
	require.Len(t, wikiAssetMetadataColumns, 27)
	require.ElementsMatch(t, s.DBNames, wikiAssetMetadataColumns[:])
	for _, bad := range []string{"", "wiki_pages;DROP", "p.title", "p\"", "p--"} {
		_, err := WikiAssetMetadataRowDigestSQL(bad)
		require.Error(t, err)
	}
	query, err := WikiAssetMetadataRowDigestSQL("selected_page")
	require.NoError(t, err)
	require.NotContains(t, query, "md5")
	require.Contains(t, query, "pg_catalog.sha256")
	require.Contains(t, query, "AT TIME ZONE 'UTC'")
}

func TestWikiPublishedNullExtractionIsGroupedBeforeSubtraction(t *testing.T) {
	sql := wikiPublishedNullMetadataValidSQL("fixed.payload")
	require.Contains(t, sql, `((fixed.payload->'null_metadata')-ARRAY['protocol','sql_nulls'])`)
	require.NotContains(t, sql, `->'null_metadata'-ARRAY`)
	require.Contains(t, sql, `((fixed.payload->'null_metadata')->'sql_nulls')`)
}

func testWikiMetadataReceipt() WikiAssetMetadataReceipt {
	h := strings.Repeat("a", 64)
	return WikiAssetMetadataReceipt{
		Protocol: WikiAssetMetadataProtocol, Tenant: "1", KB: "kb", Page: "page", Version: 2,
		RowSHA256: h, GoSHA256: h, SealSHA256: h, DependencySHA256: h, HoldSHA256: h, InputSHA256: h,
		ImmutableSHA256: h,
		SourceVersions:  map[string]string{"b": h}, SourceEpochs: map[string][4]string{
			"b": {"1", "kb", "1", strings.Repeat("b", 32)},
		}, Navigation: []WikiAssetMetadataNavigation{},
	}
}

func TestWikiAssetMetadataReceiptStrictBodyFreeProtocol(t *testing.T) {
	for _, mode := range []string{
		"valid", "unknown", "bad_tenant", "missing_source", "bad_epoch", "missing_nav",
		"duplicate_nav", "unknown_nav", "bad_hash", "trailing", "oversize", "duplicate_key", "duplicate_nested_key",
		"missing_lineage_field", "negative_depth", "over_depth", "fresh_with_predecessor", "transfer_missing_origin",
	} {
		t.Run(mode, func(t *testing.T) {
			r := testWikiMetadataReceipt()
			switch mode {
			case "bad_tenant":
				r.Tenant = "01"
			case "missing_source":
				delete(r.SourceEpochs, "b")
			case "bad_epoch":
				r.SourceEpochs["b"] = [4]string{"1", "kb", "01", strings.Repeat("b", 32)}
			case "missing_nav":
				r.Navigation = nil
			case "duplicate_nav":
				r.Navigation = []WikiAssetMetadataNavigation{
					{Kind: "folder", ID: "folder", SHA256: r.RowSHA256}, {Kind: "folder", ID: "folder", SHA256: r.RowSHA256},
				}
			case "unknown_nav":
				r.Navigation = []WikiAssetMetadataNavigation{{Kind: "sql", ID: "id", SHA256: r.RowSHA256}}
			case "bad_hash":
				r.RowSHA256 = strings.Repeat("A", 64)
			case "negative_depth":
				r.TransferDepth = -1
			case "over_depth":
				r.TransferDepth = WikiAssetMetadataMaxTransfers + 1
			case "fresh_with_predecessor":
				r.PreviousReceipt = r.RowSHA256
			case "transfer_missing_origin":
				r.TransferDepth, r.PreviousReceipt = 1, r.RowSHA256
			}
			payload, err := json.Marshal(r)
			require.NoError(t, err)
			if mode == "unknown" {
				payload = append(payload[:len(payload)-1], []byte(`,"body":"MUST_NOT_ACCEPT"}`)...)
			}
			if mode == "duplicate_key" {
				payload = append(payload[:len(payload)-1], []byte(`,"page_id":"page"}`)...)
			}
			if mode == "duplicate_nested_key" {
				payload = []byte(strings.Replace(string(payload), `"source_versions":{"b":`,
					`"source_versions":{"b":"`+strings.Repeat("b", 64)+`","b":`, 1))
			}
			if mode == "missing_lineage_field" {
				payload = []byte(strings.Replace(string(payload), `,"transfer_depth":0`, "", 1))
			}
			if mode == "trailing" {
				payload = append(payload, []byte(`{}`)...)
			}
			if mode == "oversize" {
				payload = append(payload, []byte(strings.Repeat(" ", 256<<10))...)
			}
			_, err = ParseWikiAssetMetadataReceipt(payload)
			if mode == "valid" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrAssetNotVisible)
			}
		})
	}
}

func TestWikiAssetMetadataTypedDigestHasNoReadETagCapability(t *testing.T) {
	p := &WikiPage{
		ID: "page", TenantID: 1, KnowledgeBaseID: "kb", Version: 2, Title: "B", Content: "Fresh B",
		CreatedAt: time.Unix(1, 123000).UTC(), UpdatedAt: time.Unix(2, 456000).UTC(), PageMetadata: JSON(`{"b":2,"a":null}`),
	}
	before, err := WikiAssetMetadataGoDigest(p)
	require.NoError(t, err)
	p.ReadETag, p.ReadBodyETag = "client", "cannot-authorize"
	after, err := WikiAssetMetadataGoDigest(p)
	require.NoError(t, err)
	require.Equal(t, before, after)
	p.PageMetadata = JSON(`{"a":null,"b":2}`)
	after, err = WikiAssetMetadataGoDigest(p)
	require.NoError(t, err)
	require.Equal(t, before, after)
	p.Title = "A_REVOKED_MARKER"
	after, err = WikiAssetMetadataGoDigest(p)
	require.NoError(t, err)
	require.NotEqual(t, before, after)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, WithWikiMetadataOutputRead(ctx).Err(), context.Canceled)
}
